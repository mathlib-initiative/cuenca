#!/usr/bin/env python3
"""Build and publish the native client independently of the cluster runtime."""
import argparse
import hashlib
import json
from pathlib import Path
import platform
import os
import re
import shutil
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
PLATFORMS = {('Linux', 'x86_64'): 'linux-x86_64', ('Darwin', 'arm64'): 'darwin-aarch64'}
REVISION = re.compile(r'[0-9a-f]{40}\Z')
TOOLCHAIN = 'go1.27.3'
TARGETS = {'linux-x86_64': ('linux', 'amd64'), 'darwin-aarch64': ('darwin', 'arm64')}


def sha256(path):
    with Path(path).open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def build(repo, revision, output, target=None):
    if not REVISION.fullmatch(revision):
        raise ValueError('revision must be a full commit SHA')
    actual = subprocess.check_output(['git', '-C', str(repo), 'rev-parse', revision+'^{commit}'], text=True).strip()
    if actual != revision:
        raise ValueError('source revision differs')
    target = target or PLATFORMS.get((platform.system(), platform.machine()))
    if target not in TARGETS:
        raise ValueError('select linux-x86_64 or darwin-aarch64')
    env = dict(os.environ, GOTOOLCHAIN='local', GOPROXY='off', GOWORK='off')
    go_version = subprocess.check_output(['go', 'env', 'GOVERSION'], text=True, env=env).strip()
    if go_version != TOOLCHAIN:
        raise ValueError('build with '+TOOLCHAIN)
    output = Path(output).absolute()
    if output.exists():
        raise FileExistsError('output directory already exists')
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='.native-client-', dir=output.parent) as temporary:
        stage = Path(temporary)
        archive = stage/'source.tar'
        with archive.open('wb') as stream:
            subprocess.run(['git', '-C', str(repo), 'archive', revision, 'go'], stdout=stream, check=True)
        with tarfile.open(archive) as source:
            source.extractall(stage, filter='data')
        project = stage/'go'
        executable = stage/'cuenca-client'
        goos, goarch = TARGETS[target]
        env.update(GOOS=goos, GOARCH=goarch, CGO_ENABLED='0')
        subprocess.run(['go', 'build', '-mod=readonly', '-trimpath', '-buildvcs=false',
                        '-ldflags=-s -w -X github.com/mathlib-initiative/cuenca/go/internal/buildinfo.revision='+revision, '-o', str(executable),
                        './cmd/cuenca-client'], cwd=project, env=env, check=True)
        if revision.encode() not in executable.read_bytes():
            raise ValueError('client does not contain the selected source revision')
        if target == PLATFORMS.get((platform.system(), platform.machine())):
            version = subprocess.check_output([str(executable), '--version'], text=True).strip()
            if revision not in version:
                raise ValueError('client does not report the selected source revision')
        result = stage/'result'
        result.mkdir()
        name = 'cuenca-client-'+target
        shutil.copyfile(executable, result/name)
        (result/name).chmod(0o755)
        metadata = dict(schema=1, source_revision=revision, toolchain=TOOLCHAIN, platform=target,
                        file=name, sha256=sha256(result/name), bytes=(result/name).stat().st_size)
        (result/'build.json').write_text(json.dumps(metadata, indent=2, sort_keys=True)+'\n')
        result.rename(output)
    return metadata


def read_build(directory):
    directory = Path(directory)
    metadata = json.loads((directory/'build.json').read_text())
    fields = {'schema', 'source_revision', 'toolchain', 'platform', 'file', 'sha256', 'bytes'}
    if (set(metadata) != fields or metadata['schema'] != 1
            or not isinstance(metadata['source_revision'], str) or not REVISION.fullmatch(metadata['source_revision'])
            or metadata['toolchain'] != TOOLCHAIN or metadata['platform'] not in PLATFORMS.values()
            or metadata['file'] != 'cuenca-client-'+metadata['platform']):
        raise ValueError('invalid native client build metadata')
    binary = directory/metadata['file']
    if (binary.is_symlink() or not binary.is_file() or type(metadata['bytes']) is not int
            or not 0 < metadata['bytes'] <= 256*1024**2 or binary.stat().st_size != metadata['bytes']
            or sha256(binary) != metadata['sha256']):
        raise ValueError('native client binary differs from build metadata')
    return metadata, binary


def publish(args):
    # Reuse the cluster release uploader's credential and immutable-object rules.
    from publish import credentials, descriptor, https_origin, put, verify_public_metadata, VERSION
    if not VERSION.fullmatch(args.version) or args.version in ('.', '..'):
        raise ValueError('invalid client release version')
    builds = [read_build(directory) for directory in args.build]
    identities = {(metadata['source_revision'], metadata['toolchain']) for metadata, _ in builds}
    if len(identities) != 1 or len({m['platform'] for m, _ in builds}) != len(builds):
        raise ValueError('client builds must have one source revision and distinct platforms')
    origin, endpoint = https_origin(args.public_origin), https_origin(args.endpoint)
    credential = credentials(args.credentials)
    import boto3
    s3 = boto3.client('s3', endpoint_url=endpoint, region_name='auto',
                      aws_access_key_id=credential['access_key'], aws_secret_access_key=credential['secret_key'])
    prefix = 'releases/cuenca/client/'+args.version+'/'
    artifacts = {}
    for metadata, binary in builds:
        item = descriptor(binary, origin, prefix)
        put(s3, args.bucket, prefix+binary.name, binary, item)
        artifacts[metadata['platform']] = item
    revision, toolchain = next(iter(identities))
    manifest = dict(schema=1, kind='native-client', version=args.version, source_revision=revision,
                    toolchain=toolchain, artifacts=artifacts,
                    requirements=[])
    args.output.parent.mkdir(parents=True, exist_ok=True)
    data = (json.dumps(manifest, indent=2, sort_keys=True)+'\n').encode()
    args.output.write_bytes(data)
    item = descriptor(args.output, origin, prefix)
    put(s3, args.bucket, prefix+args.output.name, args.output, item)
    verify_public_metadata(item['url'], data)
    return item


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='operation', required=True)
    builder = commands.add_parser('build')
    builder.add_argument('--platform', choices=sorted(TARGETS))
    builder.add_argument('--source', type=Path, default=ROOT)
    builder.add_argument('--revision', required=True)
    builder.add_argument('--output', type=Path, required=True)
    publisher = commands.add_parser('publish')
    publisher.add_argument('--build', action='append', type=Path, required=True)
    publisher.add_argument('--endpoint', required=True)
    publisher.add_argument('--public-origin', required=True)
    publisher.add_argument('--bucket', required=True)
    publisher.add_argument('--credentials', type=Path, required=True)
    publisher.add_argument('--version', required=True)
    publisher.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    result = build(args.source, args.revision, args.output, args.platform) if args.operation == 'build' else publish(args)
    print(json.dumps(result, sort_keys=True))


if __name__ == '__main__':
    main()
