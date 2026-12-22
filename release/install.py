#!/usr/bin/env python3
"""Install a pinned Cuenca tools bundle from a public or authenticated HTTPS origin."""
import argparse
import errno
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import stat
import tarfile
import tempfile
import urllib.parse
import urllib.request

MAX_MANIFEST = 1024 * 1024
MAX_BUNDLE = 128 * 1024 * 1024
MAX_EXPANDED = 512 * 1024 * 1024
SHA = re.compile(r'[a-f0-9]{64}\Z')


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def download(url, destination, digest, size, maximum):
    if not isinstance(digest, str) or not SHA.fullmatch(digest):
        raise ValueError('invalid expected SHA256')
    u = urllib.parse.urlsplit(url)
    if u.scheme != 'https' or not u.hostname or u.username or u.password or u.fragment:
        raise ValueError('download requires an HTTPS URL without user credentials')
    if size is not None and (type(size) is not int or not 0 < size <= maximum):
        raise ValueError('invalid download size')
    total = 0
    h = hashlib.sha256()
    request = urllib.request.Request(url, headers={'User-Agent': 'cuenca-installer/1', 'Accept-Encoding': 'identity'})
    with urllib.request.build_opener(NoRedirect()).open(request, timeout=60) as response:
        with Path(destination).open('xb') as out:
            while block := response.read(1024 * 1024):
                total += len(block)
                if total > maximum or (size is not None and total > size):
                    raise ValueError('download exceeds declared bound')
                h.update(block)
                out.write(block)
            out.flush()
            os.fsync(out.fileno())
    if (size is not None and total != size) or h.hexdigest() != digest:
        raise ValueError('download identity mismatch')


def extract(archive, destination):
    total, count = 0, 0
    seen = set()
    with tarfile.open(archive) as source:
        for member in source:
            path = PurePosixPath(member.name)
            if (path.is_absolute() or '..' in path.parts or member.name in seen
                    or not (member.isfile() or member.isdir())):
                raise ValueError('unsafe deployment bundle entry')
            seen.add(member.name)
            count += 1
            total += member.size
            if count > 50000 or total > MAX_EXPANDED:
                raise ValueError('deployment bundle exceeds extraction bounds')
            source.extract(member, destination, filter='data')


def private_directory(path, what):
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o022:
        raise ValueError(what+' must be a directory owned by this user and not writable by others')


def tree(root):
    """Describe every entry by type, owner, mode and content digest."""
    entries = {}
    for directory, names, files in os.walk(root):
        for name in names + files:
            path = Path(directory)/name
            info = path.lstat()
            if stat.S_ISREG(info.st_mode):
                with path.open('rb') as stream:
                    content = hashlib.file_digest(stream, 'sha256').hexdigest()
            elif stat.S_ISDIR(info.st_mode):
                content = None
            else:
                raise ValueError('installed release contains an entry that is not a file or directory')
            entries[str(path.relative_to(root))] = (stat.S_IFMT(info.st_mode), stat.S_IMODE(info.st_mode),
                                                    info.st_uid, content)
    return entries


def check_installed(contents, destination):
    # An existing immutable release is trusted only when it equals this verified bundle.
    private_directory(destination, 'installed release')
    if tree(destination) != tree(contents):
        raise ValueError('installed immutable release differs')


def install(manifest_url, expected, prefix):
    prefix = Path(prefix).absolute()
    if prefix.exists() and (prefix.is_symlink() or prefix.resolve() != prefix):
        raise ValueError('installation prefix must not contain symbolic links')
    try:
        prefix.mkdir(parents=True)
    except FileExistsError:
        pass
    else:
        prefix.chmod(0o755)
    if prefix.resolve() != prefix:
        raise ValueError('installation prefix must not contain symbolic links')
    private_directory(prefix, 'installation prefix')
    with tempfile.TemporaryDirectory(prefix='.install-', dir=prefix) as temporary:
        stage = Path(temporary)
        manifest_path = stage/'manifest.json'
        download(manifest_url, manifest_path, expected, None, MAX_MANIFEST)
        manifest = json.loads(manifest_path.read_text())
        if manifest.get('schema') != 1 or not re.fullmatch(r'[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}', manifest.get('version','')):
            raise ValueError('unsupported release manifest')
        item = manifest['artifacts']['tools']
        bundle = stage/'tools.tar.gz'
        download(item['url'], bundle, item['sha256'], item['bytes'], MAX_BUNDLE)
        contents = stage/'tools'
        contents.mkdir()
        extract(bundle, contents)
        if not (contents/'bin/cuenca').is_file():
            raise ValueError('release has no Cuenca entry point')
        shutil.copyfile(manifest_path, contents/'release.json')
        (contents/'release.json').chmod(0o644)
        # Service users need the tools, whatever the installer's umask is.
        # The data filter creates directories with the umask, not the bundle mode.
        for directory, _, _ in os.walk(contents):
            os.chmod(directory, 0o755)
        destination = prefix/expected
        if os.path.lexists(destination):
            check_installed(contents, destination)
        else:
            try:
                contents.rename(destination)
            except OSError as error:
                # A concurrent install of the same release finished first.
                if error.errno not in (errno.EEXIST, errno.ENOTEMPTY):
                    raise
                check_installed(contents, destination)
        link = stage/'current'
        link.symlink_to(destination.name)
        os.replace(link, prefix/'current')
    return prefix/'current/bin/cuenca'


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--manifest', required=True)
    p.add_argument('--sha256', required=True, help='manifest digest from the selected release')
    p.add_argument('--prefix', type=Path, default=Path('/opt/cuenca/tools'))
    args = p.parse_args()
    print(install(args.manifest, args.sha256, args.prefix))


if __name__ == '__main__':
    main()
