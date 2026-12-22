import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]


def load(name):
    spec = importlib.util.spec_from_file_location('cuenca_release_'+name, ROOT/'release'/(name+'.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


installer = load('install')
bundler = load('bundle')
REVISION = 'c'*40


def tar_bytes(entries, compression=''):
    """entries: (name, type, mode, data)."""
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode='w'+(':'+compression if compression else '')) as target:
        for name, kind, mode, data in entries:
            entry = tarfile.TarInfo(name)
            entry.type, entry.mode = kind, mode
            entry.linkname = 'target' if kind == tarfile.SYMTYPE else ''
            entry.size = len(data or b'')
            target.addfile(entry, io.BytesIO(data) if data else None)
    return raw.getvalue()


class Extraction(unittest.TestCase):
    def archive(self, root, name, kind=tarfile.REGTYPE):
        archive = root/'bundle.tar'
        with tarfile.open(archive, 'w') as target:
            entry = tarfile.TarInfo(name)
            entry.type = kind
            entry.linkname = '/etc/passwd' if kind == tarfile.SYMTYPE else ''
            entry.size = 1 if kind == tarfile.REGTYPE else 0
            target.addfile(entry, io.BytesIO(b'x') if entry.size else None)
        return archive

    def test_rejects_escape_and_links(self):
        for name, kind in [('../outside',tarfile.REGTYPE),('/outside',tarfile.REGTYPE),('link',tarfile.SYMTYPE)]:
            with self.subTest(name=name), tempfile.TemporaryDirectory() as directory:
                root=Path(directory);destination=root/'out';destination.mkdir()
                with self.assertRaises(ValueError):
                    installer.extract(self.archive(root,name,kind),destination)
                self.assertEqual(list(destination.iterdir()),[])

    def test_extracts_regular_bundle(self):
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory);destination=root/'out';destination.mkdir()
            installer.extract(self.archive(root,'bin/cuenca'),destination)
            self.assertEqual((destination/'bin/cuenca').read_bytes(),b'x')

    def test_download_rejects_unsafe_origin_before_network(self):
        for url in ['http://example.com/file','https://user:secret@example.com/file','file:///tmp/file']:
            with self.subTest(url=url), self.assertRaises(ValueError):
                installer.download(url,Path('/unused'),'a'*64,1,10)


