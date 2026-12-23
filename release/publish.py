#!/usr/bin/env python3
"""Publish immutable installation artifacts to a configurable S3 release prefix.

The runtime has two archives: the Docker image archive (artifact runtime),
which a host that prepares sources loads, and the root filesystem archive
(artifact rootfs), which every host unpacks into its software folder. With
--archive-bucket and --archive-origin, both go to runtimes/<sha256><suffix> in
that bucket instead, and the manifest names them there. The manifest, the tools, the
installer, the dashboard and the control archive stay on the release origin:
only the operator machine and an owner's machine read them, and the manifest
pins the archive by its SHA-256. Both buckets use the same endpoint, region and
credentials.
"""
import argparse
import hashlib
import json
from pathlib import Path
import re
import stat
import subprocess
import sys
import tarfile
import urllib.request
from urllib.parse import urlsplit

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'deploy/host'))
from storage_access import s3_client, signing_region

VERSION = re.compile(r'[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}\Z')
SHA = re.compile(r'[a-f0-9]{64}\Z')
# The public runtime record describes the runtime image. The control archive has
# its own manifest entry, artifacts.control, with its URL, digest and size. So
# the release.json fields control_file, control_sha256 and control_bytes stay
# out of this record; control_file is only a file name in the builder's output.
RUNTIME_FIELDS = {
    'go_version', 'cuenca_revision', 'base_image', 'schema', 'architecture', 'image',
    'archive_sha256', 'archive_file', 'archive_bytes', 'executor_check', 'rootfs_sha256', 'rootfs_bytes',
}
# The runtime archives: the kind of artifact and the release.json fields of its file, digest and size.
ARCHIVES = {'runtime': ('archive_file', 'archive_sha256', 'archive_bytes'), 'rootfs': ('rootfs_file', 'rootfs_sha256', 'rootfs_bytes')}
CONTROL_FIELDS = ('control_file', 'control_sha256', 'control_bytes')
# The members of the control archive, in order (deploy/runtime/build.py write_control_archive).
CONTROL_MEMBERS = (('cuenca-source.json', 0o644), ('bin/cuenca-controller', 0o755), ('bin/cuenca-cache', 0o755))


def check_source(archive, revision, label):
    """The first member of a release archive, cuenca-source.json, must name the revision."""
    with tarfile.open(archive, 'r:gz') as bundle:
        first = bundle.next()
        if first is None or first.name != 'cuenca-source.json' or not first.isfile() or first.size > 1024:
            raise ValueError(label+' lacks source identity')
        if json.load(bundle.extractfile(first)) != {'source_revision': revision}:
            raise ValueError(label+' and runtime source revisions differ')


def check_control(archive, revision):
    """The control archive holds the two control programs of the runtime's revision and nothing else."""
    check_source(archive, revision, 'control archive')
    with tarfile.open(archive, 'r:gz') as bundle:
        members = [(m.name, m.mode, m.isfile()) for m in bundle.getmembers()]
    if members != [(name, mode, True) for name, mode in CONTROL_MEMBERS]:
        raise ValueError('the control archive must hold exactly '+', '.join(name for name, _ in CONTROL_MEMBERS))


def control_archive(directory, runtime):
    """The control archive that release.json names."""
    named = [key for key in CONTROL_FIELDS if key in runtime]
    if len(named) != len(CONTROL_FIELDS):
        raise ValueError('release.json names the control archive incompletely')
    path = Path(directory)/runtime['control_file']
    if path.parent.resolve() != Path(directory).resolve():
        raise ValueError('control archive must be in the release directory')
    return path


def verify_sources(repo, runtime, tools, installer, control):
    revision = runtime['cuenca_revision']
    if not re.fullmatch(r'[a-f0-9]{40}', revision):
        raise ValueError('invalid runtime source revision')
    def git(*args):
        return subprocess.check_output(['git', '-C', str(repo), *args])
    if git('rev-parse', revision+'^{commit}').decode().strip() != revision:
        raise ValueError('runtime source commit is unavailable')
    check_source(tools, revision, 'tools bundle')
    check_control(control, revision)
    if installer.read_bytes() != git('show', revision+':release/install.py'):
        raise ValueError('installer differs from the runtime source commit')


