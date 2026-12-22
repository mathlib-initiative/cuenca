from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import importlib.util
import json
import subprocess
import tempfile
import unittest
import sys
from pathlib import Path
from unittest.mock import patch, Mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "tests"))


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, ROOT / path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


sys.path.insert(0, str(ROOT / "scripts"))
import cluster_install
import deployment
launch = load("launch", "host/launch.py")
maintenance = load("maintenance", "host/maintenance.py")


def identity(number):
    """A fixed installation identity for test node `number`."""
    return "00000000-0000-4000-8000-%012d" % number


def inventory():
    """A control node, a build head and a worker."""
    def node(role, number, **fields):
        return dict(role=role, instance_id=identity(number), public_ipv4="192.0.2." + str(number),
                    private_ipv4="10.78.0." + str(number), private_network="lan", overlay_ipv4="10.79.0." + str(number),
                    operator_cidrs=["203.0.113.10/32"], **fields)
    return {"control": node("control", 11),
            "head": node("worker", 10, cpus=3, memory_mb=6144, slots=2, max_workers=2, max_running_attempts=1, attempt_head_worker_slots=2,
                         preparation=dict(max_preparations=1)),
            "worker-01": node("worker", 20, cpus=3, memory_mb=6144, slots=2, max_workers=2, max_running_attempts=0, attempt_head_worker_slots=0)}