class Install(unittest.TestCase):
    EXPECTED = 'd'*64

    def setUp(self):
        temporary = tempfile.TemporaryDirectory(); self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.prefix = self.root/'prefix'
        bundle = self.root/'tools.tar.gz'
        bundle.write_bytes(tar_bytes([('bin', tarfile.DIRTYPE, 0o755, None),
                                      ('bin/cuenca', tarfile.REGTYPE, 0o755, b'#!/bin/sh\n')], 'gz'))
        manifest = self.root/'manifest.json'
        manifest.write_text(json.dumps({'schema': 1, 'version': 'v1', 'artifacts': {'tools': {
            'url': 'https://example.org/tools.tar.gz', 'sha256': 'e'*64, 'bytes': bundle.stat().st_size}}}))
        sources = {'https://example.org/manifest.json': manifest, 'https://example.org/tools.tar.gz': bundle}
        # Digest checks have their own tests; these tests cover the installed tree.
        fake = patch.object(installer, 'download', lambda url, destination, *rest: shutil.copyfile(sources[url], destination))
        fake.start(); self.addCleanup(fake.stop)

    def install(self):
        return installer.install('https://example.org/manifest.json', self.EXPECTED, self.prefix)

    def test_install_is_readable_under_private_umask(self):
        previous = os.umask(0o077)
        try:
            entry = self.install()
        finally:
            os.umask(previous)
        self.assertTrue(entry.is_file())
        for path in (self.prefix, self.prefix/self.EXPECTED, self.prefix/self.EXPECTED/'bin'):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o755, path)
        self.assertEqual(stat.S_IMODE((self.prefix/self.EXPECTED/'release.json').stat().st_mode), 0o644)
        self.assertEqual(self.install(), entry)

    def test_running_tools_leaves_the_same_release_reinstallable(self):
        paths = ('bin/cuenca', 'python/cuenca/__init__.py', 'python/cuenca/__main__.py', 'python/cuenca/cli.py')
        entries = [(name, tarfile.REGTYPE, 0o755 if name == 'bin/cuenca' else 0o644, (ROOT/name).read_bytes())
                   for name in paths]
        entries.append(('deploy/scripts/shared.py', tarfile.REGTYPE, 0o644, b'MESSAGE = "ready"\n'))
        for command in ('cluster', 'worker'):
            entries.append((f'deploy/scripts/{command}.py', tarfile.REGTYPE, 0o644,
                            b'import shared\nprint(shared.MESSAGE)\n'))
        bundle = self.root/'tools.tar.gz'
        bundle.write_bytes(tar_bytes(entries, 'gz'))
        manifest = self.root/'manifest.json'
        document = json.loads(manifest.read_text())
        document['artifacts']['tools']['bytes'] = bundle.stat().st_size
        manifest.write_text(json.dumps(document))

        interpreters = self.root/'interpreters'
        interpreters.mkdir()
        (interpreters/'python3').symlink_to(sys.executable)
        env = dict(os.environ, PATH=str(interpreters) + os.pathsep + os.defpath)
        env.pop('PYTHONDONTWRITEBYTECODE', None)
        env.pop('PYTHONPYCACHEPREFIX', None)

        entry = self.install()
        for command in ('cluster', 'worker'):
            result = subprocess.run([entry, command, '--help'], env=env, check=True, capture_output=True, text=True)
            self.assertEqual(result.stdout, 'ready\n')
        self.assertEqual(self.install(), entry)

    def test_install_rejects_changed_existing_release(self):
        self.install()
        (self.prefix/self.EXPECTED/'bin/cuenca').write_bytes(b'#!/bin/sh\nplanted\n')
        with self.assertRaisesRegex(ValueError, 'installed immutable release differs'):
            self.install()
        (self.prefix/self.EXPECTED/'bin/cuenca').unlink()
        with self.assertRaisesRegex(ValueError, 'installed immutable release differs'):
            self.install()

    def test_install_rejects_existing_release_that_is_not_a_directory(self):
        self.prefix.mkdir(mode=0o755)
        (self.root/'elsewhere').mkdir()
        (self.prefix/self.EXPECTED).symlink_to(self.root/'elsewhere')
        with self.assertRaisesRegex(ValueError, 'installed release must be a directory'):
            self.install()

    def test_install_rejects_prefix_writable_by_others(self):
        for mode in (0o775, 0o757):
            with self.subTest(mode=oct(mode)):
                self.prefix.mkdir(exist_ok=True)
                self.prefix.chmod(mode)
                with self.assertRaisesRegex(ValueError, 'installation prefix must be a directory'):
                    self.install()
                self.assertEqual(list(self.prefix.iterdir()), [])

    def test_install_accepts_identical_release_from_concurrent_installer(self):
        self.install()
        # The other installer renamed its release after this one checked.
        with patch.object(installer.os.path, 'lexists', return_value=False):
            self.install()
        (self.prefix/self.EXPECTED/'bin/cuenca').write_bytes(b'changed')
        with patch.object(installer.os.path, 'lexists', return_value=False):
            with self.assertRaisesRegex(ValueError, 'installed immutable release differs'):
                self.install()


class Bundle(unittest.TestCase):
    def package(self, entries, destination):
        with patch.object(bundler.subprocess, 'check_output', side_effect=[REVISION+'\n', tar_bytes(entries)]):
            return bundler.package(ROOT, REVISION, destination)

    def test_modes_do_not_depend_on_builder_umask(self):
        entries = [('bin/cuenca', tarfile.REGTYPE, 0o775, b'x'),
                   ('python/cuenca/', tarfile.DIRTYPE, 0o775, None), ('python/cuenca/a.py', tarfile.REGTYPE, 0o664, b'y'),
                   ('README.md', tarfile.REGTYPE, 0o644, b'z')]
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)/'tools.tar.gz'
            self.package(entries, output)
            with tarfile.open(output) as result:
                modes = {member.name: member.mode for member in result}
        self.assertEqual(modes, {'cuenca-source.json': 0o644, 'bin/cuenca': 0o755, 'python/cuenca': 0o755, 'python/cuenca/a.py': 0o644})

    def test_failed_run_leaves_no_output(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)/'tools.tar.gz'
            with self.assertRaisesRegex(ValueError, 'only regular files'):
                self.package([('bin/cuenca', tarfile.REGTYPE, 0o755, b'x'), ('bin/link', tarfile.SYMTYPE, 0o777, None)], output)
            self.assertEqual(list(Path(directory).iterdir()), [])
            self.package([('bin/cuenca', tarfile.REGTYPE, 0o755, b'x')], output)
            self.assertEqual(list(Path(directory).iterdir()), [output])
            with self.assertRaises(FileExistsError):
                self.package([('bin/cuenca', tarfile.REGTYPE, 0o755, b'x')], output)


if __name__ == '__main__': unittest.main()
