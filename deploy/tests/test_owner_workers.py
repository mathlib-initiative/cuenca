from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
"""Owner-managed workers: no operator SSH, derived service views, invitations and activations."""
import copy
import base64
import hashlib
import io
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
for _path in (ROOT / "host", ROOT / "scripts", ROOT / "tests"):
    if str(_path) not in sys.path:
        sys.path.insert(0, str(_path))
import cluster  # noqa: E402
import cluster_install  # noqa: E402
import identity_fixture  # noqa: E402
import worker  # noqa: E402
import owner_workers  # noqa: E402
from test_cluster import (CACHE_SERVICE, Hosts, RELEASE as BASE_RELEASE, document, pin, uuid, write_deployment,  # noqa: E402
                          write_json, write_release, write_profile)

# A published release: hosts download the runtime. The operator transfer fields must never reach an owner.
RELEASE = dict(BASE_RELEASE, archive_url="https://releases.example.org/cuenca/runtime.tar.gz", archive_bytes=123456789,
               archive_remote_host="root@198.51.100.10", archive_remote_path="/var/tmp/cuenca-runtime-x.tar.gz",
               cuenca_revision="r1")
GIB = 1024**3
# The certificate of each owner's machine, by name and number: a repeated request gives the same one.
CERTIFICATES = {}


def own_certificate(name="owner-x", number=60):
    return CERTIFICATES.setdefault((name, number), identity_fixture.certificate("host", name))


def request(name="owner-x", number=60, key="O", **changes):
    value = dict(version=1, kind=owner_workers.REQUEST_KIND, name=name, instance_id=uuid(number),
                 wireguard_public_key=key * 43 + "=", certificate=own_certificate(name, number),
                 public_ipv4="203.0.113.%d" % number, architecture="amd64",
                 cpus=8, memory_mb=16384, slots=6, data_gib=200, dedicated_host=True)
    value.update(changes)
    return value


class ManagedHosts(Hosts):
    """The fake hosts of test_cluster. Any SSH to an owner-managed machine fails the test."""

    def __init__(self, inventory):
        super().__init__(inventory)
        self.violations, self.probes, self.events = [], [], []
        self.image = RELEASE["image"]
        self.probe = None
        # The installed invitation that each owner's machine reports, by overlay address.
        self.reports = {}

    def ssh(self, node, argv, **kwargs):
        if owner_workers.owner_managed(node) or node["public_ipv4"].startswith("203.0.113."):
            self.violations.append(node["public_ipv4"])
            raise AssertionError("operator SSH reached an owner-managed worker")
        if argv[0] == "python3" and str(argv[1]).endswith("/host/control_install.py"):
            # The order of controller changes against publisher enrollment.
            controller = json.loads(self.payloads["control"].get("controller/controller.json", b'{"machines": []}'))
            self.events.append(("controller", sorted(m["name"] for m in controller["machines"])))
        if argv[:3] == ["python3", "-c", owner_workers.ACTIVATION_PROBE]:
            self.calls.append((self.names[node["public_ipv4"]], argv))
            request = json.loads(kwargs["input"])
            self.probes.append(request)
            return subprocess.CompletedProcess(argv, 0, json.dumps(self.probe(request, self.reports.get(request["overlay_ipv4"]))))
        if argv[:3] == ["docker", "image", "inspect"]:
            return subprocess.CompletedProcess(argv, 0, json.dumps([dict(Id=self.image, Architecture="amd64")]))
        return super().ssh(node, argv, **kwargs)


def good_probe(request, report):
    """The head's receipt: the worker's host service reports `report`, its installed invitation."""
    info = dict(version=1) if report is None else dict(version=1, invitation=dict(report))
    return dict(wireguard=dict(allowed_ips=request["overlay_ipv4"] + "/32", handshake_age=12),
                status=dict(info=info, max_running_attempts=0, head_worker_slots=0, max_slots=6, max_workers=1,
                            min_free_bytes=10 * GIB))


class OwnerWorkerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        # The operator's release directory also names the control artifact of the control node.
        self.release_file = dict(RELEASE, control=write_release(self.root / "release")["control"])
        (self.root / "release/release.json").write_text(json.dumps(self.release_file))
        self.deployment = write_deployment(self.root / "deployment", self.root / "release")
        self.path = self.deployment / "cluster.json"
        self.manifest = self.root / "tools-release.json"
        self.manifest.write_text(json.dumps(dict(schema=1, version="2026.11.1", runtime=RELEASE, artifacts={})))
        self.cluster = cluster.StaticCluster(self.deployment, self.root / "state", allow_dirty=True)
        self.runtime = cluster_install.runtime_record(cluster_install.load_release(self.root / "release", self.cluster.deployment)[0])
        self.state = self.cluster.state
        self.hosts = ManagedHosts(self.cluster.inventory())
        self.hosts.probe = good_probe
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        self.enterContext(patch("sys.stdout", io.StringIO()))
        self.enterContext(patch("sys.stderr", io.StringIO()))
        self.addCleanup(lambda: self.assertEqual(self.hosts.violations, []))
        # The cache service answers as installed; the tests record what it receives.
        self.rosters = []
        self.publisher_unavailable = []
        self.publisher_result = dict(configured=True)

        def reconcile(ops, require=False, nodes=None, unavailable=(), release=None, credentials=None):
            names = sorted(owner_workers.service_inventory(ops) if nodes is None else nodes)
            self.rosters.append(names)
            self.publisher_unavailable.append(set(unavailable))
            self.hosts.events.append(("publisher", names))
            if isinstance(self.publisher_result, Exception):
                raise self.publisher_result
            return self.publisher_result
        self.enterContext(patch("publisher_fleet.reconcile_configured", side_effect=reconcile))

    # Helpers

    def write(self, value):
        self.path.write_text(json.dumps(value))

    def apply(self, **kwargs):
        return cluster.apply(self.cluster, self.root / "release", **kwargs)

    def approve(self, name="owner-x", number=60, key="O", **changes):
        path = self.root / ("request-" + name + ".json")
        path.write_text(json.dumps(request(name, number, key, **changes)))
        return owner_workers.approve(self.cluster, path)

    def export(self, name="owner-x"):
        output = self.root / (name + "-invitation.json")
        return owner_workers.export(self.cluster, name, output, self.manifest), output

    def install(self, name, invitation_path):
        """The owner installs an invitation completely: the worker's host service reports it."""
        data = invitation_path.read_bytes()
        invitation = json.loads(data)
        self.hosts.reports[invitation["host"]["overlay_ipv4"]] = dict(
            sha256=hashlib.sha256(data).hexdigest(), generation=invitation["generation"], peer_revision=invitation["peer_revision"])

    def activate(self, name, apply=None):
        return owner_workers.activate(self.cluster, name, self.root / "release", apply or (lambda: self.apply()))

    def update(self, name):
        """The owner installs a new invitation and the operator activates it."""
        _, path = self.export(name)
        self.install(name, path)
        return self.activate(name)

    def enroll(self, name="owner-x", number=60, key="O"):
        self.approve(name, number, key)
        self.apply()
        return self.update(name)

    def machines(self):
        return [m["name"] for m in json.loads(self.hosts.payloads["control"]["controller/controller.json"])["machines"]]

    def records(self):
        return owner_workers.read_records(self.state)

    def with_publisher(self, **apply_options):
        """Apply; give the memberships that the cache service receives."""
        self.apply(**apply_options)
        return self.rosters

    # Tests

    def test_requests_and_approvals_are_validated_before_anything_is_recorded(self):
        owner_workers.validate_request(request())
        for changes, message in ((dict(private_key="secret"), "unknown private_key"),
                                 (dict(wireguard_public_key="short"), "WireGuard"),
                                 (dict(slots=9), "CPU budget"),
                                 (dict(dedicated_host=False), "dedicated"),
                                 (dict(name="Owner-X"), "worker name"),
                                 (dict(public_ipv4="127.0.0.1"), "reachable"),
                                 (dict(certificate="not a certificate"), "certificate"),
                                 (dict(certificate=identity_fixture.certificate("host", "owner-x", days=200)), "365 more days")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                owner_workers.validate_request(request(**changes))
        self.apply()
        head = cluster_install.load_certificates(self.state)["head"]["host"]
        for arguments, changes, message in ((("head",), {}, "already exists"),
                                            (("owner-x", 60, "H"), {}, "another machine"),
                                            ((), dict(public_ipv4="198.51.100.10"), "duplicate address"),
                                            ((), dict(instance_id=uuid(10)), "duplicate installation identity"),
                                            ((), dict(architecture="arm64"), "architecture"),
                                            # A certificate gives its caller a role: it names one machine only.
                                            ((), dict(certificate=head), "certificate belongs to another machine")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                self.approve(*arguments, **changes)
        self.assertEqual(self.records(), {})
        self.assertNotIn("owner-x", cluster_install.load_certificates(self.state))
        # A repeated approval is idempotent; another request under the same name is refused.
        first = self.approve()
        self.assertEqual(first, dict(name="owner-x", state="approved", overlay_ipv4="10.79.0.100"))
        self.assertEqual(self.approve(), first)
        with self.assertRaisesRegex(ValueError, "other values"):
            self.approve(memory_mb=8192)
        # The request's certificate is the host certificate of the worker.
        self.assertEqual(cluster_install.load_certificates(self.state)["owner-x"], {"host": own_certificate()})
        with self.assertRaisesRegex(ValueError, "certificate belongs to another machine"):
            self.approve("owner-y", 61, "P", certificate=own_certificate())
        self.assertEqual(sorted(self.records()), ["owner-x"])

    def test_oversized_registration_preserves_readable_records(self):
        self.approve()
        before = self.records()
        limit = (self.state / owner_workers.RECORDS).stat().st_size
        with patch.object(owner_workers, "MAX_RECORDS_BYTES", limit):
            with self.assertRaisesRegex(ValueError, "records exceed"):
                self.approve("owner-y", 61, "P")
            self.assertEqual(self.records(), before)

    def test_lifecycle_never_contacts_the_owner_machine(self):
        self.apply()
        self.approve()
        inventory = self.cluster.inventory()
        self.assertTrue(inventory["owner-x"]["owner_managed"])
        self.assertNotIn("203.0.113.60", (self.state / "known_hosts").read_text())
        with self.assertRaisesRegex(ValueError, "run apply first"):
            self.export()
        # The additive apply prepares the network on the managed hosts only.
        result = self.apply()
        self.assertEqual(result["owner_managed"], {"owner-x": "pending"})
        self.assertEqual(result["installed"], [])
        self.assertEqual(result["peers_updated"], ["control", "head"])
        head = self.hosts.payloads["head"]
        self.assertIn("PublicKey = " + "O" * 43 + "=", head["wireguard.conf"].decode())
        self.assertIn("Endpoint = 203.0.113.60:51820", head["wireguard.conf"].decode())
        views = json.loads(self.hosts.payloads["control"]["controller/controller.json"])["topologies"]
        view = json.loads(base64.b64decode(views["lan:rack-1"]["data"]))
        self.assertEqual(view["members"]["owner-x"]["endpoint"], "203.0.113.60")
        self.assertEqual(view["members"]["owner-x"]["overlay"], "10.79.0.100")
        # A pending worker is not in service: no controller machine or host endpoint.
        self.assertNotIn("owner-x", self.machines())
        self.assertNotIn("owner-x", json.loads(head["peers.json"]))
        # The invitation, the owner's installation and the head's checks admit it.
        exported, path = self.export()
        self.assertEqual(oct(path.stat().st_mode & 0o777), "0o600")
        self.assertEqual(exported["sha256"], hashlib.sha256(path.read_bytes()).hexdigest())
        self.install("owner-x", path)
        self.hosts.installs.clear()
        result = self.activate("owner-x")
        self.assertEqual((result["state"], result["installed_revision"]), ("active", exported["peer_revision"]))
        # Existing workers accept peer updates through the controller.
        self.assertEqual(sorted(self.hosts.installs), [("control", "control"), ("head", True)])
        head = self.hosts.payloads["head"]
        self.assertIn("owner-x", self.machines())
        # The controller calls the worker with its identity and trusts the worker's recorded certificate.
        machine = next(m for m in json.loads(self.hosts.payloads["control"]["controller/controller.json"])["machines"]
                       if m["name"] == "owner-x")
        self.assertEqual(machine["certificate"], cluster_install.load_certificates(self.state)["owner-x"]["host"])
        self.assertNotIn("controller/credentials/owner-x", self.hosts.payloads["control"])
        self.assertIn("owner-x", json.loads(head["peers.json"]))
        # The head calls the worker with its own identity and trusts the worker's recorded certificate. No token exists.
        self.assertEqual(self.hosts.probes[-1], dict(public_key="O" * 43 + "=", overlay_ipv4="10.79.0.100", certificate=own_certificate()))
        self.assertFalse((self.state / "credentials" / "owner-x").exists())
        # Status and the host check reach managed hosts only.
        self.cluster.status()
        report = cluster_install.check(self.cluster, self.root / "release")
        self.assertEqual(report["owner_managed"], ["owner-x"])
        self.assertNotIn("owner-x", report["hosts"])
        listed = owner_workers.report(self.cluster)["workers"]["owner-x"]
        self.assertEqual((listed["state"], listed["in_service"], listed["network_prepared"]), ("active", True, True))
        self.assertNotIn("pending_update", listed)

    def test_every_operator_ssh_path_refuses_an_owner_managed_node(self):
        self.apply()
        self.approve()
        node = self.cluster.inventory()["owner-x"]
        operator = cluster.StaticCluster(self.deployment, self.root / "state")
        with patch.object(cluster_install, "run") as run:
            with self.assertRaisesRegex(ValueError, "owner-managed"):
                operator.ssh(node, ["true"])
            run.assert_not_called()
        # The shared preparation skips it instead of contacting it.
        self.assertEqual(cluster_install.prepare_hosts(self.cluster, self.cluster.inventory(), ["owner-x"], self.runtime), [])

    def test_pending_worker_stays_out_of_the_publisher_and_observer_views(self):
        import publisher_fleet
        import services
        rosters = self.with_publisher()
        self.approve()
        self.apply()
        self.assertEqual(rosters[-1], ["control", "external-c", "head", "worker-a", "worker-b"])
        _, _, inventory = services.control(self.cluster)
        self.assertNotIn("owner-x", inventory)
        config = services.observer_config(dict(listen="127.0.0.1:8099", projects=["example"]), inventory,
                                          cluster_install.load_certificates(self.state))
        self.assertNotIn("owner-x", [m["name"] for m in config["machines"]])
        # The publisher's own reconciliation enrolls and probes only the service view.
        seen = {}

        class Stop(Exception):
            pass

        def capture(cfg, nodes, head, release, certificates):
            seen["nodes"] = sorted(nodes)
            raise Stop

        found = dict(config=dict(hosts={}))
        ops = SimpleNamespace(state=self.state, inventory=self.cluster.inventory, check_guard=lambda: None,
                              cache_service=lambda: CACHE_SERVICE,
                              ssh=lambda node, argv, **kw: SimpleNamespace(stdout=json.dumps(found).encode()))
        # with_publisher patched reconcile_configured for the installer; call the original function.
        with patch.object(publisher_fleet, "inventory_config", side_effect=capture), self.assertRaises(Stop):
            ORIGINAL_RECONCILE(ops)
        self.assertEqual(seen["nodes"], ["control", "external-c", "head", "worker-a", "worker-b"])
        # After activation the publisher and the observer list it.
        self.update("owner-x")
        self.assertIn("owner-x", rosters[-1])
        # The head has no role for the cache outbox: the probe does not call it.
        self.assertEqual(set(self.hosts.probes[-1]), {"public_key", "overlay_ipv4", "certificate"})

    def test_invitation_holds_the_callers_certificates_and_no_secret(self):
        import configure
        self.with_publisher()
        self.approve()
        self.apply()
        _, path = self.export()
        data = path.read_bytes()
        invitation = json.loads(data)
        self.assertEqual(set(invitation), owner_workers.INVITATION_FIELDS)
        # The trust of the worker's host service: the control services, each head, and its own certificate as admin.
        # Each role comes from the machine and the service of the recorded certificate.
        certificates = cluster_install.load_certificates(self.state)
        self.assertEqual(invitation["trust"], cluster_install.host_trust("owner-x", self.cluster.inventory(), certificates))
        self.assertEqual([entry["certificate"] for entry in invitation["trust"] if entry["role"] == "admin"], [own_certificate()])
        # The installer accepts the trust: the admin certificate is the machine's own identity.
        identity = self.root / "identity"
        identity.mkdir()
        (identity / "key.pem").write_text("key")
        (identity / "cert.pem").write_text(own_certificate())
        with patch.object(configure, "IDENTITY", identity), patch.object(configure.os, "chown"):
            configure.machine_identity(invitation["trust"])
            other = [dict(entry, certificate=identity_fixture.certificate("host", "other")) if entry["role"] == "admin" else entry
                     for entry in invitation["trust"]]
            with self.assertRaisesRegex(ValueError, "role admin"):
                configure.machine_identity(other)
        self.assertEqual(invitation["publisher"]["instance_id"], uuid(60))
        self.assertEqual(set(invitation["publisher"]), {"version", "destinations", "instance_id"})
        self.assertEqual(invitation["release"], {k: v for k, v in self.runtime.items() if not k.startswith("archive_remote")})
        self.assertEqual([peer["name"] for peer in invitation["peers"]], ["control", "external-c", "head", "worker-a", "worker-b"])
        self.assertTrue(all(set(peer) == owner_workers.PEER_FIELDS for peer in invitation["peers"]))
        self.assertNotIn("operator_cidrs", invitation["host"])
        # No token, private key, principal, bucket secret, or operator path.
        for token in (self.state / "credentials").glob("*"):
            self.assertNotIn(token.read_text().strip().encode(), data, token)
        for forbidden in (b"token", b"PRIVATE KEY", b"principal", b"archive_remote", b"never-copy", b"AKIA",
                          str(self.state).encode(), str(self.root).encode(), b"203.0.113.7/32"):
            self.assertNotIn(forbidden, data)
        # Each export is a new generation, so an owner can tell the latest invitation.
        again = self.export()[0]
        self.assertGreater(again["generation"], invitation["generation"])
        self.assertNotEqual(again["sha256"], hashlib.sha256(data).hexdigest())

    def test_invitation_refuses_unknown_and_injected_fields(self):
        self.approve()
        self.apply()
        _, path = self.export()
        good = json.loads(path.read_bytes())
        owner_workers.validate_invitation(copy.deepcopy(good))
        cases = (
            (lambda v: v.update(controller={"principals": []}), "unknown controller"),
            (lambda v: v.update(cache_restore={"public_url": "https://cache.example.org/"}), "unknown cache_restore"),
            (lambda v: v.update(tokens=dict(host="1" * 64)), "unknown tokens"),
            (lambda v: v.update(generation=0), "generation"),
            (lambda v: v["release"].update(archive_remote_host="root@198.51.100.10"), "unknown archive_remote_host"),
            (lambda v: v["host"].update(operator_cidrs=["0.0.0.0/0"]), "unknown operator_cidrs"),
            (lambda v: v["host"].update(role="head"), "runs no attempts"),
            (lambda v: v["host"].update(max_running_attempts=1), "runs no attempts"),
            (lambda v: v["peers"][0].update(PostUp="touch /tmp/owned"), "unknown PostUp"),
            (lambda v: v["peers"][0].update(public_key="A" * 43 + "=\nPostUp = touch /tmp/owned"), "WireGuard"),
            (lambda v: v["peers"][0].update(endpoint_ipv4="127.0.0.1"), "reachable"),
            (lambda v: v["peers"][0].update(name="../head"), "worker name"),
            (lambda v: v.pop("trust"), "missing trust"),
            (lambda v: v["trust"].pop(0), "role admin"),
            (lambda v: v["trust"].append(dict(name="other/host", role="admin", certificate=identity_fixture.certificate())),
             "role admin"),
            (lambda v: v["trust"].append(dict(name="ci", role="principal", certificate=identity_fixture.certificate())),
             "unknown trust role"),
            (lambda v: v["trust"][0].update(token="1" * 64), "exactly the fields"),
            (lambda v: v["trust"][0].update(certificate="not a certificate"), "invitation trust"),
            (lambda v: v["trust"][1].update(certificate=v["trust"][0]["certificate"]), "invitation trust"),
            (lambda v: v["release"].update(archive_url="http://releases.example.org/runtime.tar.gz"), "HTTPS"),
            (lambda v: v["release"].update(rootfs_url="http://releases.example.org/rootfs.tar.zst"), "HTTPS"),
            (lambda v: v["release"].pop("rootfs_sha256"), "missing rootfs_sha256"),
            # The host configuration names no software: the update pin does.
            (lambda v: v["host"].update(image="sha256:" + "c" * 64), "unknown image"),
        )
        for change, message in cases:
            value = copy.deepcopy(good)
            change(value)
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                owner_workers.validate_invitation(value)

    def test_a_missing_or_stale_installation_or_wrong_head_evidence_leaves_the_worker_pending(self):
        self.apply()
        self.approve()
        self.apply()
        _, path = self.export()
        self.hosts.installs.clear()
        # The worker has no complete installation: its host service reports no invitation.
        with self.assertRaisesRegex(ValueError, "reports no complete installation"):
            self.activate("owner-x")
        self.install("owner-x", path)
        report = self.hosts.reports["10.79.0.100"]
        for change, message in ((dict(sha256="0" * 64), "installed another invitation"),
                                (dict(generation=report["generation"] - 1), "installed another invitation"),
                                (dict(peer_revision=report["peer_revision"] - 1), "installed another invitation")):
            self.hosts.reports["10.79.0.100"] = dict(report, **change)
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, message):
                self.activate("owner-x")
        self.hosts.reports["10.79.0.100"] = report

        def broken(change):
            def probe(request, installed):
                receipt = good_probe(request, installed)
                change(receipt)
                return receipt
            return probe
        for change, message in ((lambda r: r.update(wireguard=None), "WireGuard peer"),
                                (lambda r: r["wireguard"].update(allowed_ips="10.79.0.101/32"), "WireGuard peer"),
                                (lambda r: r["wireguard"].update(handshake_age=None), "handshake"),
                                (lambda r: r["wireguard"].update(handshake_age=4000), "handshake"),
                                (lambda r: r["status"].update(max_running_attempts=1), "worker-only"),
                                (lambda r: r["status"].update(head_worker_slots=4), "worker-only"),
                                (lambda r: r["status"].update(max_slots=8), "capacity")):
            self.hosts.probe = broken(change)
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                self.activate("owner-x")
        self.assertEqual(self.records()["owner-x"]["state"], "pending")
        self.assertNotIn("activation", self.records()["owner-x"])
        self.assertEqual(self.hosts.installs, [])
        self.assertNotIn("owner-x", self.machines())
        self.hosts.probe = good_probe
        self.assertEqual(self.activate("owner-x")["state"], "active")

    def test_activation_retry_and_repeated_activation(self):
        self.apply()
        self.approve()
        self.apply()
        _, path = self.export()
        self.install("owner-x", path)

        def failing():
            raise subprocess.CalledProcessError(1, ["configure"])
        with self.assertRaises(subprocess.CalledProcessError):
            self.activate("owner-x", failing)
        # The checks passed: a durable activation, not active yet; the next apply completes the admission.
        record = self.records()["owner-x"]
        self.assertEqual((record["state"], record["activation"]["published"]), ("pending", True))
        self.assertNotIn("owner-x", self.machines())
        # The report shows the actual admission, not the staged membership.
        listed = owner_workers.report(self.cluster)["workers"]["owner-x"]
        self.assertFalse(listed["in_service"])
        self.assertIn("not admitted yet", listed["activation"])
        self.apply()
        self.assertIn("owner-x", self.machines())
        record = self.records()["owner-x"]
        self.assertEqual((record["state"], record["installed_revision"]), ("active", 2))
        self.assertNotIn("activation", record)
        self.assertEqual(self.activate("owner-x")["state"], "active")

    def test_a_release_with_the_control_artifact_still_invites_and_activates(self):
        # The operator's release directory names the control artifact; the deployed record,
        # the tools manifest and the invitation omit the control artifact.
        release = self.release_file
        self.apply()
        deployed = json.loads((self.state / "deployed.json").read_text())
        self.assertEqual(deployed["release"], self.runtime)
        self.approve()
        # An additive apply with the same release record is no runtime change.
        self.apply()
        _, path = self.export()
        self.assertNotIn("control", json.dumps(json.loads(path.read_bytes())["release"]))
        self.install("owner-x", path)
        self.assertEqual(self.activate("owner-x")["state"], "active")
        # A deployed record that kept the control artifact still matches.
        (self.state / "deployed.json").write_text(json.dumps(dict(deployed, release=dict(self.runtime, control=release["control"]))))
        self.export()

    def test_publisher_enrolls_an_activation_before_the_controller_schedules_it(self):
        self.with_publisher()
        self.approve()
        self.apply()
        _, path = self.export()
        self.install("owner-x", path)
        # A publisher policy without an installed publisher stops the activation before admission.
        self.publisher_result = dict(configured=False)
        with self.assertRaisesRegex(ValueError, "cache service is not initialized"):
            self.activate("owner-x")
        # A failed publisher enrollment also stops it.
        self.publisher_result = RuntimeError("publisher host API refused the request")
        with self.assertRaisesRegex(RuntimeError, "refused"):
            self.activate("owner-x")
        record = self.records()["owner-x"]
        self.assertEqual((record["state"], record["activation"]["published"]), ("pending", False))
        # An activation that the publisher does not have stays out of a plain apply.
        self.publisher_result = dict(configured=True)
        self.apply()
        self.assertNotIn("owner-x", self.machines())
        self.assertEqual(self.records()["owner-x"]["state"], "pending")
        # The publisher enrolls it; the additive apply then fails: it is not scheduled.
        self.hosts.events.clear()

        def failing():
            raise subprocess.CalledProcessError(1, ["configure"])
        with self.assertRaises(subprocess.CalledProcessError):
            self.activate("owner-x", failing)
        self.assertEqual(self.hosts.events, [("publisher", ["control", "external-c", "head", "owner-x", "worker-a", "worker-b"])])
        self.assertEqual(self.records()["owner-x"]["state"], "pending")
        # Repeating activation must not discard the successful publisher enrollment.
        self.publisher_result = RuntimeError("publisher is now unavailable")
        retried = []
        self.activate("owner-x", lambda: retried.append(True))
        self.assertEqual(retried, [True])
        self.assertTrue(self.records()["owner-x"]["activation"]["published"])
        self.assertEqual(len(self.hosts.events), 1)
        self.publisher_result = dict(configured=True)
        # The retry admits it: the controller gets it only after the publisher has it.
        self.apply()
        self.assertEqual(self.records()["owner-x"]["state"], "active")
        published = next(i for i, (kind, names) in enumerate(self.hosts.events) if kind == "publisher" and "owner-x" in names)
        scheduled = next(i for i, (kind, names) in enumerate(self.hosts.events) if kind == "controller" and "owner-x" in names)
        self.assertLess(published, scheduled)

    def test_only_the_latest_invitation_activates(self):
        self.apply()
        self.approve()
        self.apply()
        first, path = self.export()
        self.install("owner-x", path)
        second, path = self.export()
        self.assertEqual(second["peer_revision"], first["peer_revision"])
        self.assertGreater(second["generation"], first["generation"])
        with self.assertRaisesRegex(ValueError, "installed another invitation"):
            self.activate("owner-x")
        self.install("owner-x", path)
        self.assertEqual(self.activate("owner-x")["state"], "active")

    def test_a_registration_near_its_end_can_be_listed_and_removed(self):
        self.approve()
        records = self.records()
        records["owner-x"]["request"]["certificate"] = identity_fixture.certificate("host", "owner-x", days=1)
        owner_workers.save_records(self.state, records)
        self.assertIn("owner-x", self.records())
        owner_workers.remove(self.cluster, "owner-x")
        self.assertNotIn("owner-x", self.records())

    def test_a_removed_name_is_not_approved_again_before_its_revocation(self):
        self.enroll()
        # The removal deletes the registration and its certificate: no later configuration trusts it.
        owner_workers.remove(self.cluster, "owner-x")
        self.assertNotIn("owner-x", self.records())
        self.assertNotIn("owner-x", cluster_install.load_certificates(self.state))
        # Neither a retry with the same identity nor a replacement may inherit the old peer.
        for number, key in ((60, "O"), (63, "R")):
            with self.subTest(number=number), self.assertRaisesRegex(ValueError, "not revoked yet"):
                self.approve("owner-x", number, key)
        self.assertNotIn("owner-x", cluster_install.load_certificates(self.state))
        self.apply(full=True)
        self.assertNotIn(own_certificate().encode(), self.hosts.payloads["control"]["controller/controller.json"])
        # The machine enrolls again with a new request: a new key and a new certificate.
        self.approve("owner-x", 63, "R")
        self.assertEqual(cluster_install.load_certificates(self.state)["owner-x"], {"host": own_certificate("owner-x", 63)})
        self.apply()
        _, path = self.export()
        self.assertIn(dict(name="owner-x/host", role="admin", certificate=own_certificate("owner-x", 63)),
                      json.loads(path.read_bytes())["trust"])
        # The report of the earlier installation does not activate the new registration.
        with self.assertRaisesRegex(ValueError, "installed another invitation"):
            self.activate("owner-x")
        self.assertEqual(self.hosts.probes[-1]["certificate"], own_certificate("owner-x", 63))
        self.install("owner-x", path)
        self.assertEqual(self.activate("owner-x")["state"], "active")

    def test_operator_waits_for_complete_matching_topology(self):
        record = dict(state="active", installed_revision=1)
        machine = dict(name="owner-x", reachable=True, desired_topology=3)
        with patch("membership.status", return_value=dict(machines=[machine])):
            for complete, matched, expected in [(False, False, 0), (True, False, 0), (True, True, 3)]:
                machine.update(installed_topology=dict(revision=3, complete=complete), topology_current=matched)
                result = owner_workers.observed(self.cluster, {"owner-x": record})
                self.assertEqual(result["owner-x"]["installed_revision"], expected)
        self.assertEqual(record["installed_revision"], 1)

    def test_status_reports_an_unreachable_owner_worker_without_failing(self):
        self.enroll()
        self.hosts.calls.clear()
        self.cluster.status()
        host = [argv for _, argv in self.hosts.calls if argv[:3] == ["python3", "-c", cluster_install.CONTROL_HOST_PROBE]]
        self.assertEqual(host[-1][3:], ["https://10.79.0.100:8090"])
        controller = [argv[2] for _, argv in self.hosts.calls
                      if argv[:2] == ["python3", "-c"] and argv[2].endswith(cluster_install.CONTROLLER_PROBE)]
        self.assertTrue(controller[-1].startswith("TOLERATED=set(['owner-x'])\n"))

    def test_activation_keeps_known_unavailable_managed_workers_in_the_publisher(self):
        rosters = self.with_publisher()
        self.approve()
        self.hosts.down.add("worker-a")
        self.apply()
        self.publisher_unavailable.clear()
        self.update("owner-x")
        self.assertEqual(self.publisher_unavailable, [{"worker-a"}, {"worker-a"}])
        self.assertIn("worker-a", rosters[-1])
        self.assertIn("worker-a", self.machines())

    def test_publisher_probes_managed_and_new_or_changed_owner_hosts_only(self):
        import publisher_fleet
        nodes = dict(head=dict(role="worker"), worker=dict(role="worker"), changed=dict(role="worker"),
                     kept=dict(role="worker", owner_managed=True),
                     new=dict(role="worker", owner_managed=True), moved=dict(role="worker", owner_managed=True))

        certificate = identity_fixture.certificate("host")

        def entry(name):
            return dict(url="https://" + name + ":8090", certificate=certificate, instance_id=uuid(1))
        workers = {name: entry(name) for name in nodes}
        installed = {name: entry(name) for name in ("head", "worker", "changed", "kept", "moved", "retired")}
        installed["moved"]["url"] = "https://old:8090"
        installed["changed"]["instance_id"] = uuid(2)
        self.assertEqual(publisher_fleet.probe_names(workers, installed, nodes), ["changed", "head", "moved", "new", "worker"])
        self.assertEqual(publisher_fleet.probe_names(workers, installed, nodes, {"worker", "changed", "new"}),
                         ["changed", "head", "moved", "new"])

    def test_peer_update_removes_the_routes_of_departed_peers(self):
        import configure
        root = self.root / "host"
        dest, payload, key = root / "etc", root / "payload", root / "key"
        (dest / "identity").mkdir(parents=True)
        payload.mkdir()
        own = identity_fixture.certificate("host", "owner-x")
        (dest / "identity" / "key.pem").write_text("key")
        (dest / "identity" / "cert.pem").write_text(own)
        for directory in (dest, payload):
            (directory / "config.json").write_text(json.dumps({"image": "fixed"}))
            (directory / "release.json").write_text('{"image":"fixed"}')
            (directory / "peers.json").write_text("{}")
            (directory / "trust.json").write_text(json.dumps([dict(name="owner-x/host", role="admin", certificate=own)]))
        (payload / "wireguard.conf").write_text("[Interface]\nPrivateKey = @PRIVATE_KEY@\n[Peer]\nAllowedIPs = 10.79.0.10/32\n")
        (payload / "firewall.nft").write_text("rules")
        key.write_text("private")
        real = Path

        def mapped(path):
            return {"/etc/cuenca": dest, "/etc/wireguard/cuenca.key": key}.get(str(path)) or real(path)

        def output(argv, **kwargs):
            if argv[:2] == ["ip", "-4"]:
                return b"10.79.0.10 scope link\n10.79.0.99 proto static scope link\n10.79.0.0/24 scope link\n"
            return b"wg config"
        with patch.object(configure, "Path", side_effect=mapped), patch.object(configure, "run") as run, patch.object(configure.subprocess, "check_output", side_effect=output), \
             patch.object(configure, "write"), patch.object(configure.os, "chown"), \
             patch.object(configure, "IDENTITY", dest / "identity"), patch.object(configure, "TRUST", dest / "trust.json"), \
             patch.object(configure, "WIREGUARD_DIR", str(dest)):
            configure.grow_peers(payload)
        calls = [call.args for call in run.call_args_list]
        self.assertIn(("ip", "-4", "route", "replace", "10.79.0.10/32", "dev", "cuenca"), calls)
        self.assertIn(("ip", "-4", "route", "del", "10.79.0.99/32", "dev", "cuenca"), calls)
        self.assertNotIn(("ip", "-4", "route", "del", "10.79.0.10/32", "dev", "cuenca"), calls)
        self.assertFalse(any(args[:4] == ("ip", "-4", "route", "del") and "10.79.0.0/24" in args for args in calls))

    def test_stale_owner_limits_links_without_blocking_growth(self):
        first = self.enroll()
        revision = first["installed_revision"]
        value = document()
        value["nodes"]["worker-d"] = dict(value["nodes"]["worker-b"], instance_id=uuid(50), public_ipv4="198.51.100.50",
                                          overlay_ipv4="10.79.0.50", private_ipv4="10.0.0.50")
        self.write(value)
        self.hosts.names["198.51.100.50"] = "worker-d"
        result = self.apply()
        self.assertEqual(result["installed"], ["worker-d"])
        self.assertEqual(result["missing_peers"], {"owner-x": ["worker-d"]})
        self.assertEqual(result["owner_updates_pending"], ["owner-x"])
        # Both workers can use the existing head immediately.
        self.assertIn("AllowedIPs = 10.79.0.50/32", self.hosts.payloads["head"]["wireguard.conf"].decode())
        self.assertTrue({"owner-x", "worker-d"} <= set(self.machines()))
        peers = json.loads(self.hosts.payloads["head"]["peers.json"])
        self.assertTrue(peers["owner-x"]["tracks_topology"])
        self.assertLessEqual(peers["owner-x"]["peer_since"], revision)
        self.assertEqual(peers["worker-d"]["peer_since"], revision + 1)
        self.assertTrue(peers["worker-d"]["tracks_topology"])
        report = owner_workers.report(self.cluster)
        self.assertEqual(report["peer_revision"], revision + 1)
        self.assertIn("pending_update", report["workers"]["owner-x"])
        self.assertEqual(report["missing_peers"], {"owner-x": ["worker-d"]})
        # The optional update restores the direct transfer path.
        _, path = self.export()
        self.assertIn("worker-d", [peer["name"] for peer in json.loads(path.read_bytes())["peers"]])
        # The worker reports the earlier invitation until its owner installs the update.
        with self.assertRaisesRegex(ValueError, "installed another invitation"):
            self.activate("owner-x")
        self.assertIn("worker-d", self.machines())
        self.install("owner-x", path)
        self.activate("owner-x")
        self.assertIn("worker-d", self.machines())
        self.assertEqual(owner_workers.report(self.cluster)["missing_peers"], {})
        self.assertEqual(peers, json.loads(self.hosts.payloads["head"]["peers.json"]))

    def test_activation_tries_another_compatible_head_after_transport_failure(self):
        value = document()
        value["nodes"]["head-2"] = dict(value["nodes"]["head"], instance_id=uuid(50),
                                        public_ipv4="198.51.100.50", overlay_ipv4="10.79.0.50")
        self.write(value)
        self.hosts.names["198.51.100.50"] = "head-2"
        original = self.cluster.ssh
        attempted = []

        def ssh(node, argv, **kwargs):
            if argv[:3] == ["python3", "-c", owner_workers.ACTIVATION_PROBE]:
                attempted.append(self.hosts.names[node["public_ipv4"]])
                if len(attempted) == 1:
                    raise subprocess.CalledProcessError(75, "probe")
            return original(node, argv, **kwargs)

        with patch.object(self.cluster, "ssh", side_effect=ssh):
            self.enroll()
        self.assertEqual(attempted, ["head", "head-2"])

    def test_new_head_can_start_without_an_existing_owner(self):
        revision = self.enroll()["installed_revision"]
        value = document()
        value["nodes"]["head-2"] = dict(value["nodes"]["head"], instance_id=uuid(50),
                                        public_ipv4="198.51.100.50", overlay_ipv4="10.79.0.50")
        self.write(value)
        self.hosts.names["198.51.100.50"] = "head-2"
        result = self.apply()
        self.assertEqual(result["missing_peers"], {"owner-x": ["head-2"]})

        def machines():
            control = self.hosts.payloads["control"]
            return {m["name"]: m for m in json.loads(control["controller/controller.json"])["machines"]}

        m = machines()
        self.assertEqual(m["owner-x"]["peer_through"], revision)
        self.assertLessEqual(m["head"]["peer_since"], revision)
        self.assertEqual(m["head-2"]["peer_since"], revision + 1)
        self.update("owner-x")
        self.assertEqual(machines()["owner-x"]["peer_through"], revision + 1)

    def test_a_new_certificate_of_a_caller_needs_a_new_invitation(self):
        revision = self.enroll()["installed_revision"]
        # The controller's identity is made again on the control node.
        self.hosts.certificates[("control", "controller")] = identity_fixture.certificate("controller", "control")
        result = self.apply(full=True)
        self.assertEqual(result["owner_updates_pending"], ["owner-x"])
        self.assertEqual(owner_workers.report(self.cluster)["peer_revision"], revision + 1)
        _, path = self.export()
        trust = {entry["name"]: entry["certificate"] for entry in json.loads(path.read_bytes())["trust"]}
        self.assertEqual(trust["control/controller"], self.hosts.certificates[("control", "controller")])
        # A worker that is not a head calls no owner-managed worker: its new certificate changes no peer.
        self.hosts.certificates[("worker-a", "host")] = identity_fixture.certificate("host", "worker-a")
        self.apply(full=True)
        self.assertEqual(owner_workers.report(self.cluster)["peer_revision"], revision + 1)
        # A rotated head remains available, but the old invitation lacks its caller identity.
        self.hosts.certificates[("head", "host")] = identity_fixture.certificate("host", "head")
        result = self.apply(full=True)
        self.assertEqual(owner_workers.report(self.cluster)["peer_revision"], revision + 2)
        self.assertEqual(result["owner_updates_pending"], ["owner-x"])
        self.assertEqual(result["missing_peers"], {"owner-x": ["control", "head"]})
        self.assertIn("head", self.machines())
        self.update("owner-x")
        self.assertIn("head", self.machines())

    def test_owner_admission_does_not_require_updates_to_other_owners(self):
        self.enroll()
        self.approve("owner-y", 61, "P")
        self.apply()
        self.update("owner-y")
        self.assertTrue({"owner-x", "owner-y"} <= set(self.machines()))
        self.assertEqual(owner_workers.report(self.cluster)["missing_peers"], {"owner-x": ["owner-y"]})

    def test_concurrent_approvals_do_not_invalidate_additive_enrollment(self):
        self.enroll()
        self.approve("owner-y", 61, "P")
        self.apply()
        _, path = self.export("owner-y")
        self.install("owner-y", path)
        # Another approval changes the peers but preserves the verified head.
        self.approve("owner-z", 62, "Q")
        self.apply()
        self.activate("owner-y")
        self.assertEqual({name: record["state"] for name, record in self.records().items()},
                         {"owner-x": "active", "owner-y": "active", "owner-z": "pending"})
        self.assertTrue({"owner-x", "owner-y"} <= set(self.machines()))
        self.assertNotIn("owner-z", self.machines())

    def test_removal_is_a_managed_only_full_apply_and_reports_surviving_owner_updates(self):
        rosters = self.with_publisher()
        self.enroll()
        self.approve("owner-y", 61, "P")
        self.apply()
        self.update("owner-x")
        self.update("owner-y")
        self.assertIn("owner-y", rosters[-1])
        # The owner of owner-y is gone: the operator removes it without contacting it.
        owner_workers.remove(self.cluster, "owner-y")
        with self.assertRaisesRegex(ValueError, "apply --full"):
            self.apply()
        self.assertNotIn("owner-y", cluster_install.load_certificates(self.state))
        self.hosts.payloads.clear()
        result = self.apply(full=True)
        self.assertEqual(result["owner_updates_pending"], ["owner-x"])
        for name, payload in self.hosts.payloads.items():
            self.assertFalse(any(own_certificate("owner-y", 61).encode() in data for data in payload.values()), name)
            self.assertNotIn("P" * 43, payload["wireguard.conf"].decode(), name)
            self.assertNotIn("203.0.113.61", payload["firewall.nft"].decode(), name)
        self.assertNotIn("owner-y", rosters[-1])
        self.assertIn("owner-x", rosters[-1])
        # The surviving owner worker stays in service and has a pending revocation update.
        self.assertIn("owner-x", self.machines())
        listed = owner_workers.report(self.cluster)["workers"]
        self.assertEqual(sorted(listed), ["owner-x"])
        self.assertIn("pending_update", listed["owner-x"])

    def test_unrelated_configuration_and_new_projects_keep_the_owner_active(self):
        self.enroll()
        key = self.records()["owner-x"]["compatibility"]
        value = document()
        value["nodes"]["head"]["attempt_memory_mb"] = 8192
        self.write(value)
        policy_path = self.deployment / "policy.json"
        policy = json.loads(policy_path.read_text())
        policy["access"]["principals"]["another"] = dict(projects=["example"], priority=1, patches=False)
        write_json(policy_path, policy)
        directory = self.deployment / "native-cache-profiles/example"
        reader = directory / "config.toml"
        reader.write_text(reader.read_text() + "# Updated reader policy\n")
        profile = json.loads((directory / "profile.json").read_text())
        profile["config_sha256"] = hashlib.sha256(reader.read_bytes()).hexdigest()
        write_json(directory / "profile.json", profile)
        self.apply(full=True)
        self.assertEqual((self.records()["owner-x"]["state"], self.records()["owner-x"]["compatibility"]),
                         ("active", key))
        policy["projects"]["new-project"] = dict(policy["projects"]["example"], repository="https://github.com/another/project")
        write_json(policy_path, policy)
        service_path = self.deployment / "cache-service.json"
        service = json.loads(service_path.read_text())
        service["projects"]["new-project"] = dict(service["projects"]["example"], scope="another/project")
        write_json(service_path, service)
        write_profile(self.deployment, "new-project", "another/project")
        self.apply(full=True)
        self.assertEqual((self.records()["owner-x"]["state"], self.records()["owner-x"]["compatibility"]),
                         ("active", key))
        self.assertIn("owner-x", self.machines())

    def test_a_release_with_the_same_root_files_keeps_the_owner_worker_in_service(self):
        """Release A is installed on the owner's worker; release B changes the software and no root file.

        The worker stays active and in the controller, which pins the software of B: the
        controller sends the pin, and the worker installs it as its build user without an
        owner (hostmachine_test.go and test_software.py cover those two steps).
        """
        self.enroll()
        key = self.records()["owner-x"]["compatibility"]
        release = dict(self.release_file, image="sha256:" + "c" * 64, rootfs_sha256="f" * 64,
                       rootfs_url="https://cache.example.org/runtimes/" + "f" * 64 + ".tar.zst")
        (self.root / "release/release.json").write_text(json.dumps(release))
        pin(self.deployment, self.root / "release")
        self.hosts.image = release["image"]
        self.apply(full=True)
        self.assertEqual((self.records()["owner-x"]["state"], self.records()["owner-x"]["compatibility"]), ("active", key))
        self.assertIn("owner-x", self.machines())
        controller = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.assertEqual(controller["update_pin"]["runtime"]["sha256"], "f" * 64)
        self.assertEqual(controller["update_pin"], json.loads(self.hosts.payloads["worker-a"]["update-pin.json"]))
        # The operator needs the tools of the new release to export a later invitation.
        with self.assertRaisesRegex(ValueError, "tools release does not match"):
            self.export()

    def test_failed_readiness_keeps_the_active_owner_registration(self):
        self.enroll()
        before = self.records()
        files = dict(owner_workers.root_files(), **{"configure.py": "0" * 64})
        with patch.object(owner_workers, "root_files", return_value=files), \
                patch.object(cluster_install, "check_hosts", side_effect=ValueError("SSH source")):
            with self.assertRaisesRegex(ValueError, "SSH source"):
                self.apply(full=True)
        self.assertEqual(self.records(), before)

    def test_a_changed_root_file_takes_the_owner_worker_out_of_service(self):
        self.enroll()
        # The files that only the build user or the control node runs are not in the key.
        files = owner_workers.root_files()
        self.assertFalse({"launch.py", "software.py", "toolchain_fetch.py", "runtime_fetch.py", "control_install.py",
                          "storage_access.py", "systemd/control/cuenca-controller.service"} & set(files))
        self.assertTrue({"configure.py", "precheck.py", "native_executor.py", "contracts.py"} <= set(files))
        self.assertIn("systemd/cuenca-attempts.service", files)
        with patch.object(owner_workers, "root_files", return_value=dict(files, **{"configure.py": "0" * 64})):
            self.apply(full=True)
            self.assertEqual(self.records()["owner-x"]["state"], "pending")
            self.assertNotIn("owner-x", self.machines())
            # The worker still reports the earlier invitation.
            with self.assertRaisesRegex(ValueError, "configuration changed after this invitation"):
                self.activate("owner-x")
            # The owner installs the new root part.
            self.assertEqual(self.update("owner-x")["state"], "active")

    def test_a_settings_change_with_the_same_runtime_needs_a_new_invitation(self):
        self.enroll()
        # Additive growth cannot take a worker out of the controller, so it refuses a changed configuration.
        with self.assertRaisesRegex(ValueError, "owner-x.*apply --full"):
            owner_workers.check_compatibility(self.state, self.cluster.inventory(), True, None, grow=True)
        self.assertEqual(self.records()["owner-x"]["state"], "active")
        # A drained full apply raises the cluster's free-space floor: the runtime is the same, the worker's
        # installation is not.
        value = document()
        value["execution"]["min_free_bytes"] = 20 * GIB
        self.write(value)
        self.hosts.probe = lambda request, report: dict(good_probe(request, report), status=dict(
            good_probe(request, report)["status"], min_free_bytes=20 * GIB))
        rosters = self.with_publisher(full=True)
        self.assertEqual(self.records()["owner-x"]["state"], "pending")
        self.assertNotIn("owner-x", self.machines())
        self.assertNotIn("owner-x", rosters[-1])
        self.assertFalse(owner_workers.report(self.cluster)["workers"]["owner-x"]["in_service"])
        # The installation of the earlier invitation cannot admit it.
        with self.assertRaisesRegex(ValueError, "configuration changed after this invitation"):
            self.activate("owner-x")
        self.assertEqual(self.update("owner-x")["state"], "active")
        self.assertIn("owner-x", self.machines())
        self.assertIn("owner-x", rosters[-1])

    def test_an_owner_worker_takes_the_cluster_floor_and_its_key_has_no_attempt_fields(self):
        control = dict(role="control", operator_cidrs=["203.0.113.7/32"], min_free_bytes=20 * GIB)
        record = dict(request=request(), overlay_ipv4="10.79.0.100")
        self.assertEqual(owner_workers.owner_node(record, control)["min_free_bytes"], 20 * GIB)
        own = dict(record, request=request(min_free_bytes=5 * GIB))
        self.assertEqual(owner_workers.owner_node(own, control)["min_free_bytes"], 5 * GIB)
        host = owner_workers.owner_node(record, control)
        self.assertEqual(owner_workers.compatibility(host, None),
                         owner_workers.compatibility(dict(host, max_running_attempts=1, attempt_head_worker_slots=2), None))
        self.assertNotEqual(owner_workers.compatibility(host, None),
                            owner_workers.compatibility(dict(host, min_free_bytes=5 * GIB), None))
        # The cluster's floor must fit the worker's data filesystem; the request can give its own.
        small = dict(record, request=request(data_gib=20))
        with self.assertRaisesRegex(ValueError, "owner-x.*--min-free-bytes"):
            owner_workers.owner_node(small, control)
        self.assertEqual(owner_workers.owner_node(dict(small, request=request(data_gib=20, min_free_bytes=5 * GIB)), control)
                         ["min_free_bytes"], 5 * GIB)

    def test_approve_refuses_a_cluster_floor_that_fills_the_data_filesystem(self):
        # The cluster's floor is the default 10 GiB. The worker's installation needs it below the free-space
        # target of its data filesystem: a quarter of it, at most 60 GiB.
        for data_gib in (10, 40):
            with self.assertRaisesRegex(ValueError, r"cluster's free-space floor \(10737418240 bytes\).*--min-free-bytes"):
                self.approve(data_gib=data_gib)
        self.assertNotIn("owner-x", self.records())
        self.assertEqual(self.approve(data_gib=10, min_free_bytes=GIB)["state"], "approved")

    def test_a_region_change_keeps_the_owner_worker_in_service(self):
        self.enroll()
        before = self.records()["owner-x"]
        service = copy.deepcopy(CACHE_SERVICE)
        service["stores"]["private"]["region"] = "eu-west-2"
        write_json(self.deployment / "cache-service.json", service)
        self.apply(full=True)
        after = self.records()["owner-x"]
        self.assertEqual(after["state"], "active")
        self.assertEqual(after["compatibility"], before["compatibility"])
        self.assertEqual(after["invitation"], before["invitation"])
        self.assertIn("owner-x", self.machines())

    def test_a_changed_publisher_destination_takes_the_worker_out_of_service(self):
        rosters = self.with_publisher()
        self.enroll()
        self.assertIn("owner-x", rosters[-1])
        service = copy.deepcopy(CACHE_SERVICE)
        service["stores"]["private"]["bucket"] = "other-cache"
        write_json(self.deployment / "cache-service.json", service)
        self.apply(full=True)
        self.assertEqual(self.records()["owner-x"]["state"], "pending")
        self.assertNotIn("owner-x", self.machines())
        self.assertNotIn("owner-x", rosters[-1])
        _, path = self.export()
        self.assertEqual(json.loads(path.read_bytes())["publisher"]["destinations"][0]["bucket"], "other-cache")

    def test_admission_waits_for_the_controller_confirmation(self):
        self.apply()
        self.approve()
        self.apply()
        _, path = self.export()
        self.install("owner-x", path)

        def unconfirmed(skip=()):
            raise subprocess.CalledProcessError(1, ["status"])
        self.cluster.status = unconfirmed
        with self.assertRaises(subprocess.CalledProcessError):
            self.activate("owner-x")
        # The head has the new membership, but the controller did not confirm it.
        self.assertIn("owner-x", self.machines())
        record = self.records()["owner-x"]
        self.assertEqual((record["state"], record["activation"]["published"]), ("pending", True))
        listed = owner_workers.report(self.cluster)["workers"]["owner-x"]
        self.assertFalse(listed["in_service"])
        self.assertIn("not admitted yet", listed["activation"])
        del self.cluster.status
        self.apply()
        record = self.records()["owner-x"]
        self.assertEqual(record["state"], "active")
        self.assertNotIn("activation", record)
        self.assertTrue(owner_workers.report(self.cluster)["workers"]["owner-x"]["in_service"])


ORIGINAL_RECONCILE = __import__("publisher_fleet").reconcile_configured


class OwnerInstallTests(unittest.TestCase):
    """The owner's installer on a fake machine: every step is a recorded command."""

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.enterContext(patch.dict(worker.os.environ, SSH_CONNECTION=""))
        self.local, self.key = self.root / "cuenca-worker", self.root / "wireguard/cuenca.key"
        self.host_config, self.deployment = self.root / "etc/cuenca/config.json", self.root / "deployment"
        self.staging = self.root / "staging"
        self.staging.mkdir()
        self.manifest = self.root / "release.json"
        self.manifest.write_text(json.dumps(dict(schema=1, version="2026.11.1", runtime=RELEASE)))
        self.calls, self.configured, self.public_key = [], [], "O" * 43 + "="
        self.fail_configure = False
        # The machine's own certificate, and the certificates of its callers by trust entry name.
        self.identity, self.certificate = self.host_config.parent / "identity", identity_fixture.certificate("host", "owner-x")
        self.callers = {"control/controller": ("controller", identity_fixture.certificate("controller", "control")),
                        "control/cache": ("cache", identity_fixture.certificate("cache", "control")),
                        "control/observer": ("observer", identity_fixture.certificate("observer", "control")),
                        "head/host": ("head", identity_fixture.certificate("host", "head"))}
        self.enterContext(patch("sys.stdout", io.StringIO()))
        self.request = worker.make_request(dict(name="owner-x", public_ipv4="203.0.113.60", cpus=8, memory_mb=16384,
                                               slots=6, data_gib=200),
                                          local=self.local, key=self.key, host_config=self.host_config,
                                          runner=self.machine, architecture="amd64")

    def machine(self, argv, **kwargs):
        argv = [str(a) for a in argv]
        self.calls.append(argv)
        if argv == ["wg", "genkey"]:
            return subprocess.CompletedProcess(argv, 0, "PRIVATE-KEY\n")
        if argv == ["wg", "pubkey"]:
            return subprocess.CompletedProcess(argv, 0, self.public_key + "\n")
        if argv[:2] == ["sh", "-c"] and "openssl genpkey -algorithm ML-DSA-87" in argv[2]:
            # The identity script makes the key and the certificate only when they are missing.
            self.identity.mkdir(parents=True, exist_ok=True)
            if not (self.identity / "cert.pem").exists():
                (self.identity / "key.pem").write_text("-----BEGIN PRIVATE KEY-----\nseed\n-----END PRIVATE KEY-----\n")
                (self.identity / "cert.pem").write_text(self.certificate)
            return subprocess.CompletedProcess(argv, 0, (self.identity / "cert.pem").read_text())
        if argv[:3] == ["python3", "-c", (ROOT / "host/prerequisites.py").read_text()] and "--check" in argv:
            return subprocess.CompletedProcess(argv, 0, json.dumps(dict(ready=True, missing_packages=[], disk={})), "")
        if argv[:3] == ["python3", "-c", (ROOT / "host/runtime_fetch.py").read_text()]:
            request = json.loads(kwargs["input"])
            return subprocess.CompletedProcess(argv, 0, json.dumps(dict(
                version=1, verified=True, image=request["image"], architecture=request["architecture"],
                sha256=request["sha256"], bytes=request["bytes"], downloaded=True)))
        if argv[0] == "python3" and argv[1].endswith("/host/configure.py"):
            payload = Path(argv[2])
            files = {str(p.relative_to(payload)): p.read_bytes() for p in payload.rglob("*")
                     if p.is_file() and p.relative_to(payload).parts[0] != "host"}
            self.configured.append(("--peers-only" in argv, files))
            if self.fail_configure == "refused":
                raise subprocess.CalledProcessError(cluster_install.CONFIGURE_REFUSED, argv)
            if self.fail_configure:
                self.save_host_files(files)
                raise subprocess.CalledProcessError(1, argv)
        return subprocess.CompletedProcess(argv, 0, "")

    def save_host_files(self, files):
        self.host_config.parent.mkdir(parents=True, exist_ok=True)
        self.host_config.write_bytes(files["config.json"])
        (self.host_config.parent / "release.json").write_bytes(files["release.json"])
        (self.host_config.parent / "trust.json").write_bytes(files["trust.json"])
        if "cache-publisher.json" in files:
            (self.host_config.parent / "cache-publisher.json").write_bytes(files["cache-publisher.json"])
        shutil.copytree(ROOT / "host", self.deployment, dirs_exist_ok=True, ignore=shutil.ignore_patterns("__pycache__"))

    def steps(self):
        programs = {(ROOT / "host/prerequisites.py").read_text(): "prerequisites",
                    (ROOT / "host/runtime_fetch.py").read_text(): "fetch"}
        result = []
        for argv in self.calls:
            if argv[:2] == ["python3", "-c"] and argv[2] in programs and "--check" not in argv:
                result.append(programs[argv[2]])
            elif argv[0] == "python3" and argv[1].endswith("/host/configure.py"):
                result.append("configure")
        return result

    def trust(self, callers=None):
        callers = self.callers if callers is None else callers
        return [dict(name="owner-x/host", role="admin", certificate=self.certificate)] + [
            dict(name=name, role=role, certificate=certificate) for name, (role, certificate) in callers.items()]

    def invitation(self, revision=3, extra_peers=(), generation=1, callers=None, **host_changes):
        host = dict(role="worker", instance_id=self.request["instance_id"], public_ipv4="203.0.113.60",
                    overlay_ipv4="10.79.0.100", cpus=8, memory_mb=16384, slots=6, data_gib=200, max_workers=1,
                    max_running_attempts=0, attempt_head_worker_slots=0,
                    min_free_bytes=10 * GIB, native_lake_cache=False, native_cache_outbox=False)
        host.update(host_changes)
        peers = [dict(name="head", public_key="H" * 43 + "=", overlay_ipv4="10.79.0.10", endpoint_ipv4="198.51.100.10"),
                 dict(name="worker-a", public_key="W" * 43 + "=", overlay_ipv4="10.79.0.20", endpoint_ipv4="198.51.100.20"),
                 *extra_peers]
        value = dict(version=1, kind=owner_workers.INVITATION_KIND, name="owner-x", instance_id=host["instance_id"],
                     wireguard_public_key="O" * 43 + "=", release=owner_workers.public_release(dict(RELEASE, toolchains=TABLE, toolchain_set=SET)), host=host,
                     tools=dict(version="2026.11.1", manifest_sha256=hashlib.sha256(self.manifest.read_bytes()).hexdigest()),
                     peers=peers, peer_revision=revision, generation=generation, trust=self.trust(callers))
        data = json.dumps(value).encode()
        return owner_workers.validate_invitation(value), hashlib.sha256(data).hexdigest(), data

    def install(self, invitation, digest, **kwargs):
        kwargs.setdefault("tools_manifest", self.manifest)
        return worker.install(invitation, digest, ["192.0.2.0/24"], 2222, local=self.local, key=self.key,
                             host_config=self.host_config, deployment=self.deployment, runner=self.machine,
                             staging=self.staging, **kwargs)

    def test_request_is_public_and_the_keys_stay_on_the_machine(self):
        text = json.dumps(self.request)
        self.assertNotIn("PRIVATE-KEY", text)
        self.assertNotIn("PRIVATE KEY", text)
        owner_workers.validate_request(self.request)
        self.assertEqual(self.request["wireguard_public_key"], self.public_key)
        self.assertEqual(self.key.read_text(), "PRIVATE-KEY\n")
        self.assertEqual(oct(self.key.stat().st_mode & 0o777), "0o600")
        # The request carries the certificate of the machine's identity, beside the host configuration.
        self.assertEqual(self.request["certificate"], self.certificate)
        again = worker.make_request(dict(name="owner-x", public_ipv4="203.0.113.60", cpus=8, memory_mb=16384, slots=6,
                                        data_gib=200), local=self.local, key=self.key, host_config=self.host_config,
                                   runner=self.machine, architecture="amd64")
        self.assertEqual(again, self.request)
        self.assertEqual(self.calls.count(["wg", "genkey"]), 1)
        with self.assertRaisesRegex(ValueError, "other values"):
            worker.make_request(dict(name="owner-x", public_ipv4="203.0.113.60", cpus=4, memory_mb=16384, slots=4,
                                    data_gib=200), local=self.local, key=self.key, host_config=self.host_config,
                               runner=self.machine, architecture="amd64")
        # A new identity does not match the recorded request.
        (self.identity / "cert.pem").write_text(identity_fixture.certificate("host", "owner-x"))
        with self.assertRaisesRegex(ValueError, "identity .* differs from the recorded request"):
            worker.make_request(dict(name="owner-x", public_ipv4="203.0.113.60", cpus=8, memory_mb=16384, slots=6,
                                    data_gib=200), local=self.local, key=self.key, host_config=self.host_config,
                               runner=self.machine, architecture="amd64")

    def test_owner_ssh_session_must_survive_the_firewall(self):
        invitation, digest, _ = self.invitation()
        with patch.dict(worker.os.environ, SSH_CONNECTION="10.0.1.5 34567 10.0.1.8 2222"):
            with self.assertRaisesRegex(ValueError, "firewall would block"):
                self.install(invitation, digest)
        self.assertFalse(self.steps())
        with patch.dict(worker.os.environ, SSH_CONNECTION="192.0.2.5 34567 10.0.1.8 2222"):
            self.install(invitation, digest)
        self.assertTrue(self.configured)

    def test_install_renders_structured_configuration_and_reports_the_invitation(self):
        invitation, digest, _ = self.invitation()
        report = self.install(invitation, digest)
        # The owner's machine loads no image: its build user installs the software (host/software.py).
        self.assertEqual(self.steps(), ["prerequisites", "configure"])
        peers_only, files = self.configured[-1]
        self.assertFalse(peers_only)
        # The payload holds no secret.
        self.assertEqual(sorted(files), ["config.json", "firewall.nft", "peers.json", "release.json", "trust.json",
                                         "update-pin.json", "wireguard.conf"])
        self.assertEqual(json.loads(files["update-pin.json"]), cluster_install.update_pin(invitation["release"]))
        self.assertEqual(json.loads(files["peers.json"]), {})
        # The host service trusts the callers of the invitation, and its own certificate as admin.
        self.assertEqual(json.loads(files["trust.json"]), invitation["trust"])
        config = json.loads(files["config.json"])
        self.assertEqual((config["operator_cidrs"], config["ssh_port"]), (["192.0.2.0/24"], 2222))
        self.assertEqual(json.loads(files["release.json"]), invitation["release"])
        wireguard, rules = files["wireguard.conf"].decode(), files["firewall.nft"].decode()
        self.assertIn("PrivateKey = @PRIVATE_KEY@", wireguard)
        self.assertIn("Endpoint = 198.51.100.10:51820", wireguard)
        self.assertNotIn("PostUp", wireguard)
        self.assertIn("ip saddr { 192.0.2.0/24 } tcp dport 2222 accept", rules)
        self.assertNotIn("203.0.113.7", rules)
        # After the complete installation the host service reports the invitation (hostservice.InstalledInvitation).
        expected = dict(sha256=digest, generation=1, peer_revision=3)
        self.assertEqual(report, expected)
        path = self.host_config.parent / "invitation.json"
        self.assertEqual(json.loads(path.read_text()), dict(expected, complete=True))
        self.assertEqual(oct(path.stat().st_mode & 0o777), "0o644")
        self.assertEqual(list(self.staging.iterdir()), [])

    def test_first_full_install_failure_needs_full_retry_even_when_host_files_match(self):
        invitation, digest, _ = self.invitation()
        self.fail_configure = True
        with self.assertRaisesRegex(ValueError, "the host configuration failed with exit status 1; correct the cause above"):
            self.install(invitation, digest)
        # The host service reports no invitation of an incomplete installation.
        record = self.host_config.parent / "invitation.json"
        self.assertIs(json.loads(record.read_text())["complete"], False)
        self.fail_configure = False
        self.install(invitation, digest)
        self.assertFalse(self.configured[-1][0])
        self.assertEqual(json.loads(record.read_text()), dict(sha256=digest, generation=1, peer_revision=3, complete=True))

    def test_failed_same_image_full_update_keeps_the_new_generation_incomplete(self):
        first, digest, _ = self.invitation()
        self.install(first, digest)
        self.save_host_files(self.configured[-1][1])
        update, update_digest, _ = self.invitation(generation=2)
        self.fail_configure = True
        with self.assertRaisesRegex(ValueError, "host configuration failed"):
            self.install(update, update_digest, full=True)
        # The owner's full installation gives the build user an empty software folder.
        self.assertEqual([argv[-1] for argv in self.calls if argv[0] == "python3" and argv[1].endswith("/host/configure.py")][-1],
                         "--wipe-software")
        # The record keeps the new generation; the machine holds no complete installation now.
        record = self.host_config.parent / "invitation.json"
        partial = json.loads(record.read_text())
        self.assertEqual((partial["generation"], partial["complete"]), (2, False))
        self.fail_configure = False
        with self.assertRaisesRegex(ValueError, "older"):
            self.install(first, digest)
        self.install(update, update_digest)
        self.assertFalse(self.configured[-1][0])
        self.assertIs(json.loads(record.read_text())["complete"], True)

    def test_a_refused_configuration_keeps_the_installed_invitation(self):
        first, digest, _ = self.invitation()
        self.install(first, digest)
        self.save_host_files(self.configured[-1][1])
        record = self.host_config.parent / "invitation.json"
        before = record.read_bytes()
        update, update_digest, _ = self.invitation(generation=2)
        # Configure refuses in its checks, for example because a build runs: it changes nothing.
        self.fail_configure = "refused"
        with self.assertRaisesRegex(ValueError, "host configuration failed with exit status 3"):
            self.install(update, update_digest, full=True)
        self.assertEqual(record.read_bytes(), before)
        self.assertEqual(oct(record.stat().st_mode & 0o777), "0o644")
        self.fail_configure = False
        self.assertEqual(self.install(update, update_digest)["generation"], 2)

    def test_large_invitation_checks_every_peer(self):
        peers = [dict(name="worker-%d" % i, public_key="%043d=" % i, overlay_ipv4="10.79.0.%d" % i,
                      endpoint_ipv4="198.51.100.%d" % i) for i in range(101, 227)]
        invitation, _, _ = self.invitation(extra_peers=peers)
        self.assertEqual(len(invitation["peers"]), 128)
        with self.assertRaisesRegex(ValueError, "duplicate peer"):
            self.invitation(extra_peers=peers + [peers[-1]])
        with self.assertRaisesRegex(ValueError, "peers must list"):
            owner_workers.validate_invitation(dict(invitation, peers=[]))

    def test_a_software_only_change_of_the_tools_keeps_a_peers_only_install(self):
        first, digest, _ = self.invitation()
        self.install(first, digest)
        self.save_host_files(self.configured[-1][1])
        peer = dict(name="worker-b", public_key="B" * 43 + "=", overlay_ipv4="10.79.0.30", endpoint_ipv4="198.51.100.30")
        # The new tools differ only in files that the build user or the control node runs.
        for name in ("launch.py", "software.py", "toolchain_fetch.py", "runtime_fetch.py", "control_install.py"):
            (self.deployment / name).write_text("# the installed copy of an earlier release\n")
        later, later_digest, _ = self.invitation(4, [peer], generation=2)
        self.install(later, later_digest)
        self.assertTrue(self.configured[-1][0])
        # A changed root file needs the full installation.
        (self.deployment / "configure.py").write_text("# an earlier root program\n")
        again, again_digest, _ = self.invitation(5, [peer], generation=3)
        self.install(again, again_digest)
        self.assertFalse(self.configured[-1][0])

    def test_repeated_install_updates_only_peers_and_refuses_an_older_invitation(self):
        first, digest, _ = self.invitation()
        self.install(first, digest)
        _, files = self.configured[-1]
        # The machine now holds the installation of the first invitation.
        self.save_host_files(files)
        peer = dict(name="worker-b", public_key="B" * 43 + "=", overlay_ipv4="10.79.0.30", endpoint_ipv4="198.51.100.30")
        later, later_digest, _ = self.invitation(4, [peer], generation=3)
        self.install(later, later_digest)
        peers_only, files = self.configured[-1]
        self.assertTrue(peers_only)
        self.assertIn("Endpoint = 198.51.100.30:51820", files["wireguard.conf"].decode())
        self.install(later, later_digest)
        self.assertTrue(self.configured[-1][0])
        self.assertEqual(json.loads((self.host_config.parent / "invitation.json").read_text())["generation"], 3)
        # An earlier export cannot roll the machine back: neither an earlier peer revision nor
        # an earlier generation of the same revision (for example one with an earlier release).
        same_revision, same_revision_digest, _ = self.invitation(4, [peer], generation=2)
        for value, value_digest in ((first, digest), (same_revision, same_revision_digest)):
            self.calls.clear()
            with self.assertRaisesRegex(ValueError, "older"):
                self.install(value, value_digest)
            self.assertEqual(self.steps(), [])

    def test_a_peer_update_replaces_the_trust_file(self):
        first, digest, _ = self.invitation()
        self.install(first, digest)
        self.save_host_files(self.configured[-1][1])
        # A new head, a head that left and a new certificate of a caller: a peer update installs the new trust file.
        callers = dict(self.callers, **{"head-2/host": ("head", identity_fixture.certificate("host", "head-2"))})
        del callers["head/host"]
        callers["control/controller"] = ("controller", identity_fixture.certificate("controller", "control"))
        later, later_digest, _ = self.invitation(4, generation=2, callers=callers)
        report = self.install(later, later_digest)
        peers_only, files = self.configured[-1]
        self.assertTrue(peers_only)
        self.assertEqual(json.loads(files["trust.json"]), later["trust"])
        self.assertEqual(report, dict(sha256=later_digest, generation=2, peer_revision=4))

    def test_a_failed_step_prints_one_line_without_a_traceback(self):
        # configure.py names its cause on one line. The owner's command then names the step and the
        # next action (test_first_full_install_failure_needs_full_retry_even_when_host_files_match).
        result = subprocess.run([sys.executable, str(ROOT / "host/configure.py"), str(self.root / "none"), "--peers-only"],
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(len(result.stderr.splitlines()), 1, result.stderr)
        self.assertTrue(result.stderr.startswith("configure: "), result.stderr)

    def test_remove_takes_away_the_installation_and_repeats_after_a_failure(self):
        root = self.root / "machine"
        files = ["etc/systemd/system/cuenca-host.service", "etc/systemd/system/cuenca-attempts.path",
                 "etc/systemd/system/cuenca-attempt@.service", "etc/systemd/system/cuenca-attempt@.service.d/deadline.conf",
                 "etc/systemd/system/cuenca-data.service", "etc/systemd/system/cuenca.slice",
                 "opt/cuenca/deployment/host/configure.py", "opt/cuenca/software/pin.json", "etc/cuenca/config.json",
                 "etc/cuenca-worker/request.json", "etc/wireguard/cuenca.conf", "etc/wireguard/cuenca.key",
                 "etc/apparmor.d/cuenca-bubblewrap", "var/lib/cuenca-data.img", "var/lib/cuenca/.keep",
                 "etc/wireguard/other.conf", "etc/systemd/system/ssh.service"]
        for name in files:
            (root / name).parent.mkdir(parents=True, exist_ok=True)
            (root / name).write_text("x")
        # The machine's state: what each query finds, and what each command removes or stops.
        state = {"link": True, "table": True, "mount": True, "user": True, "group": True, "processes": True}
        queries = {("ip", "link", "show", "cuenca"): "link", ("nft", "list", "table", "inet", "cuenca"): "table",
                   ("findmnt", "--mountpoint", "/var/lib/cuenca"): "mount", ("getent", "passwd", "cuenca-runtime"): "user",
                   ("getent", "group", "cuenca-runtime"): "group"}
        effects = {("ip", "link", "delete", "cuenca"): ["link"], ("nft", "delete", "table", "inet", "cuenca"): ["table"],
                   ("umount", "--detach-loop", "/var/lib/cuenca"): ["mount"], ("userdel", "cuenca-runtime"): ["user", "group"]}
        failing = {("userdel", "cuenca-runtime")}

        def machine(argv, **kwargs):
            argv = tuple(argv)
            if argv[:2] == ("systemctl", "stop") and "cuenca.slice" in argv:
                state["processes"] = False
            if argv in failing:
                raise subprocess.CalledProcessError(8, list(argv))
            for item in effects.get(argv, []):
                state[item] = False
            code = 0 if state.get(queries.get(argv), True) else 1
            if code and kwargs.get("check"):
                raise subprocess.CalledProcessError(code, list(argv))
            return subprocess.CompletedProcess(list(argv), code)

        def left():
            return sorted(str(path.relative_to(root)) for path in root.rglob("*") if path.is_file())
        # A process of the build user holds the account: the first run stops there.
        with self.assertRaises(subprocess.CalledProcessError):
            worker.remove(root, machine)
        self.assertFalse(state["link"] or state["table"] or state["mount"])
        self.assertIn("etc/cuenca-worker/request.json", left())
        # The next run stops the processes again, also without unit files, and completes.
        failing.clear()
        state["processes"] = True
        self.assertTrue(worker.remove(root, machine))
        self.assertFalse(any(state.values()))
        self.assertEqual(left(), ["etc/systemd/system/ssh.service", "etc/wireguard/other.conf"])
        self.assertEqual(worker.remove(root, machine), [])
        # A machine without the owner's folder keeps its files; a control node is refused.
        (root / "etc/cuenca/config.json").parent.mkdir(parents=True)
        (root / "etc/cuenca/config.json").write_text("x")
        self.assertEqual(worker.remove(root, machine), [])
        self.assertIn("etc/cuenca/config.json", left())
        (root / "etc/cuenca-worker").mkdir()
        (root / "etc/cuenca-control").mkdir()
        (root / "etc/cuenca-control/install.json").write_text("{}")
        with self.assertRaisesRegex(ValueError, "control node"):
            worker.remove(root, machine)
        self.assertIn("etc/cuenca/config.json", left())

    def test_the_key_covers_every_program_that_root_runs(self):
        import configure
        import native_executor
        host = ROOT / "host"
        # Root runs the units without User=, the privileged ExecStartPre=+ lines, the installer and the prerequisites.
        texts = [path.read_text() for path in (host / "systemd").iterdir() if path.is_file() and "User=" not in path.read_text()]
        node = dict(overlay_ipv4="10.79.0.20", slots=8, max_workers=2, cpus=8, memory_mb=16384, attempt_memory_mb=8192,
                    attempt_head_worker_slots=0)
        texts += [line for mode in ("host", "attempt") for line in native_executor.unit(node, mode).splitlines()
                  if line.startswith("ExecStartPre=+")]
        texts.append(" ".join(configure.profile_sync_command("http://10.0.0.1:8080")))
        programs = set(re.findall(r"/opt/cuenca/deployment/host/(\w+\.py)", "\n".join(texts))) | {"configure.py", "prerequisites.py"}
        self.assertTrue({"precheck.py", "attempts.py", "data_balance.py", "profile_sync.py"} <= programs)
        self.assertLessEqual(programs, set(owner_workers.root_files()))
        with tempfile.TemporaryDirectory() as temp:
            shutil.copytree(host, temp, dirs_exist_ok=True)
            (Path(temp) / "precheck.py").unlink()
            with self.assertRaisesRegex(ValueError, "lacks the root programs precheck.py"):
                owner_workers.root_files(Path(temp))

    def test_changed_publisher_policy_selects_normal_install_without_full(self):
        invitation, _, _ = self.invitation()
        invitation["host"].update(native_cache_outbox=True, native_cache_publisher=True)
        invitation["publisher"] = dict(version=1, destinations=[dict(endpoint="https://objects.example.org", bucket="cache-one")],
                                       instance_id=self.request["instance_id"])
        def install(value):
            value = owner_workers.validate_invitation(value)
            return self.install(value, hashlib.sha256(json.dumps(value).encode()).hexdigest())
        install(invitation)
        self.save_host_files(self.configured[-1][1])
        install(invitation)
        self.assertTrue(self.configured[-1][0])
        invitation["publisher"]["destinations"][0]["bucket"] = "cache-two"
        invitation["generation"] += 1
        install(invitation)
        self.assertFalse(self.configured[-1][0])
        self.assertEqual(json.loads(self.configured[-1][1]["cache-publisher.json"])["destinations"][0]["bucket"], "cache-two")

    def test_request_checks_the_machine_and_wireguard_tools_before_it_makes_a_key(self):
        def missing(argv, **kwargs):
            if argv[0] == "wg":
                raise FileNotFoundError(argv[0])
            return self.machine(argv, **kwargs)

        def small_disk(argv, **kwargs):
            # The installation's prerequisite check refuses the disk with one line.
            if "--check" in argv:
                return subprocess.CompletedProcess(argv, 1, "", "host preparation: data image /var/lib/cuenca-data.img "
                                                   "(200 GiB) leaves 10.0 GiB free on /var/lib; set data_gib to 178 or less\n")
            return self.machine(argv, **kwargs)
        for runner, message in ((small_disk, "^host preparation: .*set data_gib to 178 or less$"), (missing, "wireguard-tools")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                worker.make_request(dict(name="owner-y", public_ipv4="203.0.113.61", cpus=8, memory_mb=16384, slots=6,
                                         data_gib=200), local=self.root / "other-local", key=self.root / "other/cuenca.key",
                                    host_config=self.host_config, runner=runner, architecture="amd64")
            self.assertFalse((self.root / "other").exists())
            self.assertFalse((self.root / "other-local").exists())

    def test_public_output_replaces_a_link_instead_of_following_it(self):
        target = self.root / "target"
        target.write_text("keep")
        target.chmod(0o600)
        link = self.root / "request.json"
        link.symlink_to(target)
        worker.write_public(link, dict(ready=True))
        self.assertEqual((target.read_text(), oct(target.stat().st_mode & 0o777)), ("keep", "0o600"))
        self.assertFalse(link.is_symlink())
        self.assertEqual(json.loads(link.read_text()), dict(ready=True))
        self.assertEqual(oct(link.stat().st_mode & 0o777), "0o644")

    def test_wrong_identity_key_capacity_or_release_changes_nothing(self):
        invitation, digest, _ = self.invitation()
        other_manifest = self.root / "other-release.json"
        other_manifest.write_text(json.dumps(dict(schema=1, version="2026.11.1",
                                                  runtime=dict(RELEASE, image="sha256:" + "c" * 64))))
        cases = []
        other = copy.deepcopy(invitation)
        other["instance_id"] = other["host"]["instance_id"] = uuid(99)
        cases.append((other, {}, "another machine"))
        cases.append((self.invitation(slots=4)[0], {}, "slots differs"))
        pinned = copy.deepcopy(invitation)
        pinned["tools"]["manifest_sha256"] = "0" * 64
        cases.append((pinned, {}, "not the pinned release"))
        runtime = copy.deepcopy(invitation)
        runtime["tools"]["manifest_sha256"] = hashlib.sha256(other_manifest.read_bytes()).hexdigest()
        cases.append((runtime, dict(tools_manifest=other_manifest), "runtime differ"))
        # The invitation gives another certificate as this machine's own.
        other_identity = self.invitation()[0]
        other_identity["trust"] = [dict(entry, certificate=identity_fixture.certificate("host", "owner-x"))
                                   if entry["role"] == "admin" else entry for entry in other_identity["trust"]]
        cases.append((other_identity, {}, "another machine or request"))
        for value, options, message in cases:
            self.calls.clear()
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                self.install(value, digest, **options)
            self.assertEqual(self.steps(), [])
        self.public_key = "Z" * 43 + "="
        with self.assertRaisesRegex(ValueError, "WireGuard key differs"):
            self.install(invitation, digest)
        self.public_key = "O" * 43 + "="
        self.host_config.write_text(json.dumps(dict(instance_id=uuid(98))))
        with self.assertRaisesRegex(ValueError, "another Cuenca installation"):
            self.install(invitation, digest)
        self.assertEqual(self.steps(), [])

    def test_invitation_transport_is_https_pinned_and_bounded(self):
        invitation, digest, data = self.invitation()
        url = "https://bucket.example.org/invitations/owner-x.json?X-Amz-Signature=secret-signature"

        def connection(status, body, failure=None):
            seen = {}

            class Response:
                def __init__(self):
                    self.status = status

                def read(self, size):
                    return body[:size]

            class Connection:
                def __init__(self, host, port, timeout):
                    seen.update(host=host, port=port)

                def request(self, method, path, headers):
                    if failure:
                        raise failure
                    seen.update(method=method, path=path)

                def getresponse(self):
                    return Response()

                def close(self):
                    pass
            return Connection, seen
        factory, seen = connection(200, data)
        self.assertEqual(worker.read_invitation(url=url, sha256=digest, connection=factory), invitation)
        self.assertEqual(seen["path"], "/invitations/owner-x.json?X-Amz-Signature=secret-signature")
        for factory, message in ((connection(302, b"")[0], "status 302"),
                                 (connection(200, b"x" * (owner_workers.MAX_DOCUMENT + 1))[0], "size bound"),
                                 (connection(200, b"", OSError("connect " + url))[0], "download failed"),
                                 (connection(200, data[:-1] + b" ")[0], "differs from --sha256")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message) as raised:
                worker.read_invitation(url=url, sha256=digest, connection=factory)
            self.assertNotIn("secret-signature", str(raised.exception))
        for bad in ("http://bucket.example.org/i.json", "https://user:secret-signature@bucket.example.org/i.json"):
            with self.assertRaisesRegex(ValueError, "HTTPS") as raised:
                worker.read_invitation(url=bad, sha256=digest, connection=connection(200, data)[0])
            self.assertNotIn("secret-signature", str(raised.exception))
        path = self.root / "invitation.json"
        path.write_bytes(data)
        self.assertEqual(worker.read_invitation(path, sha256=digest), invitation)
        for arguments, message in ((dict(sha256=digest), "invitation file or"),
                                   (dict(path=path, url=url, sha256=digest), "invitation file or"),
                                   (dict(path=path, sha256="abc"), "SHA-256")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                worker.read_invitation(**arguments)

    def test_owner_accepts_automatic_updates_explicitly(self):
        args = ["install", "--invitation", "invitation.json", "--sha256", "a" * 64, "--ssh-cidr", "192.0.2.7/32"]
        with patch.object(worker.os, "geteuid", return_value=0), \
                patch.object(worker, "read_invitation", return_value={"topology": {}}), \
                patch.object(worker, "install", return_value=dict(generation=1, peer_revision=1)) as install:
            with self.assertRaisesRegex(ValueError, "--auto-peers"):
                worker.main(args)
            install.assert_not_called()
            worker.main([*args, "--auto-peers"])
            install.assert_called_once()

    def test_tools_command_dispatches_the_owner_installer(self):
        sys.path.insert(0, str(ROOT.parent / "python"))
        from cuenca import cli
        with patch("sys.argv", ["cuenca", "worker", "--help"]), patch.object(cli.subprocess, "call", return_value=0) as call:
            self.assertEqual(cli.main(), 0)
        self.assertEqual(call.call_args.args[0][1:], ["-B", str(ROOT / "scripts/worker.py"), "--help"])


if __name__ == "__main__":
    unittest.main()
