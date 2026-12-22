from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import unittest.mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "tests"))


def load(name, relative):
    spec = importlib.util.spec_from_file_location(name, ROOT / relative)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


attempts = load("attempts", "host/attempts.py")
launch = load("launch_for_attempts", "host/launch.py")
native_executor = load("native_executor_for_attempts", "host/native_executor.py")
contracts = load("contracts_for_attempts", "host/contracts.py")
configure = load("configure_for_attempts", "host/configure.py")
sys.path.insert(0, str(ROOT / "scripts"))
import cluster_install


def config(**changes):
    return dict(dict(role="worker", overlay_ipv4="10.79.0.20", slots=4, max_workers=2, cpus=3, memory_mb=6144, image="sha256:" + "a" * 64,
                     toolchains=HOST_TABLE, toolchain_set=SET, source_toolchain="leanprover/lean4:v4.36.0-rc2"), **changes)


def state(tmp):
    """A state directory with an empty start directory."""
    start = Path(tmp) / "state" / "host" / "attempts" / "start"
    start.mkdir(parents=True)
    return Path(tmp) / "state", start


def dispatch(state, start, pauses=None, live=0, limit=4):
    return attempts.dispatch(state, start, (pauses if pauses is not None else []).append, lambda: live, lambda: limit)


class StartRequests(unittest.TestCase):
    def test_controller_head_slots_can_be_zero_without_changing_host_budget(self):
        for value, expected in ((None, '4'), (0, '0'), (2, '2')):
            args = launch.runtime_command(config(attempt_head_worker_slots=value), 'attempt', 'r-a1')
            self.assertEqual(args[args.index('--head-worker-slots')+1], expected)
            self.assertEqual(args[args.index('--host-slots')+1], '4')
            host = launch.runtime_command(config(attempt_head_worker_slots=value), 'host')
            self.assertEqual(host[host.index('--head-worker-slots')+1], expected)
        for invalid in (-1, 5, True, '0'):
            with self.assertRaisesRegex(ValueError, 'attempt_head_worker_slots'):
                launch.runtime_command(config(attempt_head_worker_slots=invalid), 'attempt', 'r-a1')

    def test_each_request_starts_its_unit_once_and_is_removed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            for name in ("r-a1", "q-a2"):
                (start / name).touch()
            started = []
            self.assertEqual(dispatch(root, started.append), ["q-a2", "r-a1"])
            self.assertEqual(started, ["q-a2", "r-a1"])
            self.assertEqual(list(start.iterdir()), [])
            self.assertEqual(dispatch(root, started.append), [])
            self.assertEqual(len(started), 2)

    def test_the_unit_is_the_attempts_own(self):
        with unittest.mock.patch.object(attempts.subprocess, "run") as run:
            attempts.start_unit("r-a1")
        run.assert_called_once_with(["systemctl", "start", "--no-block", "cuenca-attempt@r-a1.service"], check=True)
        listed = b"cuenca-attempt@r-a1.service loaded active running x\ncuenca-attempt@r-a2.service loaded deactivating stop x\n"
        with unittest.mock.patch.object(attempts.subprocess, "check_output", return_value=listed) as units:
            self.assertEqual(attempts.live_units(), 2)
        self.assertIn("cuenca-attempt@*.service", units.call_args.args[0])
        with unittest.mock.patch.object(attempts.subprocess, "check_output", return_value=b"\n"):
            self.assertEqual(attempts.live_units(), 0)

    def test_nothing_in_the_directory_is_trusted(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            outside = Path(tmp) / "outside"
            outside.mkdir()
            (outside / "kept").write_text("kept")
            for name in ("-x", "A", "a b", "..x", "a" * 65, "x.service"):
                (start / name).touch()
            (start / "link").symlink_to(outside)
            (start / "tree").mkdir()
            (start / "tree" / "file").touch()
            started, pauses = [], []
            self.assertEqual(dispatch(root, started.append, pauses), [])
            self.assertEqual(started, [])
            # The directory is empty again, so the path unit does not start the program in a loop.
            self.assertEqual(list(start.iterdir()), [])
            self.assertEqual(pauses, [])
            self.assertEqual((outside / "kept").read_text(), "kept")

    def test_a_start_that_fails_removes_its_request(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            (start / "r-a1").touch()
            (start / "r-a2").touch()

            def fail_first(name):
                if name == "r-a1":
                    raise subprocess.CalledProcessError(1, "systemctl")

            # The attempt does not run; the host service ends it after its time to start.
            self.assertEqual(dispatch(root, fail_first), ["r-a2"])
            self.assertEqual(list(start.iterdir()), [])

    def test_the_host_starts_no_more_units_than_it_may(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            for index in range(6):
                (start / ("r-a%d" % index)).touch()
            started = []
            # Three units live and four may: one more starts. The other requests go, and their attempts never run.
            self.assertEqual(dispatch(root, started.append, live=3, limit=4), ["r-a0"])
            self.assertEqual(list(start.iterdir()), [])
            (start / "r-a9").touch()
            self.assertEqual(dispatch(root, started.append, live=7, limit=4), [])
            self.assertEqual(list(start.iterdir()), [])
        # The limit comes from the host's configuration, which root owns.
        with tempfile.TemporaryDirectory() as tmp:
            for value, expected in ((None, 4), (3, 8), (0, 2)):
                config = Path(tmp) / "config.json"
                config.write_text(json.dumps({} if value is None else {"max_running_attempts": value}))
                self.assertEqual(attempts.unit_limit(config), expected)

    def test_no_step_of_the_way_to_the_directory_is_followed_as_a_link(self):
        for step in ("host", "attempts", "start"):
            with self.subTest(step=step), tempfile.TemporaryDirectory() as tmp:
                root, start = state(tmp)
                # The runtime's user owns every step and replaces one by a link to a directory of another owner.
                victim = Path(tmp) / "victim"
                (victim / "attempts" / "start").mkdir(parents=True)
                (victim / "start").mkdir()
                files = [victim / "attempts" / "start" / "r-a1", victim / "start" / "r-a1", victim / "r-a1"]
                for file in files:
                    file.touch()
                link = {"host": root / "host", "attempts": root / "host" / "attempts", "start": start}[step]
                target = {"host": victim, "attempts": victim, "start": victim}[step]
                moved = Path(tmp) / "moved"
                link.rename(moved)
                link.symlink_to(target)
                started, pauses = [], []
                self.assertEqual(dispatch(root, started.append, pauses), [])
                self.assertEqual(started, [])
                self.assertTrue(all(file.exists() for file in files))
                # The path unit would start the program again at once; it waits.
                self.assertEqual(pauses, [5])

    def test_a_missing_directory_starts_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "state").mkdir()
            pauses = []
            self.assertEqual(dispatch(Path(tmp) / "state", None, pauses), [])
            self.assertEqual(pauses, [])

    def test_a_unit_list_that_fails_starts_nothing_and_waits(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            (start / "r-a1").touch()
            started, pauses = [], []

            def broken():
                raise subprocess.CalledProcessError(1, "systemctl")

            self.assertEqual(attempts.dispatch(root, started.append, pauses.append, broken, lambda: 4), [])
            self.assertEqual((started, pauses), ([], [5]))

    @unittest.skipIf(os.geteuid() == 0, "root removes everything")
    def test_an_entry_that_stays_slows_the_loop_down(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, start = state(tmp)
            (start / "tree").mkdir()
            (start / "tree" / "file").touch()
            (start / "tree").chmod(0o500)
            pauses = []
            try:
                dispatch(root, lambda name: None, pauses)
            finally:
                (start / "tree").chmod(0o700)
            self.assertEqual(pauses, [5])


class AttemptCommand(unittest.TestCase):
    def test_the_machine_gives_the_build_what_the_attempt_does_not_say(self):
        # The native supervisor unit runs the build itself; no container wraps it.
        inner = launch.command(config(), "attempt", "r-a1")
        # The build of the runtime in use, by its path below the runtime; it finds the worker and the stub beside it.
        self.assertEqual(inner[0], os.path.realpath("/opt/cuenca/software/current/runtime") + "/opt/cuenca/cuenca-build")
        self.assertEqual(inner[1:7], ["--attempt", "r-a1", "--host-state", "/state/host", "--peers", "/config/peers.json"])
        # The build calls the host services of its workers with the machine's identity, as the unit sees /etc/cuenca.
        self.assertEqual(inner[inner.index("--identity-key") + 1], "/config/identity/key.pem")
        self.assertEqual(inner[inner.index("--identity-certificate") + 1], "/config/identity/cert.pem")
        for flag, value in (("--toolchains", os.path.realpath("/opt/cuenca/software/current") + "/toolchains.json"), ("--head-worker-slots", "4"), ("--host-slots", "4"), ("--slots", "4"), ("--workers", "0"),
                            ("--coordinator-host", "10.79.0.20"), ("--coordinator-listen", "10.79.0.20:0"),
                            ("--executor-mode", "offline")):
            self.assertEqual(inner[inner.index(flag) + 1], value, flag)
        # What the attempt's record decides is not on the command line.
        for flag in ("--attempt-id", "--bundle", "--digest", "--output", "--deadline", "--cancel-file", "--hosts", "--state", "--result", "--schema"):
            self.assertNotIn(flag, inner)
        for bad in ("../x", "A", "", "a" * 65):
            with self.assertRaises(ValueError):
                launch.command(config(), "attempt", bad)
        # An attempt can have a memory limit below the machine's budget; its unit carries it.
        small = native_executor.unit(config(attempt_memory_mb=2048), "attempt")
        self.assertIn("MemoryMax=2048M\n", small)
        self.assertIn("MemorySwapMax=0\n", small)
        self.assertIn("MemoryMax=6144M\n", native_executor.unit(config(attempt_memory_mb=2048), "host"))
        # The inventory names the setting with no value when the operator gave none.
        self.assertIn("MemoryMax=6144M\n", native_executor.unit(config(attempt_memory_mb=None), "attempt"))
        for bad in (0, 6145, "1g"):
            with self.assertRaises(ValueError):
                native_executor.unit(config(attempt_memory_mb=bad), "attempt")

    def test_the_host_service_takes_attempts_up_to_the_units_deadline(self):
        host = launch.runtime_command(config(max_running_attempts=2), "host")
        self.assertEqual(host[host.index("--max-running-attempts") + 1], "2")
        # The host takes attempts up to attempt.MaxDeadline; the unit's limit follows it.
        self.assertNotIn("--max-attempt-deadline", host)
        go = (ROOT.parent / "go/internal/attempt/attempt.go").read_text()
        self.assertIn("const MaxDeadline = %d * time.Hour\n" % (contracts.ATTEMPT_MAX_DEADLINE_SECONDS // 3600), go)
        # The process of an attempt ends itself at its deadline plus the unit's margin.
        run = (ROOT.parent / "go/internal/attemptrun/attemptrun.go").read_text()
        self.assertIn("const ExitMargin = %d * time.Minute\n" % (configure.ATTEMPT_MARGIN_SECONDS // 60), run)
        self.assertIn("build.Deadline+attemptrun.ExitMargin", (ROOT.parent / "go/cmd/cuenca-build/main.go").read_text())
        self.assertEqual(host[host.index("--peers") + 1], "/config/peers.json")
        default = launch.runtime_command(config(), "host")
        # The host service has the machine's identity and its trust file, and takes no token.
        for flag, value in (("--identity-key", "/config/identity/key.pem"), ("--identity-certificate", "/config/identity/cert.pem"),
                            ("--trust", "/config/trust.json"), ("--invitation", "/config/invitation.json")):
            self.assertEqual(default[default.index(flag) + 1], value, flag)
        self.assertFalse([arg for arg in default if "token" in arg])
        # The host service gets the machine's free-space reserve: it takes no attempt below it.
        self.assertEqual(default[default.index("--min-free-bytes") + 1], str(10 * 1024**3))
        self.assertEqual(host[host.index("--min-free-bytes") + 1], str(10 * 1024**3))
        reserve = launch.runtime_command(config(min_free_bytes=5), "host")
        self.assertEqual(reserve[reserve.index("--min-free-bytes") + 1], "5")
        self.assertEqual(default[default.index("--max-running-attempts") + 1], "1")
        none = launch.runtime_command(config(max_running_attempts=0), "host")
        self.assertNotIn("--max-running-attempts", none)
        self.assertNotIn("--peers", none)
        for bad in (-1, 65, "2", True):
            with self.assertRaises(ValueError):
                launch.runtime_command(config(max_running_attempts=bad), "host")

    def test_every_machine_knows_the_others_by_name(self):
        import identity_fixture
        inventory = {name: dict(role=role, overlay_ipv4="10.79.0." + str(number)) for name, role, number in
                     (("control", "control", 9), ("head", "head", 10), ("worker-01", "worker", 20), ("worker-02", "worker", 30))}
        certificates = identity_fixture.machines(["head", "worker-01", "worker-02"])
        # The control node runs no host service.
        self.assertEqual(cluster_install.peers("worker-01", inventory, certificates), {
            "head": {"url": "https://10.79.0.10:8090", "certificate": certificates["head"]["host"]},
            "worker-02": {"url": "https://10.79.0.30:8090", "certificate": certificates["worker-02"]["host"]}})
        with self.assertRaisesRegex(ValueError, "no recorded certificate of the service host on worker-02"):
            cluster_install.peers("head", inventory, {"worker-01": certificates["worker-01"]})

    def test_the_identity_stays_out_of_the_sandboxes_and_the_environment(self):
        attempt = launch.command(config(), "attempt", "r-a1")
        # The sandboxes of the compilers and of the head's Lake have the runtime as their root, not /etc/cuenca.
        rootfs = attempt[attempt.index("--executor-rootfs") + 1]
        self.assertFalse(Path("/etc/cuenca/identity").is_relative_to(rootfs))
        for mode in ("host", "attempt"):
            unit = native_executor.unit(config(), mode).splitlines()
            # The units have /etc/cuenca, with the identity, at /config, read-only.
            self.assertIn("/etc/cuenca:/config", [line for line in unit if line.startswith("BindReadOnlyPaths=")][0].split("=", 1)[1].split())
            # No environment variable names the identity or /config.
            self.assertFalse([line for line in unit if line.startswith("Environment=") and ("/config" in line or "identity" in line)])


if __name__ == "__main__":
    unittest.main()
