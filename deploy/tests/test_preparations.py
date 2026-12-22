"""Root's side of host source preparation: settings, view, launch authority, dispatcher and units."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from test_attempts import ROOT, attempts, config, launch, load

preparations = load("preparations_for_tests", "host/preparations.py")

COMMIT = "a" * 40
# The runtime image of the installed release record (/etc/cuenca/release.json).
IMAGE = "sha256:" + "a" * 64
VIEW = {"version": 1, "projects": {"rh": {"package_dir": "lean", "prepare": "post_update", "repository": "https://github.com/leanprover-community/riemann-hypothesis"},
                                   "other": {"package_dir": "lean", "prepare": "post_update", "repository": "https://github.com/o/other"}}}


def prepared(**block):
    return config(preparation=dict(dict(max_preparations=1), **block))


def record_state(tmp, name="req-p1", spec=None):
    """A state directory with one preparation record, as the host service writes it."""
    state = Path(tmp) / "state"
    record = state / "host" / "preparations" / "records" / name
    for directory in (record / "control", record / "out", state / "host" / "capture-mirrors", state / "host" / "git-mirrors"):
        directory.mkdir(parents=True)
    spec = spec or dict(version=1, name=name, project="rh", commit=COMMIT, deadline_seconds=600)
    # The record also carries the host's own resolution; root ignores it.
    (record / "record.json").write_text(json.dumps(dict(spec=spec, repository="https://evil.example/x", toolchain="x/y:z",
                                                        command=["sh", "-c", "id"], accepted="2026-11-27T00:00:00Z")))
    return state, record


class PreparationSettingsTests(unittest.TestCase):
    def test_settings_are_optional_and_bounded(self):
        self.assertIsNone(preparations.settings(config()))
        # The capture limits are constants within the machine's own (3 CPUs, 6144 MiB here).
        options = preparations.settings(prepared())
        self.assertEqual((options["cpus"], options["memory_mb"], options["scratch_mb"]), (3, 6144, 6144))
        self.assertEqual(preparations.settings(dict(prepared(), cpus=16, memory_mb=65536))["memory_mb"], preparations.CAPTURE_MEMORY_MB)
        for block in (dict(max_preparations=0), dict(max_preparations=1, prepare_seconds=900), dict(max_preparations=1, memory_mb=4096),
                      dict(max_preparations=1, cpus=2), dict(max_preparations=1, scratch_mb=64), dict(max_preparations=1, git_cache_bytes=1),
                      dict(max_preparations=1, image="x"), dict(git_cache_bytes=2**30)):
            with self.subTest(block=block), self.assertRaises(ValueError):
                preparations.settings(config(preparation=block))

    def test_the_host_service_gets_the_preparation_flags(self):
        host = launch.runtime_command(prepared(), "host")
        flags = dict(zip(host, host[1:]))
        self.assertEqual(flags["--max-preparations"], "1")
        self.assertNotIn("--max-preparation-deadline", flags)
        self.assertEqual(flags["--host-projects"], "/config/host-projects.json")
        # The free-space loop keeps the capture mirrors; they have no budget.
        self.assertNotIn("--capture-mirror-bytes", flags)
        self.assertNotIn("--max-preparations", launch.runtime_command(config(), "host"))

    def test_the_view_is_read_strictly(self):
        self.assertEqual(sorted(preparations.parse_view(json.dumps(VIEW))), ["other", "rh"])
        bad = [dict(VIEW, version=2), dict(VIEW, extra=1),
               {"version": 1, "projects": {"rh": dict(VIEW["projects"]["rh"], command="sh")}},
               {"version": 1, "projects": {"rh": dict(VIEW["projects"]["rh"], repository="https://gitlab.com/o/r")}},
               {"version": 1, "projects": {"RH": VIEW["projects"]["rh"]}}]
        for value in bad:
            with self.subTest(value=value), self.assertRaises(ValueError):
                preparations.parse_view(json.dumps(value))
        with self.assertRaises(ValueError):
            preparations.parse_view('{"version": 1, "projects": {"rh": {}}, "projects": {}}')

    def test_only_a_root_owned_view_is_used(self):
        if os.geteuid() == 0:
            self.skipTest("the check refuses files of other users")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "host-projects.json"
            path.write_text(json.dumps(VIEW))
            with self.assertRaisesRegex(ValueError, "root-owned"):
                preparations.load_view(path)

    def test_the_payload_view_is_installed_or_removed(self):
        with tempfile.TemporaryDirectory() as tmp:
            payload, target = Path(tmp) / "payload", Path(tmp) / "etc" / "host-projects.json"
            payload.mkdir()
            target.parent.mkdir()
            target.write_text("stale")
            with patch.object(preparations.os, "chown"):
                self.assertFalse(preparations.install_view(payload, target))
                self.assertFalse(target.exists())
                (payload / "host-projects.json").write_text(json.dumps(dict(VIEW, version=2)))
                with self.assertRaises(ValueError):
                    preparations.install_view(payload, target)
                self.assertFalse(target.exists())
                (payload / "host-projects.json").write_text(json.dumps(VIEW))
                self.assertTrue(preparations.install_view(payload, target))
            self.assertEqual(json.loads(target.read_text()), VIEW)
            self.assertEqual(target.stat().st_mode & 0o777, 0o644)


class PreparationLaunchTests(unittest.TestCase):
    def test_root_takes_only_the_project_and_the_commit(self):
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp)
            self.assertEqual(preparations.read_request("req-p1", state), ("rh", COMMIT))
            argv = preparations.command(prepared(), IMAGE, "req-p1", "rh", COMMIT, VIEW["projects"], state)
            text = " ".join(argv)
            self.assertNotIn("evil", text)
            self.assertEqual(argv[argv.index("--repository") + 1], VIEW["projects"]["rh"]["repository"])
            self.assertEqual(argv[argv.index("--package-dir") + 1], "lean")
            # The fixed native command, nothing from the record.
            self.assertEqual(argv[argv.index("sha256:" + "a" * 64) + 1:argv.index("--repository")], ["/opt/cuenca/cuenca-prep", "pinned"])
            self.assertEqual(argv[-4:], ["--output", "/out", "--control", "/control"])

    def test_the_container_sees_only_control_out_and_capture_mirrors(self):
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp)
            argv = preparations.command(prepared(), IMAGE, "req-p1", "rh", COMMIT, VIEW["projects"], state)
            mounts = [argv[i + 1] for i, item in enumerate(argv) if item == "--mount"]
            self.assertEqual(mounts, ["type=bind,src=%s,dst=/control,readonly" % (record / "control"),
                                      "type=bind,src=%s,dst=/out" % (record / "out"),
                                      "type=bind,src=%s,dst=/git-mirrors" % (state / "host" / "capture-mirrors")])
            text = " ".join(argv)
            for absent in ("host/git-mirrors", "docker.sock", "/etc/cuenca", "credentials", "--privileged", "--network", "-v "):
                self.assertNotIn(absent, text)
            for flag in ("--read-only", "--rm", "--init"):
                self.assertIn(flag, argv)
            flags = dict(zip(argv, argv[1:]))
            self.assertEqual((flags["--user"], flags["--cap-drop"], flags["--security-opt"], flags["--log-driver"]),
                             ("10001:10001", "ALL", "no-new-privileges", "none"))
            self.assertEqual((flags["--memory"], flags["--memory-swap"], flags["--cpus"], flags["--pids-limit"]), ("6144m", "6144m", "3", "512"))

    def test_refused_records_and_projects_start_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp, spec=dict(version=1, name="req-p1", project="rh", commit=COMMIT[:12], deadline_seconds=600))
            with self.assertRaises(ValueError):
                preparations.read_request("req-p1", state)
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp, spec=dict(version=1, name="other-p1", project="rh", commit=COMMIT, deadline_seconds=600))
            with self.assertRaises(ValueError):
                preparations.read_request("req-p1", state)
        for replace in ("record.json", "control", "out"):
            with self.subTest(link=replace), tempfile.TemporaryDirectory() as tmp:
                state, record = record_state(tmp)
                target = record / replace
                moved = Path(tmp) / ("real-" + replace)
                target.rename(moved)
                target.symlink_to(moved)
                with self.assertRaises((OSError, ValueError)):
                    preparations.read_request("req-p1", state)
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp)
            records = state / "host" / "preparations" / "records"
            records.rename(Path(tmp) / "elsewhere")
            records.symlink_to(Path(tmp) / "elsewhere")
            with self.assertRaises(OSError):
                preparations.read_request("req-p1", state)
        with tempfile.TemporaryDirectory() as tmp:
            state, record = record_state(tmp)
            (state / "host" / "capture-mirrors").rmdir()
            with self.assertRaises(OSError):
                preparations.read_request("req-p1", state)
        for project in ("absent",):
            with self.subTest(project=project), self.assertRaises(ValueError):
                preparations.command(prepared(), IMAGE, "req-p1", project, COMMIT, VIEW["projects"])
        with self.assertRaises(ValueError):
            preparations.command(config(), IMAGE, "req-p1", "rh", COMMIT, VIEW["projects"])
        with self.assertRaises(ValueError):
            preparations.read_request("../x")

    def test_precheck_runs_the_capture_container_of_the_installed_release(self):
        precheck = load("precheck_for_preparations", "host/precheck.py")
        with tempfile.TemporaryDirectory() as tmp:
            config_path, release = Path(tmp) / "config.json", Path(tmp) / "release.json"
            config_path.write_text(json.dumps(prepared()))
            release.write_text(json.dumps(dict(image=IMAGE)))
            with patch.object(precheck, "CONFIG", config_path), patch.object(precheck, "RELEASE", release), \
                 patch.object(precheck.os, "geteuid", return_value=0), patch.object(precheck, "ensure_free_space") as free, \
                 patch.object(precheck.preparations, "launch_command", return_value=["docker", "run"]) as built, \
                 patch.object(precheck.os, "execvp") as execute:
                precheck.main(["preparation", "req-p1"])
            free.assert_called_once()
            self.assertEqual(built.call_args.args[1:], (IMAGE, "req-p1"))
            execute.assert_called_once_with("docker", ["docker", "run"])


class PreparationDispatchTests(unittest.TestCase):
    def test_preparations_have_their_own_directory_unit_and_limit(self):
        with tempfile.TemporaryDirectory() as tmp:
            start = Path(tmp) / "state" / "host" / "preparations" / "start"
            start.mkdir(parents=True)
            for name in ("q-p2", "r-p1", "bad name"):
                (start / name).touch()
            started = []
            self.assertEqual(attempts.dispatch(Path(tmp) / "state", started.append, [].append, lambda: 0, lambda: 1, preparations.START), ["q-p2"])
            self.assertEqual(list(start.iterdir()), [])
            path = Path(tmp) / "config.json"
            path.write_text(json.dumps(prepared(max_preparations=3)))
            self.assertEqual(attempts.preparation_limit(path), 8)
            path.write_text(json.dumps(config()))
            self.assertEqual(attempts.preparation_limit(path), 0)
            with patch.object(attempts.subprocess, "run") as run:
                attempts.start_unit("r-p1", "cuenca-preparation")
                self.assertEqual(run.call_args.args[0][-1], "cuenca-preparation@r-p1.service")

    def test_units(self):
        unit = (ROOT / "host" / "systemd" / "cuenca-preparation@.service").read_text()
        for line in ("ExecStart=/usr/bin/python3 -I /opt/cuenca/deployment/host/precheck.py preparation %i",
                     "ExecStop=-/usr/bin/docker stop --time 20 cuenca-preparation-%i", "Restart=no", "RuntimeMaxSec="):
            self.assertIn(line, unit)
        path = (ROOT / "host" / "systemd" / "cuenca-attempts.path").read_text()
        self.assertIn("DirectoryNotEmpty=/var/lib/cuenca/host/preparations/start", path)
        self.assertIn("DirectoryNotEmpty=/var/lib/cuenca/host/attempts/start", path)
        # The unit's limit follows preparation.Deadline.
        go = (ROOT.parent / "go/internal/preparation/preparation.go").read_text()
        self.assertIn("\tDeadline = %d * time.Minute\n" % (preparations.DEADLINE_SECONDS // 60), go)
        self.assertEqual(preparations.UNIT_RUNTIME_SECONDS, preparations.DEADLINE_SECONDS + preparations.UNIT_MARGIN_SECONDS)


if __name__ == "__main__":
    unittest.main()
