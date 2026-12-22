from pathlib import Path
import subprocess
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch
from test_deployment import load

GIB = 1024**3

BTRFS = ("btrfs", ["rw", "noatime", "user_subvol_rm_allowed", "subvolid=5"])
BALANCE = ["systemctl", "enable", "--now", "cuenca-data-balance.timer"]


class DataFilesystemTests(unittest.TestCase):
    """The Btrfs data filesystem of a host: creation, checks before a launch, and the unit."""

    def enable(self, configure, tmp, gib, mounts, image_bytes=None, state_files=(), allocation_fails=False, free=100 * GIB):
        """Enable the data filesystem in tmp with `free` bytes free on its disk. An existing image counts as fully allocated."""
        root = Path(tmp)
        (root / "systemd").mkdir()
        for name in ("unit", "cuenca-data-balance.service", "cuenca-data-balance.timer"):
            (root / name).write_text("[Unit]\n")
        image, state = root / "data.img", root / "state"
        if image_bytes is not None:
            with image.open("wb") as f:
                f.write(b"existing filesystem")
                f.truncate(image_bytes)
        for name in state_files:
            state.mkdir(exist_ok=True)
            (state / name).write_text("x")
        commands = []

        def run(*args, **kwargs):
            commands.append(list(args))
            if args[0] == "fallocate":
                with image.open("r+b" if image.exists() else "wb") as f:
                    if allocation_fails:
                        raise subprocess.CalledProcessError(1, args, stderr="No space left on device")
                    if image_bytes is None:
                        f.truncate(gib * 1024**3)

        with patch.object(configure, "run", side_effect=run), \
             patch.object(configure, "data_mount", side_effect=list(mounts)), \
             patch.object(configure.os, "geteuid", return_value=0), \
             patch.object(configure.shutil, "which", return_value="/usr/sbin/mkfs.btrfs"), \
             patch.object(configure.prerequisites.shutil, "disk_usage", return_value=SimpleNamespace(free=free)), \
             patch.object(configure.prerequisites, "data_allocation", side_effect=lambda size, path: 0 if path.exists() else size):
            configure.enable_data_filesystem(gib, root / "unit", image=image, mount=state, systemd=root / "systemd")
        return root, commands

    def test_a_new_host_gets_a_preallocated_image_and_the_unit(self):
        configure = load("configure_data_new", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            root, commands = self.enable(configure, tmp, 3, [None, BTRFS])
            self.assertEqual([c[0] for c in commands], ["systemctl", "fallocate", "mkfs.btrfs", "systemctl", "systemctl"])
            self.assertEqual(commands[1][1:3], ["-l", "3G"])
            self.assertEqual(commands[2], ["mkfs.btrfs", "-q", "-K", str(root / "data.img")])
            self.assertEqual(commands[-2:], [["systemctl", "enable", "--now", "cuenca-data.service"], BALANCE])
            for unit in ("cuenca-data-balance.service", "cuenca-data-balance.timer"):
                self.assertTrue((root / "systemd" / unit).exists())
            self.assertEqual((root / "data.img").stat().st_mode & 0o777, 0o600)
            self.assertTrue((root / "systemd" / "cuenca-data.service").exists())
            for service in ("cuenca-host.service", "cuenca-attempt@.service", "cuenca-attempts.path"):
                self.assertIn("Requires=cuenca-data.service", (root / "systemd" / (service + ".d") / "data.conf").read_text())

    def test_a_configured_host_reserves_the_existing_image(self):
        configure = load("configure_data_again", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            root, commands = self.enable(configure, tmp, 3, [BTRFS, BTRFS], image_bytes=3 * 1024**3, state_files=("maintenance.lock",))
            self.assertEqual(commands, [["systemctl", "daemon-reload"],
                                       ["fallocate", "-l", str(3 * 1024**3), str(root / "data.img")], BALANCE])
            with (root / "data.img").open("rb") as f:
                self.assertEqual(f.read(19), b"existing filesystem")

    def test_an_image_that_exists_is_mounted_and_never_formatted(self):
        configure = load("configure_data_image", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            root, commands = self.enable(configure, tmp, 3, [None, BTRFS], image_bytes=3 * 1024**3)
            self.assertEqual(commands[1:], [["fallocate", "-l", str(3 * 1024**3), str(root / "data.img")],
                                           ["systemctl", "enable", "--now", "cuenca-data.service"], BALANCE])
            with (root / "data.img").open("rb") as f:
                self.assertEqual(f.read(19), b"existing filesystem")

    def test_allocation_failure_stops_installation_and_preserves_existing_data(self):
        configure = load("configure_data_full", "host/configure.py")
        for image_bytes, mounted in ((None, None), (3 * 1024**3, None), (3 * 1024**3, BTRFS)):
            with self.subTest(image_bytes=image_bytes, mounted=mounted), tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(SystemExit, "cannot reserve the full data image.*No space left on device"):
                    self.enable(configure, tmp, 3, [mounted], image_bytes=image_bytes, allocation_fails=True)
                image = Path(tmp) / "data.img"
                if image_bytes is None:
                    self.assertFalse(image.exists())
                else:
                    self.assertEqual(image.stat().st_size, image_bytes)
                    with image.open("rb") as f:
                        self.assertEqual(f.read(19), b"existing filesystem")

    def test_a_new_image_must_leave_the_disk_margin_free(self):
        configure = load("configure_data_margin", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(SystemExit, "32 GiB must stay free for runtime images, toolchains and logs; set data_gib to 8 or less"):
                self.enable(configure, tmp, 10, [None], free=40 * GIB)
            # Nothing ran and no file changed: no unit, no image.
            self.assertEqual(list((Path(tmp) / "systemd").iterdir()), [])
            self.assertFalse((Path(tmp) / "data.img").exists())
        # A full image needs only the space that an installation writes.
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaisesRegex(SystemExit, "has 1.0 GiB free beside the data image .*; remove other files"):
                self.enable(configure, tmp, 3, [BTRFS, BTRFS], image_bytes=3 * GIB, free=GIB)
        with tempfile.TemporaryDirectory() as tmp:
            root, commands = self.enable(configure, tmp, 3, [BTRFS, BTRFS], image_bytes=3 * GIB, free=5 * GIB)
            self.assertEqual(commands[1][0], "fallocate")

    def test_refusals(self):
        configure = load("configure_data_refusals", "host/configure.py")
        cases = dict(
            files_in_the_state_directory=dict(gib=3, mounts=[None], state_files=("results",)),
            image_of_another_size=dict(gib=3, mounts=[None], image_bytes=1024**3),
            another_filesystem=dict(gib=3, mounts=[("xfs", ["rw"]), ("xfs", ["rw"])]),
            no_deletion_by_the_owner=dict(gib=3, mounts=[("btrfs", ["rw"]), ("btrfs", ["rw"])]),
            mount_failed=dict(gib=3, mounts=[None, None]),
        )
        for name, case in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                with self.assertRaises(SystemExit):
                    self.enable(configure, tmp, **case)
        for size in (-1, 1.5, "3", True):
            with self.subTest(size=size), self.assertRaises(SystemExit):
                configure.enable_data_filesystem(size, Path("unit"))

    def test_no_setting_changes_nothing_but_checks_the_free_space(self):
        configure = load("configure_data_none", "host/configure.py")
        with patch.object(configure, "run") as run, patch.object(configure, "data_mount") as mount, \
             patch.object(configure.prerequisites, "check_disk", return_value=dict(path="/var/lib", free_after_gib=20.0)) as check:
            configure.enable_data_filesystem(0, Path("unit"), toolchains=2)
            check.assert_called_once_with(0, configure.DATA_IMAGE, 2)
            check.side_effect = ValueError("/var/lib needs 13.0 GiB free for deployment, has 1.0 GiB")
            with self.assertRaisesRegex(SystemExit, "13.0 GiB"):
                configure.enable_data_filesystem(0, Path("unit"))
        run.assert_not_called()
        mount.assert_not_called()

    def test_precheck_refuses_a_missing_mount_and_a_deletion_backlog(self):
        precheck = load("precheck_data", "host/precheck.py")
        with tempfile.TemporaryDirectory() as tmp:
            mounts = Path(tmp) / "mounts"
            state = "/var/lib/cuenca"
            good = "/dev/loop0 " + state + " btrfs rw,noatime,user_subvol_rm_allowed,subvolid=5 0 0\n"
            listing = type("listing", (), {"returncode": 0, "stdout": ""})
            with patch.object(precheck.subprocess, "run", return_value=listing) as run:
                mounts.write_text("/dev/sda1 / ext4 rw 0 0\n")
                precheck.ensure_data_filesystem({}, state, mounts)
                run.assert_not_called()
                with self.assertRaises(SystemExit):
                    precheck.ensure_data_filesystem({"data_gib": 300}, state, mounts)
                mounts.write_text("/dev/loop0 " + state + " btrfs rw,noatime 0 0\n")
                with self.assertRaises(SystemExit):
                    precheck.ensure_data_filesystem({"data_gib": 300}, state, mounts)
                mounts.write_text(good)
                precheck.ensure_data_filesystem({"data_gib": 300}, state, mounts)
                self.assertEqual(run.call_args.args[0], ["btrfs", "subvolume", "list", "-d", state])
                listing.stdout = "ID 300 gen 9 top level 5 path DELETED\n" * (precheck.PENDING_DELETIONS_LIMIT + 1)
                with self.assertRaises(SystemExit):
                    precheck.ensure_data_filesystem({"data_gib": 300}, state, mounts)
                # The host unit's check reads only the mount.
                run.reset_mock()
                precheck.ensure_data_mount({"data_gib": 300}, state, mounts)
                run.assert_not_called()
                mounts.write_text("/dev/sda1 / ext4 rw 0 0\n")
                with self.assertRaises(SystemExit):
                    precheck.ensure_data_mount({"data_gib": 300}, state, mounts)
                listing.returncode, listing.stdout = 1, ""
                with self.assertRaises(SystemExit):
                    precheck.ensure_data_filesystem({"data_gib": 300}, state, mounts)

    def test_the_unit_mounts_with_direct_io_and_owner_deletion(self):
        unit = Path("host/systemd/cuenca-data.service").read_text()
        self.assertIn("--direct-io=on", unit)
        self.assertIn("-o noatime,nodiscard,user_subvol_rm_allowed", unit)
        self.assertIn("Before=docker.service cuenca-host.service", unit)
        configure = load("configure_data_unit", "host/configure.py")
        self.assertEqual(configure.DATA_UNIT, "cuenca-data.service")

    def test_the_balance_timer_keeps_the_reserve_of_the_data_filesystem_every_10_minutes(self):
        service = Path("host/systemd/cuenca-data-balance.service").read_text()
        timer = Path("host/systemd/cuenca-data-balance.timer").read_text()
        self.assertIn("ExecStart=/usr/bin/python3 -I /opt/cuenca/deployment/host/data_balance.py", service)
        self.assertIn("Requires=cuenca-data.service", service)
        self.assertIn("ConditionPathIsMountPoint=/var/lib/cuenca", service)
        # The service runs as root: it names no other user.
        self.assertNotIn("User=", service)
        self.assertIn("OnCalendar=*:0/10", timer)
        self.assertIn("WantedBy=timers.target", timer)
        configure = load("configure_data_balance", "host/configure.py")
        self.assertEqual(configure.DATA_BALANCE_UNITS, ("cuenca-data-balance.service", "cuenca-data-balance.timer"))
        # A host without a data filesystem gets neither unit from the generic copy.
        for unit in configure.DATA_BALANCE_UNITS:
            self.assertIn(unit, configure.SEPARATE_UNITS)

    def test_a_refused_filesystem_gets_no_balance_timer(self):
        configure = load("configure_data_no_balance", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            commands = []
            with patch.object(configure, "run", side_effect=lambda *args, **kwargs: commands.append(list(args))), \
                 patch.object(configure, "data_mount", return_value=("xfs", ["rw"])), \
                 patch.object(configure.os, "geteuid", return_value=0), \
                 patch.object(configure.shutil, "which", return_value="/usr/sbin/mkfs.btrfs"), \
                 patch.object(configure.prerequisites.shutil, "disk_usage", return_value=SimpleNamespace(free=100 * GIB)):
                root = Path(tmp)
                (root / "systemd").mkdir()
                for name in ("unit", "cuenca-data-balance.service", "cuenca-data-balance.timer"):
                    (root / name).write_text("[Unit]\n")
                with self.assertRaises(SystemExit):
                    configure.enable_data_filesystem(3, root / "unit", image=root / "data.img", mount=root / "state", systemd=root / "systemd")
            self.assertNotIn(BALANCE, commands)

    def test_generic_unit_copy_preserves_units_of_other_installers(self):
        configure = load("configure_unit_copy", "host/configure.py")
        with tempfile.TemporaryDirectory() as tmp:
            source, target = Path(tmp) / "payload", Path(tmp) / "systemd"
            source.mkdir()
            target.mkdir()
            for name in ("cuenca-host.service", "cuenca-data.service"):
                (source / name).write_text("payload " + name)
            configure.copy_units(source, target)
            self.assertEqual((target / "cuenca-host.service").read_text(), "payload cuenca-host.service")
            self.assertFalse((target / "cuenca-data.service").exists())

if __name__ == "__main__":
    unittest.main()
