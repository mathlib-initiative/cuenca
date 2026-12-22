"""Control services install on the static cluster's control node from operator files, without a provider."""
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "scripts"))
import cluster  # noqa: E402
import cluster_install  # noqa: E402
import services  # noqa: E402
from test_cluster import POLICY, Hosts, document, write_deployment, write_json, write_release  # noqa: E402

TOKEN = "o" * 64


def private(path, value):
    path.write_text(value)
    path.chmod(0o600)
    return path


class ServiceHosts(Hosts):
    """Also answers the service installer programs with their receipts."""

    def __init__(self, inventory):
        super().__init__(inventory)
        self.programs = {}

    def ssh(self, node, argv, **kwargs):
        program = {(ROOT / "host" / name).read_text(): name for name in
                   ("observer_install.py", "intake_tunnel_install.py")}.get(
                       argv[2] if argv[:2] == ["python3", "-c"] and len(argv) == 3 else None)
        if program is None:
            return super().ssh(node, argv, **kwargs)
        name = self.names[node["public_ipv4"]]
        if program == "intake_tunnel_install.py":
            header = kwargs["stdin"].readline()
            self.programs.setdefault(program, []).append((name, json.loads(header)))
            config = json.loads(header)["config"]
            receipt = dict(hostname=config["hostname"], tunnel_id=config["tunnel_id"], connector_ready=True,
                           binary_sha256=self.binary_sha256)
            return subprocess.CompletedProcess(argv, 0, json.dumps(receipt).encode(), b"")
        payload = json.loads(kwargs["input"])
        self.programs.setdefault(program, []).append((name, payload))
        receipt = dict(service="cuenca-observer.service", release="o", machines=[m["name"] for m in payload["config"]["machines"]])
        return subprocess.CompletedProcess(argv, 0, json.dumps(receipt).encode(), b"")


class ServiceTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        write_release(self.root / "release")
        self.deployment = write_deployment(self.root / "deployment", self.root / "release",
                                           secrets=("bucket-credentials.json", "observer-token"))
        self.path = self.deployment / "cluster.json"
        self.policy = self.deployment / "policy.json"
        self.config = self.deployment / "observer.json"
        write_json(self.config, dict(listen="127.0.0.1:8099", projects=["example"]))
        self.secrets = self.root / "secrets"
        self.secrets.mkdir(mode=0o700)
        self.token = private(self.secrets / "observer-token", TOKEN)
        private(self.secrets / "bucket-credentials.json", '{"access_key": "a", "secret_key": "s"}')
        self.cluster = cluster.StaticCluster(self.deployment, self.root / "state", secrets=self.secrets, allow_dirty=True)
        self.hosts = ServiceHosts(self.cluster.inventory())
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        self.enterContext(patch("sys.stdout", io.StringIO()))
        self.enterContext(patch("sys.stderr", io.StringIO()))

    def apply(self, **kwargs):
        return cluster.apply(self.cluster, self.root / "release", **kwargs)

    def observed(self, projects=("example",)):
        """Give the policy the controller's observer projects and apply."""
        policy = json.loads(json.dumps(POLICY))
        policy["access"]["observer"] = dict(projects=list(projects))
        write_json(self.policy, policy)
        # The observer is a changed policy: a full apply restarts the controller.
        self.apply(full=True)

    def test_observation_setup_needs_the_policy_observer(self):
        self.apply()
        with self.assertRaisesRegex(ValueError, "observer.*policy.json"):
            services.observer(self.cluster)
        # The installer never widens the observer's projects.
        self.observed(projects=["other"])
        with self.assertRaisesRegex(ValueError, "does not cover the projects example"):
            services.observer(self.cluster)
        self.assertNotIn("observer_install.py", self.hosts.programs)
        # The controller knows the observer by its certificate (role observer), not by a token.
        controller = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.assertEqual(controller["credentials"], dict(principals=dict(ci="/config/credentials/principal-ci")))
        self.assertFalse((self.cluster.state / "credentials/principal-observer").exists())
        certificates = cluster_install.load_certificates(self.cluster.state)
        trust = json.loads(self.hosts.payloads["control"]["controller/trust.json"])
        self.assertIn(dict(name="control/observer", role="observer", certificate=certificates["control"]["observer"]), trust)

    def test_observer_gets_only_observation_credentials_and_refreshes_after_membership_changes(self):
        self.observed()
        receipt = services.observer(self.cluster)
        self.assertEqual(receipt["machines"], ["external-c", "head", "worker-a", "worker-b"])
        [(host, payload)] = self.hosts.programs["observer_install.py"]
        self.assertEqual((host, payload["token"], payload["config"]["listen"]), ("control", TOKEN, "127.0.0.1:8099"))
        self.assertEqual(receipt["node"], "control")
        # The observer calls the controller and each machine with its own identity and trusts exactly
        # each one's recorded certificate. The payload holds no token but the dashboard's.
        state = self.cluster.state
        certificates = cluster_install.load_certificates(state)
        self.assertEqual(set(payload), {"files", "config", "token"})
        self.assertEqual(payload["config"]["controller"], dict(url="https://127.0.0.1:8095", certificate=certificates["control"]["controller"]))
        self.assertEqual(payload["config"]["identity"], dict(key="/run/credentials/cuenca-observer.service/identity-key",
                                                             certificate="/run/credentials/cuenca-observer.service/identity-certificate"))
        self.assertEqual({m["name"]: (m["url"], m["certificate"]) for m in payload["config"]["machines"]},
                         {name: ("https://" + self.cluster.inventory()[name]["overlay_ipv4"] + ":8090", certificates[name]["host"])
                          for name in receipt["machines"]})
        observer_install_check = __import__("observer_install").check_payload
        observer_install_check(payload)
        __import__("build_observer").validate(payload["config"])
        # The state keeps no copy of the observer's settings or token.
        self.assertFalse((state / "services/observer").exists())
        # A new worker joins: the normal apply installs the observer again from the cluster and secrets directories.
        value = document()
        value["nodes"]["worker-d"] = dict(value["nodes"]["worker-b"], instance_id="00000000-0000-4000-8000-000000000050",
                                          public_ipv4="198.51.100.50", overlay_ipv4="10.79.0.50", private_ipv4="10.0.0.50")
        self.path.write_text(json.dumps(value))
        self.hosts.names["198.51.100.50"] = "worker-d"
        self.apply()
        self.assertEqual(json.loads((self.cluster.state / "services/observer.json").read_text())["machines"],
                         ["external-c", "head", "worker-a", "worker-b", "worker-d"])
        for bad in (dict(projects=["example"], listen="127.0.0.1:8099", token_file="/x"),
                    dict(listen="0.0.0.0:8099", projects=["example"]), dict(projects=["example"]), {}):
            write_json(self.config, bad)
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                services.observer(self.cluster)
        write_json(self.config, dict(listen="127.0.0.1:8099", projects=["example"]))
        self.token.chmod(0o644)
        with self.assertRaisesRegex(ValueError, "observer-token must be a private"):
            services.observer(self.cluster)
        self.token.chmod(0o600)
        # Without a secrets directory the command names the secret it needs.
        with patch.dict("os.environ", {}, clear=True):
            self.cluster.secrets = cluster.Secrets(None)
        with self.assertRaisesRegex(ValueError, "needs the secret observer-token"):
            services.observer(self.cluster)
        # Changed service inputs need an apply first.
        self.cluster.secrets = cluster.Secrets(self.secrets)
        write_json(self.deployment / "controller.json", dict(json.loads((self.deployment / "controller.json").read_text()),
                                                            max_unpublished_attempts=2))
        with self.assertRaisesRegex(ValueError, "run apply first"):
            services.observer(self.cluster)

    def test_the_observer_takes_no_port_of_the_control_node(self):
        import contracts
        # One definition: the observer and the read gateway refuse the same ports.
        self.assertEqual(contracts.CONTROL_PORTS, {8095, 8097, 8098, 8101})
        for listen in ("127.0.0.1:8099", "127.0.0.1:08099", "10.79.0.10:8096", "127.0.0.1:8100"):
            with self.subTest(listen=listen):
                services.observer_settings(dict(listen=listen, projects=["example"]))
        for port in ("8095", "8097", "8098", "8101", "08098", "008101", "08095"):
            for address in ("127.0.0.1", "10.79.0.10"):
                with self.subTest(address=address, port=port), \
                        self.assertRaisesRegex(ValueError, "observer: port %d is reserved" % int(port)):
                    services.observer_settings(dict(listen=address + ":" + port, projects=["example"]))
        for listen in ("127.0.0.1:", "127.0.0.1:+8099", "127.0.0.1: 8099", "127.0.0.1:٨٠٩٩",
                       "127.0.0.1:1023", "127.0.0.1:65536", "0.0.0.0:8099", "8.8.8.8:8099", "localhost:8099",
                       "127.0.0.1", 8099):
            with self.subTest(listen=listen), self.assertRaisesRegex(ValueError, "explicit private IPv4 address and port"):
                services.observer_settings(dict(listen=listen, projects=["example"]))

    def test_cache_service_sends_the_bucket_credential_from_either_source(self):
        self.apply()
        value = b'{"access_key": "a", "secret_key": "s"}'
        with patch("publisher_fleet.reconcile_configured", return_value=dict(configured=True, node="control")) as reconcile:
            receipt = services.cache(self.cluster)
        reconcile.assert_called_once_with(self.cluster, require=True, credentials={"/config/credentials.json": value})
        self.assertEqual(services.installed(self.cluster)["cache"], receipt)
        # The same secret from the environment.
        with patch.dict("os.environ", {}, clear=True):
            self.cluster.secrets = cluster.Secrets(None)
        with patch("publisher_fleet.reconcile_configured", return_value=dict(configured=True, node="control")) as reconcile, \
                patch.dict("deployment.ENVIRONMENT", {"CUENCA_SECRET_BUCKET_CREDENTIALS_JSON": value}):
            services.cache(self.cluster)
        reconcile.assert_called_once_with(self.cluster, require=True, credentials={"/config/credentials.json": value})
        # Without the secret, the control node keeps the installed credential.
        with patch("publisher_fleet.reconcile_configured", return_value=dict(configured=True, node="control")) as reconcile:
            services.cache(self.cluster)
        reconcile.assert_called_once_with(self.cluster, require=True, credentials=None)
        # The first installation needs it.
        with self.assertRaisesRegex(ValueError, "first installation of the cache service needs the secret bucket-credentials.json"):
            services.cache(self.cluster)

    def test_intake_tunnel_reads_its_host_name_and_credentials_from_the_directories(self):
        import hashlib
        import intake_tunnel_install
        self.apply()
        binary = self.root / "cloudflared"
        binary.write_bytes(b"pinned connector")
        sha256 = hashlib.sha256(b"pinned connector").hexdigest()
        self.hosts.binary_sha256 = sha256
        self.enterContext(patch.dict(intake_tunnel_install.ASSETS, {"amd64": (binary.stat().st_size, sha256)}))
        with self.assertRaisesRegex(ValueError, "needs intake.json"):
            services.intake_tunnel(self.cluster, binary)
        write_json(self.deployment / "intake.json", dict(hostname="cuenca.example.org"))
        # intake.json is a service input: the command needs the installed one.
        with self.assertRaisesRegex(ValueError, "differ from the installed ones; run apply first"):
            services.intake_tunnel(self.cluster, binary)
        self.apply(full=True)
        with self.assertRaisesRegex(ValueError, "no tunnel-credentials.json"):
            services.intake_tunnel(self.cluster, binary)
        credentials = dict(AccountTag="a" * 32, TunnelID="00000000-0000-4000-8000-000000000001",
                           TunnelSecret="AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
        private(self.secrets / "tunnel-credentials.json", json.dumps(credentials))
        receipt = services.intake_tunnel(self.cluster, binary)
        self.assertEqual(receipt["hostname"], "cuenca.example.org")
        [(host, header)] = self.hosts.programs["intake_tunnel_install.py"]
        # The architecture is the deployed release's.
        self.assertEqual((host, header["config"]["architecture"]), ("control", "amd64"))
        self.assertEqual(header["credentials"], credentials)
        write_json(self.deployment / "intake.json", dict(hostname="Not A Host"))
        self.apply(full=True)
        with self.assertRaisesRegex(ValueError, "exact DNS name"):
            services.intake_tunnel(self.cluster, binary)

    def test_services_command_line(self):
        self.observed()
        argv = ["--deployment", str(self.deployment), "--secrets", str(self.secrets), "--state-root", str(self.root / "state"),
                "services", "observer", "--receipt", str(self.root / "observer-receipt.json")]
        with patch.object(cluster, "StaticCluster", return_value=self.cluster), patch.object(cluster.os, "umask"):
            cluster.main(argv)
            cluster.main(argv[:6] + ["services", "list"])
        self.assertEqual(json.loads((self.root / "observer-receipt.json").read_text())["service"], "cuenca-observer.service")


if __name__ == "__main__":
    unittest.main()