def public_runtime(runtime):
    result = {k:v for k,v in runtime.items() if k in RUNTIME_FIELDS}
    return result


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def verify_public_metadata(url, expected):
    request = urllib.request.Request(url, headers={'User-Agent': 'cuenca-release/1', 'Accept-Encoding': 'identity'})
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=60) as response:
        if response.read(len(expected)+1) != expected:
            raise ValueError('public release metadata differs from the uploaded file')



def verify_public_size(url, size):
    """A HEAD request to the public URL must give the uploaded size."""
    request = urllib.request.Request(url, method='HEAD', headers={'User-Agent': 'cuenca-release/1', 'Accept-Encoding': 'identity'})
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=60) as response:
        if response.headers.get('Content-Length') != str(size):
            raise ValueError('public archive size differs from the uploaded file: '+url)


def https_origin(value):
    url = urlsplit(value)
    if url.scheme != 'https' or not url.hostname or url.username or url.password or url.query or url.fragment or url.path not in ('', '/'):
        raise ValueError('endpoint must be an HTTPS origin')
    return value.rstrip('/')


def credentials(path):
    path = Path(path).absolute()
    info = path.lstat()
    if path.resolve() != path or not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_size > 8192:
        raise ValueError('credentials require a private regular file')
    value = json.loads(path.read_bytes())
    if set(value) != {'access_key', 'secret_key'} or not all(isinstance(v, str) and v for v in value.values()):
        raise ValueError('invalid storage credentials')
    return value


def descriptor(path, origin, prefix):
    """The URL, the SHA-256 of the file's bytes and the size of an artifact."""
    path = Path(path)
    if not path.is_file() or path.is_symlink():
        raise ValueError('artifact must be a regular file')
    if not VERSION.fullmatch(path.name):
        raise ValueError('invalid artifact name')
    with path.open('rb') as stream:
        sha = hashlib.file_digest(stream, 'sha256').hexdigest()
    return dict(url=origin+'/'+prefix+path.name, sha256=sha, bytes=path.stat().st_size)


def put(s3, bucket, key, path, item):
    """Retry the same immutable object, but refuse a different object at its key."""
    from botocore.exceptions import ClientError
    try:
        existing = s3.head_object(Bucket=bucket, Key=key)
    except ClientError as error:
        code = str(error.response['Error']['Code'])
        if code in ('403', 'Forbidden', 'AccessDenied'):
            raise ValueError('release object lookup denied (HTTP 403). Check credentials and read access. On AWS S3, the publisher '
                             'also needs s3:ListBucket to distinguish a missing object') from None
        if code not in ('404', 'NoSuchKey', 'NotFound'):
            raise
    else:
        if existing['ContentLength'] != item['bytes'] or existing.get('Metadata', {}).get('sha256') != item['sha256']:
            raise ValueError('release object already exists with different content: '+key)
        return
    before = path.stat()
    if before.st_size != item['bytes']:
        raise ValueError('artifact size changed before publication')
    s3.upload_file(str(path), bucket, key, ExtraArgs={
        'Metadata': {'sha256': item['sha256']},
        'CacheControl': 'public, max-age=31536000, immutable',
        'ContentType': 'application/json' if path.suffix == '.json' else 'application/octet-stream',
    })
    after = path.stat()
    if (before.st_ino, before.st_size, before.st_mtime_ns) != (after.st_ino, after.st_size, after.st_mtime_ns):
        raise ValueError('artifact changed during publication')


def add_storage_arguments(parser):
    parser.add_argument('--endpoint', required=True)
    parser.add_argument('--region', type=signing_region, default='auto', help='S3 signing region (default: auto)')
    parser.add_argument('--public-origin', required=True)
    parser.add_argument('--bucket', required=True)
    parser.add_argument('--credentials', required=True, type=Path)


