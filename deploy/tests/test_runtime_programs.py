"""The runtime programs: the user client stays out of the image, and the control archive takes two of them."""
import gzip
import importlib.util
import os
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('runtime_builder', Path(__file__).resolve().parents[1]/'runtime/build.py')
builder = importlib.util.module_from_spec(spec)
spec.loader.exec_module(builder)


class RuntimePrograms(unittest.TestCase):
    def test_user_client_is_not_built_into_runtime(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binaries = root/'bin'
            binaries.mkdir()
            packages = [builder.MODULE+'/cmd/'+name for name in (*builder.REPORTING, 'cuenca-client')]
            commands = []

            def output(*args, **kwargs):
                if args[:2] == ('go', 'list'):
                    return '\n'.join(packages)
                return '\tmod\t'+builder.MODULE+'\t(devel)\n'

            def run(*args, **kwargs):
                commands.append(args)
                for name in builder.REPORTING:
                    (binaries/name).write_bytes(b'a'*40)

            with patch.object(builder, 'output', side_effect=output), patch.object(builder, 'run', side_effect=run):
                builder.build_programs(root, 'a'*40, binaries, {})
            self.assertNotIn(packages[-1], commands[0])
            self.assertTrue(all(p in commands[0] for p in packages[:-1]))


class ControlArchive(unittest.TestCase):
    """The control node gets the controller and the cache service of the runtime's build, without the image."""

    def programs(self, root, extra=()):
        binaries = root/'bin'
        binaries.mkdir()
        for name in (*builder.CONTROL_PROGRAMS, 'cuenca-host', *extra):
            (binaries/name).write_bytes(name.encode()*1000)
            (binaries/name).chmod(0o755)
        return binaries

    def test_layout_is_source_identity_then_the_two_programs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            record = builder.write_control_archive(self.programs(root), 'a'*40, root/builder.CONTROL_ARCHIVE)
            archive = root/'cuenca-control.tar.gz'
            self.assertEqual(record, dict(control_file='cuenca-control.tar.gz', control_sha256=builder.sha256(archive),
                                          control_bytes=archive.stat().st_size))
            with tarfile.open(archive, 'r:gz') as tar:
                members = tar.getmembers()
                self.assertEqual([(m.name, m.mode, m.type) for m in members],
                                 [('cuenca-source.json', 0o644, tarfile.REGTYPE),
                                  ('bin/cuenca-controller', 0o755, tarfile.REGTYPE),
                                  ('bin/cuenca-cache', 0o755, tarfile.REGTYPE)])
                for m in members:
                    self.assertEqual((m.uid, m.gid, m.uname, m.gname, m.mtime), (0, 0, '', '', 0))
                self.assertEqual(tar.extractfile(members[0]).read(), b'{"source_revision": "' + b'a'*40 + b'"}\n')
                self.assertEqual(tar.extractfile(members[1]).read(), b'cuenca-controller'*1000)
            with gzip.open(archive) as stream:
                stream.read()
            with archive.open('rb') as raw:
                header = raw.read(10)
            self.assertEqual(header[4:8], b'\0\0\0\0')  # gzip mtime
            self.assertEqual(header[3] & 0x08, 0)  # no file name

    def test_equal_programs_give_equal_bytes(self):
        archives = []
        for delay in (0, 1):
            with tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                binaries = self.programs(root, extra=('cuenca-prep',))
                for p in binaries.iterdir():
                    os.utime(p, (1000 + delay, 1000 + delay))
                builder.write_control_archive(binaries, 'b'*40, root/builder.CONTROL_ARCHIVE)
                archives.append((root/builder.CONTROL_ARCHIVE).read_bytes())
        self.assertEqual(archives[0], archives[1])

    def test_missing_program_revision_or_existing_output_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binaries = self.programs(root)
            with self.assertRaisesRegex(ValueError, 'full commit SHA'):
                builder.write_control_archive(binaries, 'main', root/'out.tar.gz')
            (binaries/'cuenca-cache').unlink()
            (binaries/'cuenca-cache').symlink_to(binaries/'cuenca-host')
            with self.assertRaisesRegex(ValueError, 'lacks the control programs cuenca-cache'):
                builder.write_control_archive(binaries, 'a'*40, root/'out.tar.gz')
            (binaries/'cuenca-cache').unlink()
            with self.assertRaisesRegex(ValueError, 'lacks the control programs cuenca-cache'):
                builder.write_control_archive(binaries, 'a'*40, root/'out.tar.gz')
            (binaries/'cuenca-cache').write_bytes(b'cache')
            (root/'out.tar.gz').write_bytes(b'')
            with self.assertRaises(FileExistsError):
                builder.write_control_archive(binaries, 'a'*40, root/'out.tar.gz')
            self.assertEqual(sorted(p.name for p in root.iterdir()), ['bin', 'out.tar.gz'])


if __name__ == '__main__':
    unittest.main()
