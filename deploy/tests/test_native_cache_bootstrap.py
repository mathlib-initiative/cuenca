"""Local native bootstrap validates metadata and copies only through reflinks."""
import fcntl
import gzip
import hashlib
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import native_cache_bootstrap as bootstrap


class NativeCacheBootstrapTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.source = self.root / 'downloads'
        self.source.mkdir()
        self.cache = self.root / ('e' * 64)
        self.map = self.root / 'outputs.jsonl'
        self.manifest = self.root / 'manifest.jsonl.gz'
        self.names = ['1' * 16 + '.ltar', '2' * 16 + '.ltar']
        for index, name in enumerate(self.names):
            (self.source / name).write_bytes(('archive-' + str(index)).encode())
        self.options = dict(artifact_directory=str(self.source), cache_directory=str(self.cache),
                            cache_key='e' * 64, map_file=str(self.map), manifest_file=str(self.manifest),
                            toolchain='leanprover/lean4:v4.37.0-rc1', trust_verified_downloads=True,
                            uid=os.getuid(), gid=os.getgid())
        self.rows = [['A', '3' * 16, self.names[0], 'a' * 64],
                     ['B', '4' * 16, self.names[1], 'b' * 64]]
        self.metadata()

    def metadata(self, rows=None, mapping=None):
        rows = self.rows if rows is None else rows
        mapping = [[row[1], row[2]] for row in rows] if mapping is None else mapping
        self.map.write_text('\n'.join(json.dumps(x) for x in ['2026-03-17', *mapping]) + '\n')
        self.options['map_sha256'] = hashlib.sha256(self.map.read_bytes()).hexdigest()
        header = dict(toolchain=self.options['toolchain'], map_sha256=self.options['map_sha256'], modules=len(rows))
        self.manifest.write_bytes(gzip.compress(('\n'.join(json.dumps(x) for x in [header, *rows]) + '\n').encode()))
        self.options['manifest_sha256'] = hashlib.sha256(self.manifest.read_bytes()).hexdigest()

    @staticmethod
    def fake_clone(destination_fd, operation, source_fd):
        # The test filesystem need not implement Linux FICLONE.
        if operation != bootstrap.FICLONE:
            raise AssertionError('unexpected ioctl')
        os.write(destination_fd, os.read(source_fd, 1024))

    def run_bootstrap(self, **overrides):
        with patch.object(bootstrap.fcntl, 'ioctl', side_effect=self.fake_clone) as clone:
            result = bootstrap.bootstrap(**(self.options | overrides))
        return result, clone

    def test_reflink_then_idempotent_skip_and_only_metadata_hashing(self):
        with patch.object(bootstrap.hashlib, 'sha256', wraps=hashlib.sha256) as hashes:
            result, clone = self.run_bootstrap()
        self.assertEqual(hashes.call_count, 2)
        self.assertEqual(clone.call_count, 2)
        self.assertEqual((result['cloned'], result['missing']), (2, 0))
        self.assertFalse(result['artifact_contents_rehashed'])
        for name in self.names:
            target = self.cache / 'artifacts' / name
            self.assertEqual(target.read_bytes(), (self.source / name).read_bytes())
            self.assertEqual(target.stat().st_mode & 0o777, 0o444)
            self.assertNotEqual(target.stat().st_ino, (self.source / name).stat().st_ino)
        repeated, clone = self.run_bootstrap()
        clone.assert_not_called()
        self.assertEqual(repeated['existing'], 2)
        self.assertFalse((self.cache / 'outputs').exists())
        receipt = json.loads(next(self.cache.glob('bootstrap-*.json')).read_text())
        self.assertEqual(receipt, repeated)

    def test_missing_archive_is_a_miss_and_next_run_can_fill_it(self):
        (self.source / self.names[1]).unlink()
        result, _ = self.run_bootstrap()
        self.assertEqual((result['cloned'], result['missing']), (1, 1))
        (self.source / self.names[1]).write_bytes(b'recovered')
        repeated, _ = self.run_bootstrap()
        self.assertEqual((repeated['cloned'], repeated['existing'], repeated['missing']), (1, 1, 0))

    def test_requires_explicit_trust_and_matching_environment_directory(self):
        for overrides in ({'trust_verified_downloads': False}, {'cache_key': 'd' * 64}):
            with self.subTest(overrides=overrides), self.assertRaises(ValueError):
                self.run_bootstrap(**overrides)
        self.assertFalse(self.cache.exists())

    def test_missing_parent_is_not_created_or_chowned(self):
        parent = self.root / 'operator-must-create-this'
        with self.assertRaisesRegex(ValueError, 'parent directory must already exist'):
            self.run_bootstrap(cache_directory=str(parent / self.options['cache_key']))
        self.assertFalse(parent.exists())

    def test_metadata_pins_duplicates_and_correspondence_fail_before_writes(self):
        self.map.write_text('corrupt')
        with self.assertRaisesRegex(ValueError, 'digest'):
            self.run_bootstrap()
        for rows, mapping in ((self.rows, [['3' * 16, self.names[0]]] * 2),
                              (self.rows, [['3' * 16, self.names[1]], ['4' * 16, self.names[0]]]),
                              ([self.rows[0], self.rows[0]], None),
                              ([['A', '3' * 16, '../bad.ltar', 'a' * 64]], None)):
            self.metadata(rows, mapping)
            with self.assertRaises(ValueError):
                self.run_bootstrap()
        self.assertFalse(self.cache.exists())

    def test_toolchain_mismatch_and_decompression_limit(self):
        with self.assertRaisesRegex(ValueError, 'toolchain'):
            self.run_bootstrap(toolchain='another-toolchain')
        with patch.object(bootstrap, 'METADATA_LIMIT', len(self.manifest.read_bytes()) + 20):
            with self.assertRaisesRegex(ValueError, 'size limit'):
                self.run_bootstrap()

    def test_live_cache_lock_blocks_bootstrap(self):
        self.cache.mkdir()
        with (self.cache / 'cuenca.lock').open('w') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaises(BlockingIOError):
                self.run_bootstrap()
        self.assertFalse((self.cache / 'artifacts').exists())

    def test_reflink_error_has_no_full_copy_fallback_or_partial_artifact(self):
        with patch.object(bootstrap.fcntl, 'ioctl', side_effect=OSError('unsupported reflink')):
            with self.assertRaisesRegex(OSError, 'unsupported reflink'):
                bootstrap.bootstrap(**self.options)
        self.assertEqual(list((self.cache / 'artifacts').iterdir()), [])
        self.assertEqual(list(self.cache.glob('bootstrap-*.json')), [])
        self.run_bootstrap()

    def test_symlinks_and_special_files_are_not_imported_or_followed(self):
        original = self.source / self.names[0]
        original.unlink()
        original.symlink_to(self.source / self.names[1])
        with self.assertRaises(OSError):
            self.run_bootstrap()
        original.unlink()
        os.mkfifo(original)
        with self.assertRaisesRegex(ValueError, 'regular file'):
            self.run_bootstrap()
        original.unlink()
        original.write_bytes(b'restored')
        (self.cache / 'artifacts' / self.names[0]).symlink_to(original)
        with self.assertRaisesRegex(ValueError, 'regular file'):
            self.run_bootstrap()

    def test_redirected_artifact_directory_rejected(self):
        self.cache.mkdir()
        (self.cache / 'artifacts').symlink_to(self.source, target_is_directory=True)
        with self.assertRaisesRegex(ValueError, 'symlink'):
            self.run_bootstrap()

    def test_concurrent_source_change_aborts_atomic_publication(self):
        def changed(destination, operation, source):
            self.fake_clone(destination, operation, source)
            (self.source / self.names[0]).write_bytes(b'changed-after-clone')
        with patch.object(bootstrap.fcntl, 'ioctl', side_effect=changed):
            with self.assertRaisesRegex(ValueError, 'changed during reflink'):
                bootstrap.bootstrap(**self.options)
        self.assertEqual(list((self.cache / 'artifacts').iterdir()), [])
        self.assertEqual(list(self.cache.glob('bootstrap-*.json')), [])


if __name__ == '__main__':
    unittest.main()