def release_client(args):
    return s3_client(endpoint=https_origin(args.endpoint), region=args.region, **credentials(args.credentials))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--source', type=Path, default=Path(__file__).resolve().parents[1])
    add_storage_arguments(parser)
    parser.add_argument('--version', required=True)
    parser.add_argument('--runtime', required=True, type=Path)
    parser.add_argument('--tools', required=True, type=Path)
    parser.add_argument('--installer', required=True, type=Path)
    parser.add_argument('--dashboard', type=Path)
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--archive-bucket', help='bucket for the runtime archives; needs --archive-origin')
    parser.add_argument('--archive-origin', help='public HTTPS origin of --archive-bucket')
    args = parser.parse_args()
    if (args.archive_bucket is None) != (args.archive_origin is None):
        parser.error('give both --archive-bucket and --archive-origin, or neither')
    if not VERSION.fullmatch(args.version) or args.version in ('.', '..'):
        parser.error('invalid release version')
    origin = https_origin(args.public_origin)
    s3 = release_client(args)
    archives = (args.archive_bucket, https_origin(args.archive_origin)) if args.archive_bucket else None
    item = publish(s3, args.bucket, origin, args.version, args.source, args.runtime,
                   args.tools, args.installer, args.dashboard, args.output, archives)
    print(json.dumps(item, sort_keys=True))


def publish(s3, bucket, origin, version, source, directory, tools, installer, dashboard, output, archives=None):
    """Upload the artifacts, then runtime.json and the manifest last. Return the manifest's descriptor.

    `archives` is None or (bucket, origin) of the runtime archives.
    """
    runtime = json.loads((directory/'release.json').read_bytes())
    control = control_archive(directory, runtime)
    verify_sources(source, runtime, tools, installer, control)
    archives_in = {}
    for kind, (name, _, _) in ARCHIVES.items():
        if not isinstance(runtime.get(name), str):
            raise ValueError('release.json names no '+kind+' archive')
        archives_in[kind] = directory/runtime[name]
        if archives_in[kind].parent.resolve() != directory.resolve():
            raise ValueError(kind+' archive must be in the release directory')
    prefix = 'releases/cuenca/'+version+'/'
    items = {}
    inputs = dict(archives_in, tools=tools, installer=installer)
    if dashboard:
        inputs['dashboard'] = dashboard
    inputs['control'] = control
    names = [p.name for p in inputs.values()]
    if len(set(names)) != len(names):
        raise ValueError('release artifacts must have different names')
    # The bucket and the key of each artifact.
    places = {kind: (bucket, prefix+path.name) for kind, path in inputs.items()}
    if archives is not None:
        for kind, path in archives_in.items():
            places[kind] = (archives[0], 'runtimes/'+runtime[ARCHIVES[kind][1]]+path.name[path.name.index('.'):])
    # Check every artifact before the first upload.
    for kind, path in inputs.items():
        item = descriptor(path, origin, prefix)
        if places[kind][0] != bucket:
            item['url'] = archives[1]+'/'+places[kind][1]
        if kind in ARCHIVES and (item['sha256'], item['bytes']) != (runtime[ARCHIVES[kind][1]], runtime[ARCHIVES[kind][2]]):
            raise ValueError(kind+' archive differs from its release')
        if kind == 'control' and (item['sha256'], item['bytes']) != (runtime['control_sha256'], runtime['control_bytes']):
            raise ValueError('control archive differs from its release')
        items[kind] = item
    for kind, path in inputs.items():
        put(s3, *places[kind], path, items[kind])
        if places[kind][0] != bucket:
            verify_public_size(items[kind]['url'], items[kind]['bytes'])
    # Runtime metadata contains public identities only; omit builder transport paths.
    runtime = public_runtime(runtime)
    runtime['archive_url'], runtime['rootfs_url'] = items['runtime']['url'], items['rootfs']['url']
    manifest = dict(schema=1, version=version, source_revision=runtime['cuenca_revision'],
                    artifacts=items, runtime=runtime)
    output.mkdir(parents=True, exist_ok=True)
    for name, value in [('runtime.json', runtime), ('manifest.json', manifest)]:
        path = output/name
        path.write_text(json.dumps(value, sort_keys=True, indent=2)+'\n')
        item = descriptor(path, origin, prefix)
        put(s3, bucket, prefix+name, path, item)
        if name == 'runtime.json':
            verify_public_metadata(item['url'], path.read_bytes())
    return item


if __name__ == '__main__':
    main()
