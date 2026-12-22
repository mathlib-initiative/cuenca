"""Exercise packaging independently of a real compiler installation."""
import importlib.util
import io
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("driver_bundle", Path(__file__).resolve().parents[1] / "lake/bundle.py")
bundle = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bundle)


class DriverArchive(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        base = Path(temp.name)
        self.stock = base / "stock"
        self.extra = base / "additions"
        self.output = base / "bundle.tar.zst"
        for path in [self.stock / "bin/lean", self.extra / "bin/cuenca-build-driver",
                     *(self.extra / "libexec/cuenca-lake" / t for t in ("lean", "leanir", "leantar"))]:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("#!/bin/sh\necho compiler\n")
            path.chmod(0o755)
        self.marker = self.extra / "share/cuenca/driver-v1"
        self.marker.parent.mkdir(parents=True)
        self.marker.write_bytes(b"1\n")

    def test_reject_unsafe_layouts(self):
        for name in ("../escape", "default", "", "x/y", "X"):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "ID"):
                bundle.archive(self.stock, self.extra, self.output, alternatives={name: (self.stock, self.extra)})
        for directory in (self.extra, self.stock):
            with self.assertRaisesRegex(ValueError, "inside"):
                bundle.archive(self.stock, self.extra, directory / "recursive.tar.zst")
        (self.extra / "bin/lean").write_text("replacement")
        with self.assertRaisesRegex(ValueError, "overwrite"):
            bundle.archive(self.stock, self.extra, self.output)

    def test_missing_helper_and_bad_marker(self):
        (self.extra / "libexec/cuenca-lake/leanir").unlink()
        with self.assertRaisesRegex(ValueError, "helper"):
            bundle.archive(self.stock, self.extra, self.output)
        self.marker.write_bytes(b"2\n")
        with self.assertRaisesRegex(ValueError, "marker"):
            bundle.archive(self.stock, self.extra, self.output)

    def test_mismatched_compiler(self):
        other = self.stock.with_name("other")
        shutil.copytree(self.stock, other)
        with (other / "bin/lean").open("a") as f:
            f.write("# same version, different binary\n")
        with self.assertRaisesRegex(ValueError, "different Lean"):
            bundle.archive(self.stock, self.extra, self.output, alternatives={"other": (other, self.extra)})

    @unittest.skipUnless(shutil.which("zstd"), "requires zstd")
    def test_extract_and_share_compiler(self):
        bundle.archive(self.stock, self.extra, self.output, alternatives={"second": (self.stock, self.extra)})
        raw = subprocess.check_output(["zstd", "-dc", self.output])
        with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
            archive.extractall(self.output.parent, filter="data")
        root = self.output.parent / "lean"
        self.assertEqual({p.name for p in root.iterdir()}, {"default", "second"})
        self.assertTrue((root / "default/bin/lean").samefile(root / "second/bin/lean"))
        for path in root.iterdir():
            self.assertTrue((path / "bin/cuenca-build-driver").is_file())
            self.assertEqual((path / "share/cuenca/driver-v1").read_bytes(), b"1\n")