class DeploymentTests(unittest.TestCase):
    def test_observer_refresh_is_optional_and_follows_the_receipt(self):
        import services
        with tempfile.TemporaryDirectory() as tmp:
            state=Path(tmp);f=Mock(state=state)
            with patch.object(services,'observer') as install:
                self.assertFalse(cluster_install.Operations.refresh_observer(f))
                install.assert_not_called()
            (state/'services').mkdir(parents=True, exist_ok=True)
            (state/'services/observer.json').write_text(json.dumps({'service':'cuenca-observer.service'}))
            with patch.object(services,'observer') as install:
                self.assertTrue(cluster_install.Operations.refresh_observer(f))
                # The settings and the token come from the cluster and secrets directories.
                install.assert_called_once_with(f)

    def test_observer_refresh_failure_warns_without_revoking_membership(self):
        import io, services
        with tempfile.TemporaryDirectory() as tmp:
            state=Path(tmp);(state/'services').mkdir(parents=True)
            (state/'services/observer.json').write_text('{}')
            f=Mock(state=state)
            # The warning gives the message; a failed command shows its status, not its command line.
            for failure, message in ((subprocess.CalledProcessError(1,['ssh','root@203.0.113.1','program-source']),
                                      'the command on 203.0.113.1 exited with status 1'),
                                     (subprocess.TimeoutExpired(['ssh','program-source'],180),'did not end in 180 seconds'),
                                     (OSError('no route'),'OSError: no route'),
                                     (ValueError('this command needs the secret observer-token'),'needs the secret observer-token')):
                stream=io.StringIO()
                with patch.object(services,'observer',side_effect=failure),patch.object(services.sys,'stderr',stream):
                    self.assertFalse(cluster_install.Operations.refresh_observer(f))
                self.assertIn('the cluster is configured',stream.getvalue())
                self.assertIn(message,stream.getvalue())
                self.assertNotIn('program-source',stream.getvalue())
                self.assertTrue((state/'services/observer.json').exists())

    def test_dynamic_ports_only_reachable_over_overlay(self):
        nodes = cluster_install.validate_inventory(inventory())
        rules = cluster_install.firewall(nodes["head"], nodes)
        self.assertIn('iifname "cuenca" ip saddr { 10.79.0.11, 10.79.0.10, 10.79.0.20 } tcp dport { 8090, 32768-60999 } accept', rules)
        self.assertIn('policy drop', rules)
        self.assertNotIn('tcp dport 8090 accept', rules)
        self.assertIn('203.0.113.10/32', rules)
        self.assertIn('udp sport 67 udp dport 68 accept', rules)

    def test_mesh_uses_private_transport_and_per_peer_routes(self):
        nodes = inventory()
        wg = cluster_install.wireguard("head", nodes, {"control": "C" * 43 + "=", "worker-01": "A" * 43 + "="})
        self.assertIn("AllowedIPs = 10.79.0.20/32", wg)
        self.assertIn("Endpoint = 10.78.0.20:51820", wg)
        self.assertIn("@PRIVATE_KEY@", wg)
        self.assertNotIn("192.0.2.", wg)

    def test_invalid_topology_fails(self):
        for field, value in (("role", "head"), ("public_ipv4", "example.com; sh"), ("operator_cidrs", ["0.0.0.0/0"])):
            with self.subTest(field=field):
                nodes = inventory(); nodes["head"][field] = value
                with self.assertRaises(ValueError): cluster_install.validate_inventory(nodes)
        nodes = inventory(); nodes["head"]["overlay_ipv4"] = nodes["worker-01"]["overlay_ipv4"]
        with self.assertRaises(ValueError): cluster_install.validate_inventory(nodes)

    def test_parked_fleet_keeps_only_the_control_node_as_a_peer(self):
        head = dict(inventory()["head"], attempt_head_worker_slots=0)
        nodes = {"control": inventory()["control"], "head": head}
        self.assertEqual(cluster_install.validate_inventory(nodes), nodes)
        # The control node is the one WireGuard peer; it runs no host service, so the head has no host peer.
        self.assertEqual(cluster_install.peers("head", nodes, {}), {})
        self.assertEqual(cluster_install.wireguard("head", nodes, {"control": "C" * 43 + "="}).count("[Peer]"), 1)
        self.assertIn("10.79.0.10", cluster_install.firewall(head, nodes))
        self.assertEqual(head["attempt_head_worker_slots"], 0)

    def test_inventory_requires_exactly_one_control_node(self):
        nodes = inventory()
        for invalid in ({}, {"worker-01": nodes["worker-01"]},
                        dict(nodes, **{"control-2": dict(nodes["control"], instance_id=identity(12), public_ipv4="192.0.2.12",
                                                         private_ipv4="10.78.0.12", overlay_ipv4="10.79.0.12")})):
            with self.subTest(inventory=invalid), self.assertRaisesRegex(ValueError, "one control node"):
                cluster_install.validate_inventory(invalid)

    def test_no_node_name_injection(self):
        for bad in ("../secret", "a/b", "a;false", "-x", "A", "a" * 65):
            with self.assertRaises(ValueError): cluster_install.node_name(bad)
        self.assertEqual(cluster_install.node_name("edit-1"), "edit-1")

    def test_supervisor_runtime_identity(self):
        config = dict(inventory()["worker-01"])
        with tempfile.TemporaryDirectory() as tmp:
            # The host service reports the installed software and writes a new pin; without software it has neither.
            root = Path(tmp).resolve()
            (root / "runtimes/r").mkdir(parents=True)
            (root / "selections/s").mkdir(parents=True)
            (root / "selections/s/runtime").symlink_to("../../runtimes/r")
            (root / "current").symlink_to("selections/s")
            cmd = launch.command(config, "host", root=root)
            self.assertNotIn("--update-pin", cmd)
            import software
            pin = software.make_pin(dict(url="https://cache.example.org/runtimes/r.tar.zst", sha256="e" * 64, bytes=1), SET)
            (root / "selections/s/installed.json").write_bytes(software.canonical(pin))
            cmd = launch.command(config, "host", root=root)
            self.assertEqual((cmd[cmd.index("--update-pin") + 1], cmd[cmd.index("--update-pin-id") + 1]),
                             (str(root / "pin.json"), pin["id"]))
            # The executors run by their paths below the runtime in use, which the build user resolves.
            runtime = root / "runtimes/r"
            self.assertEqual((cmd[0], cmd[cmd.index("--worker") + 1], cmd[cmd.index("--executor-rootfs") + 1]),
                             (str(runtime / "opt/cuenca/cuenca-host"), str(runtime / "opt/cuenca/worker"), str(runtime)))
        # The toolchain table of the installed selection.
        self.assertEqual(cmd[cmd.index("--toolchains") + 1], str(root / "selections/s/toolchains.json"))
        self.assertEqual(cmd[cmd.index("--listen") + 1], "10.79.0.20:8090")

    def test_configure_checks_the_identity_and_keeps_it(self):
        import configure
        import identity_fixture
        own, other = identity_fixture.certificate("host", "worker-01"), identity_fixture.certificate("host", "head")
        trust = [dict(name="worker-01/host", role="admin", certificate=own), dict(name="head/host", role="head", certificate=other)]
        with tempfile.TemporaryDirectory() as tmp:
            etc = Path(tmp) / "etc"
            identity = etc / "identity"
            with patch.object(configure, "IDENTITY", identity), patch.object(configure.os, "chown") as chown:
                # The inspection makes the identity; an installation without one is refused.
                with self.assertRaisesRegex(ValueError, "no identity"):
                    configure.machine_identity(trust)
                identity.mkdir(parents=True)
                (identity / "key.pem").write_text("key")
                (identity / "cert.pem").write_text(own)
                # The payload must give the role admin to this machine's certificate, and to no other.
                for bad in ([trust[1]], [dict(trust[0], certificate=other), dict(trust[1], certificate=own)]):
                    with self.subTest(trust=bad), self.assertRaisesRegex(ValueError, "admin"):
                        configure.machine_identity(bad)
                configure.machine_identity(trust)
                # The check changes no owner: the build user's account is not checked yet.
                chown.assert_not_called()
                configure.own_identity()
            # After the account check, the build user (group 10001) reads the key; others do not.
            self.assertEqual({call.args[1:] for call in chown.call_args_list}, {(0, 10001)})
            self.assertEqual([oct(path.stat().st_mode & 0o777) for path in (identity, identity / "key.pem", identity / "cert.pem")],
                             ["0o750", "0o640", "0o644"])
            # An installation replaces the configuration; the identity stays as it is.
            payload = Path(tmp) / "payload"
            payload.mkdir()
            (payload / "config.json").write_text("{}")
            (payload / "peers.json").write_text("{}")
            before = {path.name: (path.read_bytes(), path.stat().st_ino) for path in identity.iterdir()}
            with patch.object(configure, "write", side_effect=lambda path, data, mode: Path(path).write_text(data)):
                configure.install_configuration(payload, trust, etc)
            self.assertEqual({path.name: (path.read_bytes(), path.stat().st_ino) for path in identity.iterdir()}, before)
            self.assertEqual(json.loads((etc / "trust.json").read_text()), trust)
            self.assertEqual(sorted(path.name for path in etc.iterdir()), ["config.json", "identity", "peers.json", "trust.json"])
            # A repeated installation gives the same files.
            with patch.object(configure, "write", side_effect=lambda path, data, mode: Path(path).write_text(data)):
                configure.install_configuration(payload, trust, etc)
            self.assertEqual(sorted(path.name for path in etc.iterdir()), ["config.json", "identity", "peers.json", "trust.json"])

    def test_build_containers_have_limits_for_the_jobs_in_flight_of_a_fleet(self):
        image = "sha256:" + "a" * 64
        config = dict(inventory()["head"], image=image, toolchains=HOST_TABLE, toolchain_set=SET, source_toolchain="pin")
        # Sixteen machines of 48 compiler slots: for each job in flight a build holds about 24 tasks and three pipes.
        jobs = 16 * 48
        # The slice of all build units allows the tasks of one build unit.
        configure = load("configure_for_limits", "host/configure.py")
        native_executor = load("native_executor_for_limits", "host/native_executor.py")
        unit = configure.slice_unit(config)
        self.assertIn("TasksMax=%d\n" % native_executor.BUILD_TASK_LIMIT, unit)
        self.assertIn("CPUQuota=%d%%\nMemoryMax=%dM\nMemorySwapMax=0\n" % (config["cpus"] * 100, config["memory_mb"]), unit)
        self.assertGreaterEqual(native_executor.BUILD_TASK_LIMIT, 24 * jobs)
        self.assertGreaterEqual(native_executor.BUILD_FILE_LIMIT, 3 * jobs + 1024)
        for mode in ("host", "attempt"):
            supervisor = native_executor.unit(config, mode)
            self.assertIn("TasksMax=%d\n" % native_executor.BUILD_TASK_LIMIT, supervisor)
            self.assertIn("LimitNOFILE=%d\n" % native_executor.BUILD_FILE_LIMIT, supervisor)
        # Builds start only as attempts of the request controller.
        with self.assertRaisesRegex(ValueError, "unknown mode"):
            launch.command(config, "session", "cold-1")

    def test_request_controller_has_generated_machines_and_certificates(self):
        import identity_fixture
        nodes = cluster_install.validate_inventory(inventory())
        certificates = identity_fixture.machines(["head", "worker-01"])
        # The controller consumes the combined installation record, not release.json.
        release = dict(image="sha256:" + "a" * 64, toolchains=TABLE, toolchain_set=SET,
                       rootfs_url="https://cache.example.org/runtimes/r.tar.zst", rootfs_sha256="e" * 64, rootfs_bytes=1)
        project = dict(repository="https://github.com/TauCetiProject/TauCeti", package_dir=".", prepare="locked")
        policy = dict(version=1, projects={"tauceti": project}, access=dict(principals={"ci": dict(projects=["tauceti"], priority=5)}))
        made = cluster_install.controller_config(policy, {}, nodes, release, certificates)
        self.assertEqual(made["machines"], [
            dict(name="head", url="https://10.79.0.10:8090", certificate=certificates["head"]["host"],
                 instance_id=nodes["head"]["instance_id"], head=True),
            dict(name="worker-01", url="https://10.79.0.20:8090", certificate=certificates["worker-01"]["host"],
                 instance_id=nodes["worker-01"]["instance_id"], head=False)])
        self.assertEqual(made["credentials"], dict(principals={"ci": "/config/credentials/principal-ci"}))
        self.assertEqual((made["policy_file"], made["toolchains"]), ("/config/policy.json", TABLE))
        self.assertNotIn("projects", made)
        # The operator sets how long the controller keeps ended requests and the free space of its store.
        kept = cluster_install.controller_config(policy, dict(request_retention_seconds=259200, cache_publication_wait_seconds=300,
                                                    reserve_bytes=5368709120), nodes, release, certificates)
        self.assertEqual((kept["request_retention_seconds"], kept["cache_publication_wait_seconds"], kept["reserve_bytes"]),
                         (259200, 300, 5368709120))
        self.assertNotIn("cache_publication_wait_seconds", made)
        limited = cluster_install.controller_config(policy, dict(max_unpublished_attempts=1), nodes, release, certificates)
        self.assertEqual(limited, dict(made, max_unpublished_attempts=1))
        # Every host runs the offline executor, so one head serves several native projects.
        two = dict(policy, projects={"rh": dict(project, repository="https://github.com/example/rh"), "tauceti": project})
        cluster_install.controller_config(two, {}, nodes, release, certificates)
        for bad_policy, bad_limits in ((policy, dict(machines=[])), (policy, dict(principals=[])), (policy, dict(token="secret")),
                                       (policy, dict(max_source_bytes=1)), (policy, dict(max_attempts=2)),
                                       (policy, dict(preparation_seconds=900)), (dict(policy, version=2), {}),
                                       (dict(policy, access=dict(principals={"observer": dict(projects=["tauceti"])})), {}),
                                       (dict(policy, access=dict(principals={"../x": dict(projects=["tauceti"])})), {}),
                                       (dict(policy, projects={"tauceti": dict(project, toolchain="leanprover/lean4:v4.0.0")}), {})):
            with self.assertRaises(ValueError, msg=(bad_policy, bad_limits)):
                cluster_install.controller_config(bad_policy, bad_limits, nodes, release, certificates)
        # A build runs as the runtime's user and sees /etc/cuenca and the build state, never the controller's files.
        config = dict(inventory()["head"], image="sha256:" + "a" * 64, toolchains=HOST_TABLE)
        attempt = load("native_executor_for_controller", "host/native_executor.py").unit(config, "attempt")
        self.assertIn("BindPaths=/var/lib/cuenca:/state\n", attempt)
        self.assertIn("BindReadOnlyPaths=/etc/cuenca:/config ", attempt)
        self.assertNotIn("cuenca-controller", attempt)
        with self.assertRaisesRegex(ValueError, "unknown mode"): launch.command(config, "controller")

    def test_control_node_installs_the_controller_files_for_the_controller_user_only(self):
        control_install = load("control_install_for_controller", "host/control_install.py")
        with tempfile.TemporaryDirectory() as tmp:
            payload = Path(tmp) / "payload"
            (payload / "controller" / "credentials").mkdir(parents=True)
            (payload / "controller" / "controller.json").write_text('{"projects": {}}')
            (payload / "controller" / "policy.json").write_text('{"version": 1}')
            (payload / "controller" / "credentials" / "principal-ci").write_text("t" * 64)
            import identity_fixture
            (payload / "controller" / "trust.json").write_text(json.dumps(
                [dict(name="control/controller", role="admin", certificate=identity_fixture.certificate("controller"))]))
            # Nothing of an earlier configuration stays.
            config, state = Path(tmp) / "etc-controller", Path(tmp) / "state-controller"
            (config / "credentials").mkdir(parents=True)
            (config / "credentials" / "principal-gone").write_text("old")
            owners = {}
            with patch.object(control_install.os, "chown", side_effect=lambda path, user, group: owners.__setitem__(str(path), (user, group))):
                self.assertTrue(control_install.install_controller(payload, config, state))
                self.assertEqual(sorted(p.name for p in (config / "credentials").iterdir()), ["principal-ci"])
                self.assertEqual((config / "controller.json").read_text(), '{"projects": {}}')
                self.assertEqual(owners[str(config / "credentials" / "principal-ci")], (0, 10002))
                self.assertEqual(owners[str(state)], (10002, 10002))
                self.assertEqual(oct((config / "credentials" / "principal-ci").stat().st_mode & 0o777), "0o640")
                self.assertEqual(json.loads((config / "trust.json").read_text())[0]["role"], "admin")
                self.assertEqual(owners[str(config / "trust.json")], (0, 10002))
                # Without the files nothing is installed; the store stays.
                (payload / "controller" / "controller.json").unlink()
                self.assertFalse(control_install.install_controller(payload, config, state))
                self.assertFalse(config.exists())
                self.assertTrue(state.is_dir())

    def test_a_secret_variable_must_name_a_secret_of_the_deployment(self):
        with tempfile.TemporaryDirectory() as temp:
            with patch.dict(deployment.ENVIRONMENT, {"CUENCA_SECRET_OBSERVER_TOKEN": b"value"}):
                target = Path(temp) / "deployment"
                target.mkdir(parents=True)
                (target / "secrets.json").write_text(json.dumps(dict(version=1, secrets=["observer.json"])))
                with self.assertRaisesRegex(ValueError, "CUENCA_SECRET_OBSERVER_TOKEN names no secret of secrets.json"):
                    deployment.Deployment(target, allow_dirty=True)
                (target / "secrets.json").write_text(json.dumps(dict(version=1, secrets=["observer-token"])))
                deployment.Deployment(target, allow_dirty=True)
                self.assertEqual(deployment.Secrets().read("observer-token"), b"value")

    def test_two_secret_names_with_one_variable_are_refused(self):
        with tempfile.TemporaryDirectory() as temp:
            target = Path(temp) / "deployment"
            target.mkdir(parents=True)
            (target / "secrets.json").write_text(json.dumps(dict(version=1, secrets=["a.key", "a-key"])))
            with self.assertRaisesRegex(ValueError, "the same variable CUENCA_SECRET_A_KEY"):
                deployment.Deployment(target, allow_dirty=True).secret_names()

    def test_idle_check_is_one_program_for_a_node_without_a_deployment(self):
        program = cluster_install.idle_check()
        with tempfile.TemporaryDirectory() as tmp:
            # No module of the deployment is on the path of the node's interpreter.
            # systemd knows no host service on such a node (is-active answers 4). A stopped host
            # service (3) passes too: the check calls no host service, so the machine needs no identity.
            for code in (4, 3):
                stubs = "import subprocess\nsubprocess.run = lambda *a, **k: subprocess.CompletedProcess(a, %d)\n" % code
                idle = stubs + "subprocess.check_output = lambda *a, **k: b''\n" + program
                result = subprocess.run([sys.executable, "-I", "-c", idle], cwd=tmp, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
            busy = stubs + "subprocess.check_output = lambda *a, **k: b'cuenca-attempt@x.service active'\n" + program
            result = subprocess.run([sys.executable, "-I", "-c", busy], cwd=tmp, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("an attempt unit is active", result.stderr)

    def test_maintenance_refuses_active_workers_of_the_host_service(self):
        hostapi = maintenance.hostapi
        with patch.object(maintenance.subprocess, "check_output", return_value=b""):
            # No attempt and no host service: a worker cannot outlive its service.
            with patch.object(hostapi, "running", return_value=False):
                maintenance.ensure_idle()
            for phase in ("starting", "running", "stopping"):
                with self.assertRaisesRegex(RuntimeError, "worker is active"):
                    maintenance.ensure_idle(work=lambda: ([{"state": phase}], []))
            # An attempt that the service accepted has no unit yet; the service names it.
            for phase in ("starting", "running"):
                with self.assertRaisesRegex(RuntimeError, "attempt is accepted or runs"):
                    maintenance.ensure_idle(work=lambda: ([], [{"name": "r-a1", "state": phase}]))
            maintenance.ensure_idle(work=lambda: ([], []))
            # A source preparation that the service reports counts; no record is read.
            with self.assertRaisesRegex(RuntimeError, "source preparation is accepted or runs"):
                maintenance.ensure_idle(work=lambda: ([], [], [{"name": "r-p1", "state": "running"}]))
            maintenance.ensure_idle(work=lambda: ([], [], []))
        # A preparation unit, container or start file counts like an attempt's.
        with patch.object(maintenance.subprocess, "check_output", side_effect=[b"", b"cuenca-preparation@r-p1.service loaded active running\n"]) as listed:
            with self.assertRaisesRegex(RuntimeError, "source preparation unit is active"):
                maintenance.ensure_idle(work=lambda: ([], [], []))
            self.assertIn("cuenca-preparation@*.service", listed.call_args.args[0])
        with patch.object(maintenance.subprocess, "check_output", side_effect=[b"", b"", b"0123456789ab\n"]):
            with self.assertRaisesRegex(RuntimeError, "source preparation container is active"):
                maintenance.ensure_idle(work=lambda: ([], [], []))
        with patch.object(maintenance.subprocess, "check_output", return_value=b""), \
             patch.object(maintenance, "pending_starts", side_effect=lambda directory=None: ["r-p1"] if directory and "preparations" in str(directory) else []):
            with self.assertRaisesRegex(RuntimeError, "source preparation waits for its start"):
                maintenance.ensure_idle(work=lambda: ([], [], []))
        # The unit of an attempt counts.
        with patch.object(maintenance.subprocess, "check_output", return_value=b"cuenca-attempt@r-a1.service loaded active running\n") as listed:
            with self.assertRaisesRegex(RuntimeError, "attempt unit is active"):
                maintenance.ensure_idle(work=lambda: ([], []))
            self.assertIn("cuenca-attempt@*.service", listed.call_args.args[0])
        # A start file that the host has not handled counts, also when the host service is down.
        with tempfile.TemporaryDirectory() as tmp, patch.object(maintenance.subprocess, "check_output", return_value=b""):
            self.assertEqual(maintenance.pending_starts(Path(tmp) / "missing"), [])
            (Path(tmp) / "r-a1").touch()
            self.assertEqual(maintenance.pending_starts(Path(tmp)), ["r-a1"])
            with patch.object(maintenance, "pending_starts", return_value=["r-a1"]):
                with self.assertRaisesRegex(RuntimeError, "waits for its start"):
                    maintenance.ensure_idle(work=lambda: ([], []))
        # A host service that runs is asked through its API, not through its files.
        with patch.object(hostapi, "running", return_value=True), patch.object(hostapi.CONFIG.__class__, "read_text", return_value='{"overlay_ipv4": "10.79.0.20"}'):
            with patch.object(hostapi, "call", return_value={"workers": [{"state": "running"}], "attempts": [{"name": "r-a1"}],
                                                              "preparations": [{"name": "r-p1"}]}) as call:
                self.assertEqual(hostapi.active_work(), ([{"state": "running"}], [{"name": "r-a1"}], [{"name": "r-p1"}]))
                self.assertEqual(hostapi.active_workers(), [{"state": "running"}])
                call.assert_called_with({"overlay_ipv4": "10.79.0.20"}, "GET", "status")
            # A host service without attempt support has no `attempts` field and holds none.
            with patch.object(hostapi, "call", return_value={"workers": []}):
                self.assertEqual(hostapi.active_work(), ([], [], []))
            # A service that does not answer is not known to be idle.
            with patch.object(hostapi, "call", side_effect=OSError("refused")):
                with self.assertRaisesRegex(RuntimeError, "does not report its work"):
                    hostapi.active_work()


if __name__ == '__main__':
    unittest.main()
