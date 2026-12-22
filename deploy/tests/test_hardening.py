import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import remote_transfer
from transfers import Transfers, file_lock


class LocalTransport:
    """Execute the actual remote Python in child processes, with connection loss."""
    def __init__(self):
        self.interrupt_upload = False
        self.interrupt_download = False
        self.calls = []

    def ssh(self, node, args, **kwargs):
        action, payload = args[-2], json.loads(args[-1])
        self.calls.append((action, payload))
        args = [sys.executable, *args[1:]]
        if action == "upload" and self.interrupt_upload:
            self.interrupt_upload = False
            stream = kwargs.pop("stdin")
            # An SSH disconnect closes stdin after some bytes have reached the host.
            subprocess.run(args, input=stream.read(137), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            raise subprocess.CalledProcessError(255, "ssh")
        if action == "download" and self.interrupt_download:
            self.interrupt_download = False
            data = subprocess.check_output(args)
            kwargs["stdout"].write(data[:113])
            raise subprocess.CalledProcessError(255, "ssh")
        return subprocess.run(args, check=True, **kwargs)


class TransferTests(unittest.TestCase):
    def test_interrupted_upload_and_download_resume_actual_partial_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "input with spaces.bin"
            source.write_bytes(os.urandom(1024 * 64))
            remote = root / "remote" / "frozen.tar"
            local = LocalTransport()
            local.interrupt_upload = True
            transfer = Transfers(local, {})
            expected = transfer.upload(source, str(remote))
            self.assertEqual(remote.read_bytes(), source.read_bytes())
            offsets = [p["offset"] for a, p in local.calls if a == "upload"]
            self.assertEqual(offsets, [0, 137])
            local.interrupt_download = True
            output = root / "output.tar"
            transfer.download(str(remote), output, expected)
            self.assertEqual(output.read_bytes(), source.read_bytes())
            self.assertEqual([p["offset"] for a, p in local.calls if a == "download"], [0, 113])

    def test_mismatched_partial_fails_before_transfer(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source, remote, dest = (root / name for name in ("source", "remote", "dest"))
            source.write_bytes(b"abcdef")
            remote.write_bytes(b"xyz")
            local = LocalTransport()
            transfer = Transfers(local, {})
            with self.assertRaisesRegex(ValueError, "differs"):
                transfer.upload(source, str(remote))
            remote.write_bytes(source.read_bytes())
            dest.write_bytes(b"wrong")
            with self.assertRaisesRegex(ValueError, "differs"):
                transfer.download(str(remote), dest, remote_transfer.info(remote))

    def test_reconnect_is_bounded_and_remote_errors_are_not_retried(self):
        transfer = Transfers(LocalTransport(), {})
        for code, expected_calls in ((255, 3), (1, 1)):
            with patch.object(transfer, "query", side_effect=subprocess.CalledProcessError(code, "ssh")) as query:
                with self.assertRaises(subprocess.CalledProcessError):
                    transfer.retry(lambda: transfer.query("inspect"))
                self.assertEqual(query.call_count, expected_calls)
        with self.assertRaises(TimeoutError):
            Transfers(LocalTransport(), {}, duration=-1).remaining()

class LockTests(unittest.TestCase):
    def test_file_lock_excludes_another_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "result.lock"
            with file_lock(path):
                child = subprocess.Popen([sys.executable, "-c",
                    "import fcntl,sys; f=open(sys.argv[1],'a'); fcntl.flock(f,fcntl.LOCK_EX)", str(path)])
                try:
                    with self.assertRaises(subprocess.TimeoutExpired):
                        child.wait(timeout=0.2)
                finally:
                    child.terminate()
                    child.wait(timeout=3)


if __name__ == "__main__":
    unittest.main()
