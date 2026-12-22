import hashlib
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('native_release', ROOT/'release/native_client.py')
native_release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(native_release)


class NativeRelease(unittest.TestCase):
    def test_build_metadata_binds_platform_and_bytes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            name = 'cuenca-client-linux-x86_64'
            (root/name).write_bytes(b'compiled client')
            metadata = dict(schema=1, source_revision='a'*40, toolchain=native_release.TOOLCHAIN,
                            platform='linux-x86_64', file=name, bytes=15,
                            sha256=hashlib.sha256(b'compiled client').hexdigest())
            (root/'build.json').write_text(json.dumps(metadata))
            self.assertEqual(native_release.read_build(root), (metadata, root/name))
            (root/name).write_bytes(b'different bytes')
            with self.assertRaisesRegex(ValueError, 'differs'):
                native_release.read_build(root)
            metadata['file'] = '../outside'
            (root/'build.json').write_text(json.dumps(metadata))
            with self.assertRaisesRegex(ValueError, 'metadata'):
                native_release.read_build(root)

    def test_toolchain_matches_runtime_pin(self):
        pins = json.loads((ROOT/"deploy/runtime/sources.json").read_text())
        self.assertEqual(native_release.TOOLCHAIN, pins["go_version"])

    def test_builder_rejects_moving_revision(self):
        with self.assertRaisesRegex(ValueError, 'full commit'):
            native_release.build(ROOT, 'main', Path('/unused'))


if __name__ == '__main__':
    unittest.main()
