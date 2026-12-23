"""The static cluster installs existing hosts with the shared installer and no provider."""
import copy
import datetime
from concurrent.futures import ThreadPoolExecutor
import hashlib
import io
from contextlib import redirect_stderr
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "scripts"))
import cluster  # noqa: E402
import cluster_install  # noqa: E402
import identity_fixture  # noqa: E402
import servicetls  # noqa: E402

KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
# A release record names no toolchains: they come from the deployment (toolchains.json).
# Every host downloads the root filesystem archive of the runtime (host/software.py).
RELEASE = dict(image="sha256:" + "a" * 64, architecture="amd64", archive_sha256="b" * 64,
               rootfs_url="https://releases.example.org/cuenca/rootfs.tar.zst", rootfs_sha256="e" * 64, rootfs_bytes=987654321)


def uuid(number):
    return "00000000-0000-4000-8000-%012d" % number


# The files of a cluster directory: the controller's limits, the typed project policy and the cache service.
CONTROLLER = dict(reserve_bytes=2147483648, request_retention_seconds=604800, cache_publication_wait_seconds=900,
                  max_unpublished_attempts=4)
POLICY = dict(version=1, projects={"example": dict(repository="https://github.com/example-owner/example-repository",
                                                    package_dir=".", prepare="locked",
                                                    cache=dict(revision_maps=True, platform_independent=True),
                                                    build=dict(deadline_seconds=3600, remote_workers=2, worker_slots=0,
                                                               runtime_logs="failures"))},
              access=dict(principals={"ci": dict(projects=["example"], priority=1, patches=False)}))
CACHE_SERVICE = dict(listen="10.79.0.9:8096", allow_cidr="10.79.0.0/24",
                     stores={"private": dict(endpoint="https://" + "a" * 32 + ".r2.cloudflarestorage.com",
                                             bucket="example-cache", credentials_file="/config/credentials.json")},
                     build_records_store="private",
                     projects={"example": dict(store="private", scope="example-owner/example-repository", revision_maps=True,
                                               platform_independent=True)})
READER = ('[[cache.service]]\nname = "cuenca"\nkind = "s3"\nartifactEndpoint = "http://10.79.0.9:8096/artifacts"\n'
          'revisionEndpoint = "http://10.79.0.9:8096/revisions"\n')


# The disk report of the prerequisite check (prerequisites.check_disk).
DISK = dict(path="/var/lib", free_gib=300.0, to_reserve_gib=0.0, free_after_gib=300.0, margin_gib=32.0)


def document(**changes):
    def node(role, number, **extra):
        value = dict(role=role, instance_id=uuid(number), public_ipv4="198.51.100.%d" % number,
                     overlay_ipv4="10.79.0.%d" % number, ssh_host_key=KEY, ssh_port=22, cpus=8, memory_mb=16384,
                     slots=8, data_gib=200, max_workers=1, max_running_attempts=0, attempt_head_worker_slots=0)
        value.update(extra)
        return value
    control = dict(role="control", instance_id=uuid(9), public_ipv4="198.51.100.9",
                   overlay_ipv4="10.79.0.9", ssh_host_key=KEY, ssh_port=22)
    value = dict(version=1, name="example", operator_cidrs=["203.0.113.7/32"], execution=dict(min_free_bytes=10 * 1024**3),
                 nodes={"control": control,
                        "head": node("worker", 10, max_running_attempts=1,
                                     preparation=dict(max_preparations=1)),
                        "worker-a": node("worker", 20, private_ipv4="10.0.0.20", private_network="rack-1"),
                        "worker-b": node("worker", 30, private_ipv4="10.0.0.30", private_network="rack-1"),
                        "external-c": node("worker", 40, ssh_port=2222)})
    value.update(changes)
    return value


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


def write_profile(deployment, project, scope, environment=CACHE_KEY):
    directory = deployment / "native-cache-profiles" / project
    directory.mkdir(parents=True, exist_ok=True)
    (directory / "config.toml").write_text(READER)
    write_json(directory / "profile.json", dict(config="config.toml",
                                                config_sha256=hashlib.sha256(READER.encode()).hexdigest(), scope=scope,
                                                mappings=[], mathlib_cache_directory="/state/artifact-cache/mathlib-" + project))


MANIFEST_URL = "https://releases.example.org/cuenca/manifest.json"


def write_manifest(release_dir):
    """Write the manifest of the release directory's release.json, as a tools release has it; give its bytes."""
    record = json.loads((Path(release_dir) / "release.json").read_text())
    runtime = {key: value for key, value in record.items() if key != "control"}
    manifest = dict(schema=1, version="2026.12.1", runtime=runtime,
                    artifacts={"control": record["control"]} if "control" in record else {})
    (Path(release_dir) / "manifest.json").write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
    return (Path(release_dir) / "manifest.json").read_bytes()


def pin(deployment, release_dir):
    """Write the manifest of the release directory and pin it in the cluster directory's release.json."""
    data = write_manifest(release_dir)
    write_json(deployment / "release.json", dict(version=1, manifest_url=MANIFEST_URL,
                                                 manifest_sha256=hashlib.sha256(data).hexdigest()))


def write_deployment(directory, release_dir, cluster=None, policy=POLICY, controller=CONTROLLER, cache_service=CACHE_SERVICE,
                     secrets=("bucket-credentials.json",)):
    """A complete cluster directory that pins the release directory."""
    directory.mkdir(parents=True, exist_ok=True)
    write_json(directory / "cluster.json", cluster or document())
    write_json(directory / "toolchains.json", SET)
    write_json(directory / "policy.json", policy)
    write_json(directory / "controller.json", controller)
    write_json(directory / "cache-service.json", cache_service)
    for project, entry in cache_service["projects"].items():
        write_profile(directory, project, entry["scope"])
    write_json(directory / "secrets.json", dict(version=1, secrets=list(secrets)))
    pin(directory, release_dir)
    return directory


def git(directory, *args):
    """Run git in a test repository without the user's configuration."""
    env = dict(os.environ, GIT_AUTHOR_NAME="Operator", GIT_AUTHOR_EMAIL="operator@example.org",
               GIT_COMMITTER_NAME="Operator", GIT_COMMITTER_EMAIL="operator@example.org",
               GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
    return subprocess.run(["git", "-C", str(directory), *args], check=True, capture_output=True, text=True, env=env).stdout.strip()


def write_release(directory):
    """The release directory with the control artifact that the control node installs; gives release.json."""
    directory.mkdir(exist_ok=True)
    artifact = directory / cluster_install.CONTROL_ARTIFACT
    artifact.write_bytes(b"control artifact")
    release = dict(RELEASE, control=dict(url="https://releases.example.org/control.tar.gz",
                                         sha256=cluster_install.digest(artifact), bytes=artifact.stat().st_size))
    (directory / "release.json").write_text(json.dumps(release))
    write_manifest(directory)
    return release


class Hosts:
    """Answers the installer's SSH commands like prepared Debian hosts, and records them."""

    def __init__(self, inventory):
        self.names = {node["public_ipv4"]: name for name, node in inventory.items()}
        self.calls, self.installs, self.payloads = [], [], {}
        self.down, self.foreign = set(), set()
        self.control_receipt = dict(cache="active")
        # Installations that fail: name -> (exit status, stderr of the installer), or an exception.
        self.fail = {}
        # Machines whose catalog check refuses the staged installation.
        self.catalog_refused = set()
        # The certificate of each machine's identity, which the identity script prints.
        self.certificates = {}

    def ssh(self, node, argv, **kwargs):
        name = self.names[node["public_ipv4"]]
        self.calls.append((name, argv))
        if argv[:2] == ["python3", "-c"] and argv[2] == cluster_install.IDENTITY_PROBE:
            if name in self.down:
                raise subprocess.CalledProcessError(255, argv)
            if name in self.foreign:
                raise subprocess.CalledProcessError(1, argv)
        if argv[:3] == ["docker", "image", "inspect"]:
            return subprocess.CompletedProcess(argv, 0, json.dumps([dict(Id=RELEASE["image"], Architecture="amd64")]))
        if argv[:2] == ["sh", "-c"] and "wg pubkey" in argv[2]:
            return subprocess.CompletedProcess(argv, 0, (name[:1].upper() * 43) + "=\n")
        if argv[:2] == ["sh", "-c"] and "openssl genpkey" in argv[2]:
            service = "host" if str(cluster_install.servicetls.HOST_IDENTITY) in argv[2] else argv[2].split("subjectAltName=DNS:")[1].split(".")[0]
            pem = self.certificates.setdefault((name, service), identity_fixture.certificate(service, name))
            return subprocess.CompletedProcess(argv, 0, pem)
        if argv[0] == "mktemp":
            return subprocess.CompletedProcess(argv, 0, "/var/tmp/cuenca-install." + name + "\n")
        if argv[0] == "python3" and str(argv[1]).endswith(("/host/configure.py", "/host/control_install.py")) and name in self.fail:
            if isinstance(self.fail[name], BaseException):
                raise self.fail[name]
            raise subprocess.CalledProcessError(self.fail[name][0], ["ssh", "-T", "root@" + node["public_ipv4"], *argv], "", self.fail[name][1])
        if argv[0] == "python3" and str(argv[1]).endswith("/host/native_cache_config.py") and name in self.catalog_refused:
            raise subprocess.CalledProcessError(1, argv, "", "native_cache_config.py: installed native cache profile of rh: refused")
        if argv[0] == "python3" and argv[1].endswith("/host/configure.py"):
            self.installs.append((name, "--peers-only" in argv))
        if argv[0] == "python3" and argv[1].endswith("/host/control_install.py"):
            self.installs.append((name, "control"))
            return subprocess.CompletedProcess(argv, 0, json.dumps(self.control_receipt))
        if argv[:2] == ["python3", "-c"] and "--check" in argv:
            disk = dict(path="/var/lib/cuenca-control", free_bytes=10 << 30, total_bytes=40 << 30) if name == "control" else DISK
            return subprocess.CompletedProcess(argv, 0, json.dumps(dict(missing_packages=[], ready=True, disk=disk)))
        if argv[:2] == ["python3", "-c"] and argv[3:] == ["--remote", "inspect"]:
            # The cache service is not initialized: an apply leaves it pending.
            return subprocess.CompletedProcess(argv, 0, '{"config": null}')
        return subprocess.CompletedProcess(argv, 0, "")

    def transfers(self, ops, node, seconds):
        hosts = self

        class Upload:
            def upload(self, source, destination):
                if Path(source).name == "install.tar":
                    with tarfile.open(source) as archive:
                        hosts.payloads[hosts.names[node["public_ipv4"]]] = {
                            member.name: archive.extractfile(member).read()
                            for member in archive.getmembers() if member.isfile() and not member.name.startswith("host/")}
        return Upload()

    def commands(self, name):
        return [argv for host, argv in self.calls if host == name]


class StaticClusterTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.release = write_release(self.root / "release")
        self.deployment = write_deployment(self.root / "deployment", self.root / "release")
        self.path = self.deployment / "cluster.json"
        self.controller = self.deployment / "controller.json"
        self.policy = self.deployment / "policy.json"
        # Most tests change the cluster directory between applies; the Git tests commit it.
        self.cluster = cluster.StaticCluster(self.deployment, self.root / "state", allow_dirty=True)
        self.runtime = cluster_install.runtime_record(cluster_install.load_release(self.root / "release", self.cluster.deployment)[0])
        self.hosts = Hosts(self.cluster.inventory())
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        self.enterContext(patch("sys.stdout", io.StringIO()))
        self.enterContext(patch("sys.stderr", io.StringIO()))

    def write(self, value):
        self.path.write_text(json.dumps(value))

    def write_release(self, release):
        """Write the release directory's record and pin it."""
        (self.root / "release/release.json").write_text(json.dumps(release))
        pin(self.deployment, self.root / "release")

    def apply(self, **kwargs):
        return cluster.apply(self.cluster, self.root / "release", **kwargs)

    def test_apply_published_release_loads_deployment_toolchains(self):
        # The fields emitted by runtime/build.py, published by release/publish.py,
        # then materialized with artifacts.control by Deployment.write_release.
        release = dict(self.release, schema=2, cuenca_revision="c" * 40,
                       **json.loads((ROOT / "runtime/sources.json").read_text()),
                       archive_file="runtime.tar.gz", archive_bytes=123456789,
                       archive_url="https://releases.example.org/cuenca/runtime.tar.gz",
                       executor_check=dict(names=["cuenca-host"], directories=["/opt/cuenca"],
                                           programs=["cuenca-host"]))
        self.write_release(release)
        self.assertFalse({"toolchains", "toolchain_set"} & set(release))
        result = self.apply(full=True)
        self.assertEqual(result["installed"], sorted(self.cluster.inventory()))
        installed = cluster_install.deployed_release(self.cluster.state)
        self.assertEqual(installed, dict(cluster_install.runtime_record(release), toolchains=TABLE, toolchain_set=SET))
        controller = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.assertEqual(controller["toolchains"], TABLE)
        # The controller calls the cache service's export API where the cache service listens (publisher_fleet.inventory_config):
        # its own loopback port, not the dashboard's default 8098.
        import publisher_fleet
        self.assertEqual(controller["cache_service"]["url"], "https://127.0.0.1:8101")
        controls = {name: node for name, node in self.cluster.inventory().items() if node["role"] == "control"}
        cache = publisher_fleet.inventory_config(CACHE_SERVICE, controls, cluster_install.control_name(controls), installed,
                                                 cluster_install.load_certificates(self.cluster.state))
        self.assertEqual(controller["cache_service"]["url"], "https://" + cache["export_listen"])
        # The host configuration names no release; the update pin of the payload and of the controller does.
        host = json.loads(self.hosts.payloads["head"]["config.json"])
        self.assertFalse({"image", "toolchains", "toolchain_set"} & set(host))
        import software
        pin = software.make_pin(dict(url=release["rootfs_url"], sha256=release["rootfs_sha256"], bytes=release["rootfs_bytes"]), SET)
        for name in ("head", "worker-a"):
            self.assertEqual(json.loads(self.hosts.payloads[name]["update-pin.json"]), pin)
        self.assertEqual(controller["update_pin"], pin)
        self.hosts.installs.clear()
        self.apply()
        self.assertTrue(all(mode is True for name, mode in self.hosts.installs if name != "control"))
        self.assertEqual(json.loads((self.root / "release/release.json").read_text()), release)

    def test_static_inventory_is_normalized_with_explicit_roles(self):
        nodes = self.cluster.inventory()
        self.assertEqual(sorted(nodes), ["control", "external-c", "head", "worker-a", "worker-b"])
        self.assertEqual(self.cluster.state, (self.root / "state/example").resolve())
        head, worker = nodes["head"], nodes["worker-a"]
        self.assertEqual((head["role"], head["max_running_attempts"]), ("worker", 1))
        self.assertEqual((worker["max_running_attempts"], worker["attempt_head_worker_slots"]), (0, 0))
        for name, node in nodes.items():
            if name == "control":
                continue
            self.assertNotIn("manifest_schema", node)
            self.assertEqual(node["operator_cidrs"], ["203.0.113.7/32"])
            self.assertNotIn("provider", node)
            self.assertNotIn("id", node)
        self.assertEqual(nodes["external-c"]["ssh_port"], 2222)

    def control_document(self):
        """The cluster document with its build head named "build"."""
        value = document()
        value["nodes"]["build"] = value["nodes"].pop("head")
        return value

    def test_each_build_machine_trusts_its_own_certificate_the_heads_and_the_control_services(self):
        value = document()
        value["nodes"]["head-2"] = dict(value["nodes"]["head"], instance_id=uuid(50), public_ipv4="198.51.100.50",
                                        overlay_ipv4="10.79.0.50")
        self.write(value)
        inventory = self.cluster.inventory()
        certificates = identity_fixture.machines(["head", "head-2", "worker-a", "worker-b", "external-c"])

        def roles(name):
            return [(entry["name"], entry["role"]) for entry in cluster_install.host_trust(name, inventory, certificates)]
        control = [("control/controller", "controller"), ("control/cache", "cache"), ("control/observer", "observer")]
        self.assertEqual(sorted(roles("worker-a")), sorted(control + [("head/host", "head"), ("head-2/host", "head"),
                                                                       ("worker-a/host", "admin")]))
        # A head trusts the other head, not itself, as head.
        self.assertEqual(sorted(roles("head")), sorted(control + [("head-2/host", "head"), ("head/host", "admin")]))
        own = cluster_install.host_trust("worker-b", inventory, certificates)
        self.assertEqual([e["certificate"] for e in own if e["role"] == "admin"], [certificates["worker-b"]["host"]])
        self.assertEqual({e["name"]: e["certificate"] for e in own if e["role"] in ("controller", "cache", "observer")},
                         {"control/" + service: pem for service, pem in certificates["control"].items()})
        # Every certificate must be recorded.
        observer = certificates["control"].pop("observer")
        with self.assertRaisesRegex(ValueError, "observer on control"):
            roles("worker-a")
        certificates["control"]["observer"] = observer
        # Each head reaches every other build machine, not the control node.
        self.assertEqual(sorted(cluster_install.peer_access("head", inventory, certificates)),
                         ["external-c", "head-2", "worker-a", "worker-b"])
        del certificates["worker-b"]
        with self.assertRaisesRegex(ValueError, "worker-b"):
            cluster_install.host_trust("worker-b", inventory, certificates)

    def test_an_inspection_refuses_an_identity_without_a_certificate(self):
        self.hosts.certificates[("worker-a", "host")] = "openssl: an error\n"
        with self.assertRaisesRegex(ValueError, "the identity of worker-a in /etc/cuenca/identity: not exactly one PEM certificate"):
            self.apply()
        self.assertEqual(self.hosts.installs, [])

    def test_a_control_node_and_a_head_capable_worker(self):
        self.write(self.control_document())
        inventory = self.cluster.inventory()
        self.assertEqual(cluster_install.control_name(inventory), "control")
        self.assertEqual(cluster_install.head_names(inventory), ["build"])
        self.assertEqual(cluster_install.head_name(inventory), "build")
        # The control node has no build fields and no build defaults.
        self.assertFalse(set(cluster_install.BUILD_FIELDS) & set(inventory["control"]))
        # Only the build head holds its peers' host access, and never the control node's.
        certificates = identity_fixture.machines(["build", "external-c", "worker-a", "worker-b"])
        access = cluster_install.peer_access("build", inventory, certificates)
        self.assertEqual(sorted(access), ["external-c", "worker-a", "worker-b"])
        self.assertEqual(cluster_install.peer_access("worker-a", inventory, certificates), {})
        self.assertEqual(cluster_install.peer_access("control", inventory, certificates), {})
        # The controller's machines are the build machines.
        policy = json.loads(self.policy.read_text())
        config = cluster_install.controller_config(policy, {}, inventory, self.runtime, certificates)
        self.assertEqual([m["name"] for m in config["machines"]], ["build", "external-c", "worker-a", "worker-b"])
        # Only the head prepares sources and runs attempts, as the trust files say.
        self.assertEqual([m["name"] for m in config["machines"] if m["head"]], ["build"])

    def test_two_attempt_head_keeps_its_budgets_in_the_installation(self):
        value = document()
        value["nodes"]["head"].update(max_running_attempts=2, memory_mb=120000,
                                      attempt_memory_mb=55000, slots=32, cpus=32,
                                      attempt_head_worker_slots=16)
        self.write(value)
        inventory = self.cluster.inventory()
        head = inventory["head"]
        self.assertEqual(cluster_install.head_names(inventory), ["head"])
        self.assertLessEqual(head["attempt_memory_mb"] * head["max_running_attempts"], head["memory_mb"])
        self.assertEqual(head["attempt_head_worker_slots"] * head["max_running_attempts"], head["slots"])
        self.apply(full=True)
        config = json.loads(self.hosts.payloads["head"]["config.json"])
        self.assertEqual(config["max_running_attempts"], 2)
        self.assertEqual(config["attempt_memory_mb"], 55000)
        self.assertEqual(config["attempt_head_worker_slots"], 16)

    def test_control_node_and_head_capable_worker_rules(self):
        cases = {
            "unknown data_gib, slots": lambda v: v["nodes"]["control"].update(slots=2, data_gib=10),
            "one control node": lambda v: v["nodes"].update(other=dict(v["nodes"]["control"], instance_id=uuid(11),
                                                                    public_ipv4="198.51.100.11", overlay_ipv4="10.79.0.11")),
            "role must be control or worker": lambda v: v["nodes"]["build"].update(role="head"),
            "preparation block": lambda v: v["nodes"]["build"].pop("preparation"),
            "max_running_attempts": lambda v: v["nodes"]["build"].update(max_running_attempts=65),
        }
        for message, change in cases.items():
            with self.subTest(message=message):
                value = self.control_document()
                change(value)
                self.write(value)
                with self.assertRaisesRegex(ValueError, message):
                    self.cluster.inventory()

    def test_invalid_static_inventory_is_refused(self):
        def node_change(name, **values):
            value = document()
            value["nodes"][name].update(values)
            return value
        cases = {
            "version": document(version=2),
            "unknown top-level": dict(document(), provider="example"),
            "unknown top-level field": dict(document(), controller=CONTROLLER),
            "unknown": node_change("worker-a", id=42),
            "missing ssh_host_key": (lambda v: (v["nodes"]["worker-a"].pop("ssh_host_key"), v)[1])(document()),
            "preparation block": node_change("worker-a", max_running_attempts=1),
            "installation identity": node_change("worker-a", instance_id="provider:42"),
            "duplicate installation identity": node_change("worker-a", instance_id=uuid(30)),
            "ssh_host_key": node_change("worker-a", ssh_host_key="ssh-rsa AAAA"),
            "CPU budget": node_change("worker-a", slots=9),
            "data filesystem": node_change("worker-a", data_gib=1, min_free_bytes=2 * 1024**3),
            "worker-a: min_free_bytes .* below the free-space target": node_change("worker-a", data_gib=40, min_free_bytes=10 * 1024**3),
            "worker-a: unknown cache_maintenance": node_change("worker-a", cache_maintenance={"mathlib_high_bytes": 1}),
            "unknown execution field": document(execution=dict(source_format="git-recipe-v2")),
            "unknown cpus, memory_mb": node_change("control", cpus=4, memory_mb=8192),
            "private_network": node_change("external-c", private_ipv4="10.0.0.40"),
            "control or worker": node_change("worker-a", role="head"),
            "reachable unicast": node_change("external-c", public_ipv4="127.0.0.1"),
            "duplicate address": node_change("worker-b", private_ipv4="10.0.0.20"),
            "operator network": document(operator_cidrs=["0.0.0.0/0"]),
        }
        for message, value in cases.items():
            with self.subTest(message=message):
                self.write(value)
                with self.assertRaisesRegex(ValueError, message):
                    self.cluster.inventory()

    def test_private_endpoints_must_stay_outside_the_overlay(self):
        spec = document()
        for i, node in enumerate(spec["nodes"].values(), 1):
            node["public_ipv4"] = f"10.50.0.{i}"
        self.assertEqual(cluster.normalize(spec)["control"]["public_ipv4"], "10.50.0.1")
        spec["nodes"]["control"]["public_ipv4"] = spec["nodes"]["head"]["overlay_ipv4"]
        with self.assertRaisesRegex(ValueError, "overlay addresses overlap"):
            cluster.normalize(spec)

    def test_ssh_user_changes_only_the_login(self):
        original = self.cluster.inventory()["head"]
        spec = document()
        for invalid in ("", "-V", "a@b", "admin; id", "root\n", 5):
            spec["nodes"]["head"]["ssh_user"] = invalid
            with self.assertRaisesRegex(ValueError, "ssh_user"):
                cluster.normalize(spec)
        spec["nodes"]["head"]["ssh_user"] = "admin"
        self.write(spec)
        operator = cluster.StaticCluster(self.deployment, self.root / "state")
        node = operator.inventory()["head"]
        self.assertEqual(cluster_install.host_config(node), cluster_install.host_config(original))
        self.assertEqual(cluster_install.unchanged(node), cluster_install.unchanged(original))
        with patch.object(cluster_install, "run") as run:
            operator.ssh(node, ["printf", "%s", "$(false)"], input=b"stream")
        argv = run.call_args.args[0]
        self.assertIn("StrictHostKeyChecking=yes", argv)
        self.assertEqual(argv[-2], "admin@198.51.100.10")
        self.assertTrue(argv[-1].startswith("sudo -n -- "))
        self.assertTrue(argv[-1].endswith("printf %s '$(false)'"))
        self.assertEqual(run.call_args.kwargs["input"], b"stream")
        # Simulate sudo clearing the environment before executing the command.
        with patch.object(cluster_install, "run") as run:
            operator.ssh(node, ["printenv", "SSH_CONNECTION"])
        command = 'sudo() { shift 2; env -i "$@"; }\n' + run.call_args.args[0][-1]
        connection = "10.1.0.4 33560 10.1.0.5 22"
        self.assertEqual(subprocess.check_output(["sh", "-c", command], text=True,
                                                env=dict(os.environ, SSH_CONNECTION=connection)).strip(), connection)
        self.assertIn("198.51.100.10", cluster_install.describe(subprocess.CalledProcessError(1, argv)))

    def test_missing_operator_crypto_stops_check_and_apply_before_ssh(self):
        with patch.object(cluster_install.topology_sign, "openssl", side_effect=FileNotFoundError):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
            with self.assertRaisesRegex(ValueError, "ML-DSA-87"):
                cluster_install.check(self.cluster, self.root / "release")
            with self.assertRaisesRegex(ValueError, "ML-DSA-87"):
                self.apply()
        self.assertFalse(self.hosts.calls)

    def test_controller_reserve_applies_to_the_state_volume(self):
        def small_volume(node, argv, **kwargs):
            if node["role"] == "control" and "--check" in argv:
                return subprocess.CompletedProcess(argv, 0, json.dumps(dict(disk=dict(free_bytes=free, total_bytes=total))))
            return self.hosts.ssh(node, argv, **kwargs)

        self.cluster.ssh = small_volume
        for free, total in [(1, 40 << 30), (5 << 30, 6 << 30)]:
            with self.subTest(free=free, total=total), self.assertRaisesRegex(ValueError, "reserve_bytes"):
                self.apply()
        self.assertNotIn(("control", ["sh", "-c", cluster_install.STOP_CONTROLLER]), self.hosts.calls)
        self.assertFalse(self.hosts.installs)

    def test_recheck_prepared_head_before_stopping_intake(self):
        self.apply()
        self.hosts.calls.clear()
        def reject(node, argv, **kwargs):
            if node["public_ipv4"] == "198.51.100.10" and "--check" in argv:
                return subprocess.CompletedProcess(argv, 0, json.dumps(dict(
                    docker_driver_status=[["driver-type", "io.containerd.snapshotter.v1"]])))
            return self.hosts.ssh(node, argv, **kwargs)
        self.cluster.ssh = reject
        with self.assertRaisesRegex(ValueError, "classic Docker"):
            self.apply(full=True)
        self.assertNotIn(("control", ["sh", "-c", cluster_install.STOP_CONTROLLER]), self.hosts.calls)

    def test_ssh_uses_only_the_inventory_host_keys(self):
        nodes = self.cluster.inventory()
        pins = (self.cluster.state / "known_hosts").read_text().splitlines()
        self.assertIn("198.51.100.10 " + KEY, pins)
        self.assertIn("[198.51.100.40]:2222 " + KEY, pins)
        self.assertEqual(oct((self.cluster.state / "known_hosts").stat().st_mode & 0o777), "0o600")
        operator = cluster.StaticCluster(self.deployment, self.root / "state", identity="/keys/operator")
        with patch.object(cluster_install, "run") as run:
            operator.ssh(nodes["external-c"], ["printf", "%s", "$(false)"])
        argv = run.call_args.args[0]
        for option in ("StrictHostKeyChecking=yes", "GlobalKnownHostsFile=/dev/null", "HostKeyAlgorithms=ssh-ed25519",
                       "UserKnownHostsFile=" + str(operator.state / "known_hosts")):
            self.assertIn(option, argv)
        self.assertNotIn("StrictHostKeyChecking=accept-new", argv)
        self.assertEqual(argv[argv.index("-p") + 1], "2222")
        self.assertEqual(argv[argv.index("-i") + 1], "/keys/operator")
        self.assertEqual(argv[-2:], ["root@198.51.100.40", "printf %s '$(false)'"])

    def test_concurrent_inventory_reads_keep_complete_private_host_pins(self):
        with ThreadPoolExecutor(max_workers=8) as pool:
            inventories = list(pool.map(lambda _: self.cluster.inventory(), range(32)))
        path = self.cluster.state / "known_hosts"
        self.assertEqual(path.read_text(), cluster.known_hosts(inventories[0]))
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.assertTrue(all(value == inventories[0] for value in inventories))
        self.assertEqual(list(self.cluster.state.glob(".known_hosts-*")), [])

    def test_transport_uses_shared_private_networks_and_public_addresses_otherwise(self):
        nodes = self.cluster.inventory()
        keys = {name: name[:1].upper() * 43 + "=" for name in nodes}
        rack = cluster_install.wireguard("worker-a", nodes, keys)
        self.assertIn("Endpoint = 10.0.0.30:51820", rack)
        self.assertIn("Endpoint = 198.51.100.10:51820", rack)
        self.assertIn("Endpoint = 198.51.100.40:51820", rack)
        self.assertNotIn("10.0.0.30", cluster_install.wireguard("head", nodes, keys))
        rules = cluster_install.firewall(nodes["worker-a"], nodes)
        self.assertIn("ip saddr { 198.51.100.9, 198.51.100.10, 10.0.0.20, 10.0.0.30, 198.51.100.40 } udp dport 51820 accept", rules)
        self.assertIn("ip saddr { 203.0.113.7/32 } tcp dport 22 accept", rules)
        self.assertIn("tcp dport 2222 accept", cluster_install.firewall(nodes["external-c"], nodes))
        # The overlay reaches only the host service and the ports of the build workers, not SSH.
        self.assertIn('iifname "cuenca" ip saddr { 10.79.0.9, 10.79.0.10, 10.79.0.20, 10.79.0.30, 10.79.0.40 } '
                      'tcp dport { 8090, 32768-60999 } accept', rules)
        self.assertNotIn("meta l4proto tcp accept", rules)
        with self.assertRaisesRegex(ValueError, "ssh_port must not be"):
            cluster_install.firewall(dict(nodes["external-c"], ssh_port=40000), nodes)

    def test_inet_firewall_accepts_icmpv6_for_ipv6_neighbor_discovery(self):
        nodes = self.cluster.inventory()
        rules = cluster_install.firewall(nodes["worker-a"], nodes)
        self.assertIn("table inet cuenca", rules)
        self.assertIn("ip protocol icmp accept", rules)
        self.assertIn("meta l4proto ipv6-icmp accept", rules)

    def test_apply_installs_a_control_node_last_with_the_control_files_only(self):
        release = self.release
        self.write(self.control_document())
        self.hosts = Hosts(self.cluster.inventory())
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        result = self.apply()
        self.assertEqual(result["installed"], ["build", "control", "external-c", "worker-a", "worker-b"])
        # Workers, then the head, then the control node; the control node runs the control installer.
        order = [name for name, _ in self.hosts.installs]
        self.assertEqual(order[-2:], ["build", "control"])
        # The old controller stops before the first host installs: it would send the old update pin
        # to the hosts that have the new one. The control installation starts the new controller.
        calls = self.hosts.calls
        stop = calls.index(("control", ["sh", "-c", cluster_install.STOP_CONTROLLER]))
        first = min(i for i, (_, argv) in enumerate(calls) if argv[0] == "python3" and str(argv[1]).endswith("/host/configure.py"))
        self.assertLess(stop, first)
        # Every machine checks its catalog before the controller stops.
        checked = [(i, name) for i, (name, argv) in enumerate(calls) if argv[0] == "python3" and str(argv[1]).endswith("/host/native_cache_config.py")]
        self.assertEqual(sorted(name for _, name in checked), sorted(result["installed"]))
        self.assertLess(max(i for i, _ in checked), stop)
        self.assertIn(("control", "control"), self.hosts.installs)
        # The control node gets no Docker or runtime command.
        self.assertFalse(any(argv[0] == "docker" or "docker" in " ".join(argv[2:3]) for argv in self.hosts.commands("control")
                             if argv[:2] != ["python3", "-c"]))
        control = self.hosts.payloads["control"]
        self.assertEqual(control[cluster_install.CONTROL_ARTIFACT], b"control artifact")
        self.assertEqual(json.loads(control["control.json"]), dict(version=1, instance_id=uuid(9), artifact_sha256=release["control"]["sha256"],
                                                                   toolchains=TABLE))
        self.assertTrue({"controller/controller.json", "controller/trust.json", "controller/credentials/principal-ci"} <= set(control))
        self.assertFalse({"peers.json", "config.json", "release.json", "trust.json"} & set(control))
        # The controller holds no token of a machine or of an internal caller.
        self.assertEqual(sorted(path for path in control if path.startswith("controller/credentials/")),
                         ["controller/credentials/principal-ci"])
        machines = json.loads(control["controller/controller.json"])["machines"]
        self.assertEqual([m["name"] for m in machines], ["build", "external-c", "worker-a", "worker-b"])
        # The overlay reaches only the cache service's read gateway on the control node; a build machine accepts the host service
        # port and the ports of the build workers and the build coordinator.
        self.assertNotIn(b"meta l4proto tcp accept", control["firewall.nft"])
        self.assertIn(b"tcp dport { 8096 } accept", control["firewall.nft"])
        # The cache service's catalog: the profile of every project.
        self.assertIn("native-lake-cache/" + CACHE_KEY + "/example/profile.json", control)
        self.assertIn(b"tcp dport { 8090, 32768-60999 } accept", self.hosts.payloads["build"]["firewall.nft"])
        # The build head holds its peers' endpoints; no build machine holds a controller file or a principal's token.
        build = self.hosts.payloads["build"]
        self.assertEqual(sorted(json.loads(build["peers.json"])), ["external-c", "worker-a", "worker-b"])
        self.assertNotIn("control", json.loads(build["release.json"]))
        self.assertIn("host-projects.json", build)
        for name in ("build", "worker-a", "worker-b", "external-c"):
            self.assertFalse([path for path in self.hosts.payloads[name] if path.startswith("controller") or "principal-" in path], name)

    def control_cluster(self):
        """A first apply of a cluster with a control node; the control node then answers like a controller."""
        import membership
        self.write(self.control_document())
        self.hosts = Hosts(self.cluster.inventory())
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        self.reloads, self.work = [], {}
        hosts_ssh = self.hosts.ssh

        def ssh(node, argv, **kwargs):
            if argv[:3] == ["python3", "-c", membership.RELOAD]:
                controller = json.loads(kwargs["input"])["controller"]
                self.reloads.append(controller)
                view = dict(machines=[dict(name=m["name"], draining=bool(m.get("drain")), work=self.work.get(m["name"], {}),
                                           empty=not self.work.get(m["name"])) for m in controller["machines"]])
                self.view = view
                return subprocess.CompletedProcess(argv, 0, json.dumps(view))
            if argv[:3] == ["python3", "-c", membership.STATUS]:
                return subprocess.CompletedProcess(argv, 0, json.dumps(self.view))
            return hosts_ssh(node, argv, **kwargs)
        self.cluster.ssh = ssh
        self.apply()
        installed = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.view = dict(machines=[dict(name=m["name"], draining=False, work={}, empty=True) for m in installed["machines"]])
        return membership

    def test_a_failed_apply_starts_the_earlier_controller_only_when_no_machine_changed(self):
        self.write(self.control_document())
        self.hosts = Hosts(self.cluster.inventory())
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        start = ("control", ["sh", "-c", cluster_install.START_CONTROLLER])
        hosts = [name for name in self.cluster.inventory() if name != "control"]
        # Every installation refuses in its checks: no machine changed, so the earlier controller runs again.
        self.hosts.fail = {name: (cluster_install.CONFIGURE_REFUSED, "refused") for name in hosts}
        with self.assertRaises(subprocess.CalledProcessError), redirect_stderr(io.StringIO()) as err:
            self.apply()
        self.assertIn(start, self.hosts.calls)
        self.assertIn("earlier request controller runs again", err.getvalue())
        # One worker refuses, the others fail after they stopped their units or are interrupted:
        # they may run the new software, so the controller stays stopped.
        for failure in ((1, "failed late"), KeyboardInterrupt()):
            self.hosts.calls.clear()
            self.hosts.fail = {name: failure for name in hosts}
            self.hosts.fail[hosts[0]] = (cluster_install.CONFIGURE_REFUSED, "refused")
            with self.assertRaises((subprocess.CalledProcessError, KeyboardInterrupt)), redirect_stderr(io.StringIO()) as err:
                self.apply()
            self.assertNotIn(start, self.hosts.calls)
            self.assertIn("stays stopped", err.getvalue())
            self.assertNotIn(hosts[0], err.getvalue().split("stays stopped:")[1].split("changed")[0])
        # The control installation fails after the hosts installed: its own last line shows, not the
        # command line, and the earlier controller stays stopped.
        self.hosts.calls.clear()
        self.hosts.fail = {"control": (1, "earlier output\ncontrol installation failed: the payload has no controller configuration\n")}
        with self.assertRaises(subprocess.CalledProcessError) as raised, redirect_stderr(io.StringIO()) as err:
            self.apply()
        self.assertRegex(cluster_install.describe(raised.exception), r"^the command on [0-9.]+ exited with status 1: "
                         "control installation failed: the payload has no controller configuration$")
        self.assertNotIn(start, self.hosts.calls)
        self.assertIn("stays stopped", err.getvalue())
        self.assertNotIn("earlier output", err.getvalue())

    def test_drain_marks_a_machine_by_a_reload_and_apply_keeps_the_mark(self):
        membership = self.control_cluster()
        self.work = {"worker-a": dict(worker_attempts=1)}
        result = membership.drain(self.cluster, "worker-a")
        self.assertEqual((result["draining"], result["empty"]), (True, False))
        # Only the drain mark changed; the reload went to the control node.
        controller = self.reloads[-1]
        self.assertEqual([m["name"] for m in controller["machines"] if m.get("drain")], ["worker-a"])
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), ["worker-a"])
        # A later apply keeps the mark in the controller's configuration.
        self.apply()
        installed = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.assertEqual([m["name"] for m in installed["machines"] if m.get("drain")], ["worker-a"])
        membership.undrain(self.cluster, "worker-a")
        self.assertFalse([m for m in self.reloads[-1]["machines"] if m.get("drain")])
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), [])
        with self.assertRaisesRegex(ValueError, "build machine"):
            membership.drain(self.cluster, "control")
        # A machine that the controller does not know gets no mark.
        self.view["machines"] = [m for m in self.view["machines"] if m["name"] != "worker-b"]
        with self.assertRaisesRegex(ValueError, "does not know worker-b"):
            membership.drain(self.cluster, "worker-b")
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), [])

    def test_drain_wait_returns_when_the_machine_is_empty(self):
        membership = self.control_cluster()
        self.work = {"worker-a": dict(worker_attempts=1)}
        membership.drain(self.cluster, "worker-a")
        turns = []

        def sleep(seconds):
            turns.append(seconds)
            self.view["machines"] = [dict(m, work={}, empty=True) for m in self.view["machines"]]
        with patch.object(membership.time, "sleep", sleep):
            result = membership.wait_empty(self.cluster, "worker-a", interval=1)
        self.assertEqual((result["empty"], len(turns)), (True, 1))
        with self.assertRaisesRegex(ValueError, "as draining"):
            membership.wait_empty(self.cluster, "worker-b")

    def test_apply_forgets_the_drain_marks_of_departed_machines(self):
        membership = self.control_cluster()
        membership.drain(self.cluster, "worker-a")
        value = self.control_document()
        del value["nodes"]["worker-a"]
        self.write(value)
        self.apply(full=True)
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), [])

    def test_drain_before_first_topology_upgrade_uses_the_legacy_document(self):
        membership = self.control_cluster()
        (self.cluster.state / cluster_install.topology_sign.APPLIED).unlink()
        membership.drain(self.cluster, "worker-a")
        self.assertNotIn("topologies", self.reloads[-1])
        self.assertTrue(all("topology" not in m for m in self.reloads[-1]["machines"]))
        with self.assertRaisesRegex(ValueError, "topology updater"):
            self.apply()

    def test_remove_takes_a_drained_empty_machine_out_without_a_restart(self):
        membership = self.control_cluster()
        value = self.control_document()
        # The machine must drain first, and leave the inventory before its removal.
        with self.assertRaisesRegex(ValueError, "out of the inventory"):
            membership.remove(self.cluster, "worker-a", self.root / "release")
        del value["nodes"]["worker-a"]
        self.write(value)
        with self.assertRaisesRegex(ValueError, "drain"):
            membership.remove(self.cluster, "worker-a", self.root / "release")
        self.write(self.control_document())
        self.work = {"worker-a": dict(worker_attempts=1)}
        membership.drain(self.cluster, "worker-a")
        self.write(value)
        with self.assertRaisesRegex(ValueError, "draining and empty"):
            membership.remove(self.cluster, "worker-a", self.root / "release")
        self.work = {}
        self.view["machines"] = [dict(m, work={}, empty=True) for m in self.view["machines"]]
        before = len(self.hosts.calls)
        result = membership.remove(self.cluster, "worker-a", self.root / "release")
        self.assertEqual(result["removed"], ["worker-a"])
        self.assertNotIn("worker-a", [m["name"] for m in self.reloads[-1]["machines"]])
        # The remaining build machines drop the peer without a reinstallation.
        configured = {name: argv[3:] for name, argv in self.hosts.calls[before:]
                      if argv[0] == "python3" and argv[1].endswith("/host/configure.py")}
        self.assertEqual(sorted(configured), ["build"])
        self.assertTrue(all(rest == ["--peers-only", "--remove", "worker-a"] for rest in configured.values()), configured)
        self.assertFalse([argv for name, argv in self.hosts.calls[before:] if name == "worker-a"])
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), [])
        build = self.hosts.payloads["build"]
        self.assertNotIn("worker-a", json.loads(build["peers.json"]))

    def test_remove_works_below_the_controller_intake_reserve(self):
        membership = self.control_cluster()
        membership.drain(self.cluster, "worker-a")
        value = self.control_document()
        del value["nodes"]["worker-a"]
        self.write(value)
        ssh = self.cluster.ssh

        def low_space(node, argv, **kwargs):
            if node["role"] == "control" and "--check" in argv:
                disk = dict(free_bytes=1 << 30, total_bytes=40 << 30)
                return subprocess.CompletedProcess(argv, 0, json.dumps(dict(disk=disk)))
            return ssh(node, argv, **kwargs)

        self.cluster.ssh = low_space
        result = membership.remove(self.cluster, "worker-a", self.root / "release")
        self.assertEqual(result["removed"], ["worker-a"])

    def test_remove_keeps_the_drained_machine_when_readiness_fails(self):
        membership = self.control_cluster()
        membership.drain(self.cluster, "worker-a")
        value = self.control_document()
        del value["nodes"]["worker-a"]
        self.write(value)
        with patch.object(cluster_install, "check_hosts", side_effect=ValueError("SSH source")):
            with self.assertRaisesRegex(ValueError, "SSH source"):
                membership.remove(self.cluster, "worker-a", self.root / "release")
        self.assertIn("worker-a", [m["name"] for m in self.view["machines"]])
        self.assertIn("worker-a", membership.drained(self.cluster.state))

    def test_remove_runs_again_after_the_controller_dropped_the_machine(self):
        membership = self.control_cluster()
        membership.drain(self.cluster, "worker-a")
        value = self.control_document()
        del value["nodes"]["worker-a"]
        self.write(value)
        # An earlier run removed it from the controller and then failed before the peers changed.
        self.view["machines"] = [m for m in self.view["machines"] if m["name"] != "worker-a"]
        reloads = len(self.reloads)
        self.hosts.down.add("worker-b")
        result = membership.remove(self.cluster, "worker-a", self.root / "release")
        self.assertEqual(result["pending"], ["worker-b"])
        self.assertNotIn("worker-a", json.loads(self.hosts.payloads["build"]["peers.json"]))
        self.assertEqual((result["removed"], len(self.reloads)), (["worker-a"], reloads))
        self.assertEqual(json.loads((self.cluster.state / "drained.json").read_text()), [])

    def test_a_control_node_needs_the_release_control_artifact(self):
        self.write_release(RELEASE)
        with self.assertRaisesRegex(ValueError, "control artifact"):
            self.apply()

    def test_first_apply_installs_every_node_with_per_role_secrets(self):
        result = self.apply()
        self.assertEqual(result, dict(installed=["control", "external-c", "head", "worker-a", "worker-b"], peers_updated=[], pending=[]))
        # Workers install before the head and the control node last; nothing runs cloud-init.
        self.assertEqual([name for name, _ in self.hosts.installs][-2:], ["head", "control"])
        self.assertFalse(any(argv[0] == "cloud-init" for _, argv in self.hosts.calls))
        program = (ROOT / "host/prerequisites.py").read_text()
        for name, node in self.cluster.inventory().items():
            prepared = [argv for argv in self.hosts.commands(name) if argv[:3] == ["python3", "-c", program] and "--check" not in argv]
            self.assertEqual(len(prepared), 1, name)
            self.assertEqual(prepared[0][prepared[0].index("--instance-id") + 1], node["instance_id"])
        head, control = self.hosts.payloads["head"], self.hosts.payloads["control"]
        certificates = json.loads((self.cluster.state / cluster_install.CERTIFICATES).read_text())
        self.assertEqual(sorted(certificates), ["control", "external-c", "head", "worker-a", "worker-b"])
        self.assertEqual(sorted(certificates["control"]), ["cache", "controller", "observer"])
        # The head reaches each worker's host service at its overlay address and trusts exactly its certificate.
        self.assertEqual(json.loads(head["peers.json"]), {
            name: dict(url="https://" + self.cluster.inventory()[name]["overlay_ipv4"] + ":8090",
                       certificate=certificates[name]["host"], peer_since=1, tracks_topology=True) for name in ("external-c", "worker-a", "worker-b")})
        self.assertIn("host-projects.json", head)
        self.assertFalse([path for path in head if path.startswith("controller")])
        self.assertEqual(sorted(path for path in control if not path.startswith("native-lake-cache/")),
                         ["control.json", "controller/controller.json", "controller/credentials/principal-ci",
                          "controller/policy.json", "controller/trust.json", "cuenca-control.tar.gz", "firewall.nft", "wireguard.conf"])
        self.assertEqual(json.loads(control["controller/policy.json"]), POLICY)
        self.assertEqual(json.loads(head["host-projects.json"]), dict(version=1, projects={"example": dict(
            package_dir=".", prepare="locked", repository=POLICY["projects"]["example"]["repository"])}))
        for name in ("worker-a", "worker-b", "external-c"):
            payload = self.hosts.payloads[name]
            # A worker, managed or donated, has no peers and no controller files.
            self.assertEqual(json.loads(payload["peers.json"]), {})
            self.assertFalse([path for path in payload if path.startswith("controller")])
            config = json.loads(payload["config.json"])
            self.assertEqual((config["role"], config["max_running_attempts"]), ("worker", 0))
            self.assertEqual(config["instance_id"], self.cluster.inventory()[name]["instance_id"])
            self.assertNotIn("host-projects.json", payload)
        controller = json.loads(control["controller/controller.json"])
        self.assertEqual({m["name"]: m["instance_id"] for m in controller["machines"]},
                         {name: node["instance_id"] for name, node in self.cluster.inventory().items() if name != "control"})
        self.assertEqual(controller["toolchains"], TABLE)
        # The controller trusts exactly the certificate of each host service.
        self.assertEqual({m["name"]: m["certificate"] for m in controller["machines"]},
                         {name: certificates[name]["host"] for name in ("external-c", "head", "worker-a", "worker-b")})
        self.assertEqual(controller["credentials"], dict(principals={"ci": "/config/credentials/principal-ci"}))
        state = self.cluster.state
        # The operator makes no token for a machine, the cache service or the observer.
        self.assertEqual(sorted(path.name for path in (state / "credentials").iterdir()), ["principal-ci"])
        # deployed.json records the release, the digest of the service inputs and, outside a Git work tree, no commit.
        self.assertEqual(json.loads((state / "deployed.json").read_text()),
                         dict(release=self.runtime, inputs_sha256=self.cluster.deployment.inputs_identity(),
                              commit=None, path=None, dirty=True))
        # The state holds no copy of an input.
        for name in ("policy.json", "request-controller.json", "publisher-service.json", "service-inputs.json"):
            self.assertFalse((state / name).exists(), name)
        self.assertEqual(sorted(json.loads((state / "wireguard-public-keys.json").read_text())), sorted(self.hosts.payloads))

    def test_the_control_identities_are_made_once_on_the_state_volume(self):
        self.apply()
        certificates = cluster_install.load_certificates(self.cluster.state)["control"]
        scripts = {}
        for argv in self.hosts.commands("control"):
            if argv[:2] == ["sh", "-c"] and "openssl genpkey" in argv[2]:
                scripts[argv[2].split("subjectAltName=DNS:")[1].split(".")[0]] = argv[2]
        self.assertEqual(sorted(scripts), ["cache", "controller", "observer"])
        for service, script in scripts.items():
            # The identity goes only to a mounted state volume.
            self.assertTrue(script.startswith(cluster_install.STATE_VOLUME_CHECK), service)
        # A second apply inspects again; the node keeps its identities and the record does not change.
        self.apply()
        self.assertEqual(cluster_install.load_certificates(self.cluster.state)["control"], certificates)

    def test_repeat_apply_compares_the_input_cache_limits_of_the_inventory(self):
        value = document()
        value["nodes"]["worker-a"]["worker_input_cache"] = dict(max_bytes=50 << 30, max_entries=100000, min_free_bytes=20 << 30)
        self.write(value)
        self.apply()
        self.hosts.installs.clear()
        self.apply()
        self.assertTrue(all(peers_only for name, peers_only in self.hosts.installs if name != "control"))
        self.assertEqual(json.loads(self.hosts.payloads["worker-a"]["config.json"])["worker_input_cache"]["max_bytes"], 50 << 30)
        value["nodes"]["worker-a"]["worker_input_cache"]["max_bytes"] = 60 << 30
        self.write(value)
        with self.assertRaisesRegex(ValueError, r"\(worker-a\).*apply --full"):
            self.apply()

    def test_a_catalog_that_one_machine_refuses_changes_no_machine(self):
        self.write(self.control_document())
        self.hosts = Hosts(self.cluster.inventory())
        self.cluster.ssh = self.hosts.ssh
        self.enterContext(patch.object(cluster_install, "Transfers", self.hosts.transfers))
        self.hosts.catalog_refused.add("control")
        with self.assertRaises(subprocess.CalledProcessError):
            self.apply()
        self.assertEqual(self.hosts.installs, [])
        self.assertNotIn(("control", ["sh", "-c", cluster_install.STOP_CONTROLLER]), self.hosts.calls)

    def test_repeat_apply_adds_a_worker_without_reinstalling_and_keeps_an_absent_external_worker(self):
        self.apply()
        self.hosts.installs.clear()
        self.hosts.calls.clear()
        value = document()
        value["nodes"]["worker-d"] = dict(value["nodes"]["worker-b"], instance_id=uuid(50), public_ipv4="198.51.100.50",
                                          overlay_ipv4="10.79.0.50", private_ipv4="10.0.0.50")
        self.write(value)
        self.hosts.names["198.51.100.50"] = "worker-d"
        self.hosts.down.add("external-c")
        result = self.apply()
        self.assertEqual(result, dict(installed=["worker-d"], peers_updated=["control", "head"], pending=["external-c"],
                                      controller_managed=["external-c", "worker-a", "worker-b"]))
        self.assertEqual(sorted(self.hosts.installs), [("control", "control"), ("head", True), ("worker-d", False)])
        # Peer growth keeps the controller and its update pin running.
        self.assertNotIn(("control", ["sh", "-c", cluster_install.STOP_CONTROLLER]), self.hosts.calls)
        # Only the new node installs packages and passes the idle check.
        program = (ROOT / "host/prerequisites.py").read_text()
        self.assertEqual([name for name, argv in self.hosts.calls if argv[:3] == ["python3", "-c", program] and "--check" not in argv], ["worker-d"])
        self.assertEqual(json.loads((self.cluster.state / "pending-peers.json").read_text()), ["external-c"])
        # The new worker reaches the absent external worker with its recorded key.
        self.assertIn("PublicKey = " + "E" * 43 + "=", self.hosts.payloads["worker-d"]["wireguard.conf"].decode())
        control_commands = self.hosts.commands("control")
        self.assertIn(["python3", "-c", cluster_install.CONTROL_HOST_PROBE, "https://10.79.0.40:8090"], control_commands)
        self.assertIn(["python3", "-c", "TOLERATED=set(['external-c'])\nCONTROLLER_URL='https://127.0.0.1:8095'\n" + cluster_install.CONTROLLER_PROBE],
                      control_commands)
        # The controller holds the pending peer update and delivers it without SSH or another apply.
        config = json.loads(self.hosts.payloads["control"]["controller/controller.json"])
        self.assertEqual(next(m["topology"] for m in config["machines"] if m["name"] == "external-c"), "public")
        self.assertEqual(config["topologies"]["public"]["revision"], 2)
        self.hosts.down.clear()
        self.hosts.installs.clear()
        self.assertEqual(self.apply()["pending"], [])
        self.assertNotIn(("external-c", True), self.hosts.installs)
        self.assertEqual(json.loads((self.cluster.state / "pending-peers.json").read_text()), [])

    def test_strict_apply_and_an_unreachable_head_or_new_node_fail(self):
        self.apply()
        self.hosts.down.add("external-c")
        with self.assertRaises(subprocess.CalledProcessError):
            self.apply(strict=True)
        self.hosts.down = {"head"}
        with self.assertRaises(subprocess.CalledProcessError):
            self.apply()
        self.hosts.down = set()
        value = document()
        value["nodes"]["worker-d"] = dict(value["nodes"]["worker-b"], instance_id=uuid(50), public_ipv4="198.51.100.50",
                                          overlay_ipv4="10.79.0.50", private_ipv4="10.0.0.50")
        self.write(value)
        self.hosts.names["198.51.100.50"] = "worker-d"
        self.hosts.down = {"worker-d"}
        self.hosts.installs.clear()
        with self.assertRaises(subprocess.CalledProcessError):
            self.apply()
        self.assertEqual(self.hosts.installs, [])

    def test_host_of_another_installation_changes_nothing(self):
        self.hosts.foreign.add("worker-b")
        with self.assertRaises(subprocess.CalledProcessError):
            self.apply()
        self.assertEqual(self.hosts.installs, [])
        self.assertFalse((self.cluster.state / "deployed.json").exists())

    def test_automatic_updates_cannot_change_managed_ssh_policy(self):
        self.apply()
        self.write(document(operator_cidrs=["203.0.113.8/32"]))
        with self.assertRaisesRegex(ValueError, "apply --full"):
            self.apply()

    def test_changed_release_or_nodes_need_an_explicit_full_installation(self):
        self.apply()
        self.write_release(dict(self.release, image="sha256:" + "c" * 64))
        with self.assertRaisesRegex(ValueError, "apply --full"):
            self.apply()
        self.write_release(self.release)
        value = document()
        del value["nodes"]["external-c"]
        self.write(value)
        with self.assertRaisesRegex(ValueError, r"\(external-c\).*apply --full"):
            self.apply()
        self.hosts.installs.clear()
        # A full installation reinstalls every remaining node.
        self.apply(full=True)
        self.assertEqual(sorted(name for name, peers_only in self.hosts.installs if peers_only is not True),
                         ["control", "head", "worker-a", "worker-b"])

    def test_check_validates_without_changes(self):
        report = cluster_install.check(self.cluster, self.root / "release")
        self.assertEqual((report["control"], report["heads"]), ("control", ["head"]))
        self.assertEqual(report["secrets"], ["bucket-credentials.json"])
        self.assertEqual(report["runtime_archive"], None)
        self.assertEqual(report["hosts"]["external-c"], dict(missing_packages=[], ready=True, disk=DISK, prepared=False))
        self.assertTrue(all("--check" in argv for _, argv in self.hosts.calls))
        self.assertFalse(any(argv[0] in ("mktemp", "tar", "rm") for _, argv in self.hosts.calls))
        self.hosts.calls.clear()
        cluster_install.check(self.cluster, self.root / "release", remote=False)
        self.assertEqual(self.hosts.calls, [])
        self.assertFalse((self.cluster.state / "deployed.json").exists())

    def test_full_apply_reconciles_an_old_cache_export_address(self):
        self.hosts.control_receipt = dict(cache=cluster_install.control_install.CACHE_PENDING)
        with patch("publisher_fleet.reconcile_configured") as reconcile:
            self.apply(full=True)
        reconcile.assert_called_once()

    def test_apply_leaves_refused_cache_configuration_for_services_cache(self):
        self.hosts.control_receipt = dict(cache="configuration refused; run services cache",
                                          cache_message="cuenca-cache: unknown field old_setting")
        with patch("publisher_fleet.reconcile_configured") as reconcile:
            self.apply(full=True)
        reconcile.assert_not_called()
        self.assertIn("configuration refused; run services cache", sys.stdout.getvalue())
        self.assertTrue((self.cluster.state / "deployed.json").exists())

    def test_apply_supplies_credentials_for_a_new_store_before_recording_inputs(self):
        self.apply()
        before = (self.cluster.state / "deployed.json").read_text()
        configured = self.cluster.cache_service()
        configured['stores']['other'] = dict(endpoint='https://objects.example.org', bucket='other-cache',
                                            credentials_file='/config/other-credentials.json')
        write_json(self.deployment / "cache-service.json", configured)
        secrets = self.root / "secrets"
        secrets.mkdir(mode=0o700)
        expected = {}
        for installed, name in [('/config/credentials.json', 'bucket-credentials.json'),
                                ('/config/other-credentials.json', 'other-credentials.json')]:
            value = dict(access_key=name, secret_key='fixture-secret')
            write_json(secrets / name, value)
            (secrets / name).chmod(0o600)
            expected[installed] = value
        write_json(self.deployment / "secrets.json", dict(version=1, secrets=sorted(p.name for p in secrets.iterdir())))
        self.cluster.secrets = cluster.Secrets(secrets)
        installed = []

        def ssh(node, argv, **kwargs):
            if argv[:2] == ['python3', '-c'] and argv[3:] == ['--remote', 'inspect']:
                return subprocess.CompletedProcess(argv, 0, json.dumps(dict(config=dict(hosts={}))))
            if argv[:2] == ['python3', '-c'] and argv[3:] == ['--remote', 'install']:
                request = json.loads(kwargs['input'])
                self.assertEqual(request.get('credentials'), expected)
                self.assertEqual(request['config']['stores'], configured['stores'])
                self.assertEqual((self.cluster.state / "deployed.json").read_text(), before)
                installed.append(request)
                return subprocess.CompletedProcess(argv, 0, '{}')
            return self.hosts.ssh(node, argv, **kwargs)

        self.cluster.ssh = ssh
        self.apply(full=True)
        self.assertEqual(len(installed), 1)
        self.assertNotEqual((self.cluster.state / "deployed.json").read_text(), before)
        cluster_install.require_applied(self.cluster)

    def test_check_reports_the_disk_of_every_host(self):
        node = self.cluster.inventory()["head"]
        write_json(self.cluster.state / cluster_install.PREPARED, {"head": node["instance_id"]})
        report = cluster_install.check(self.cluster, self.root / "release")
        self.assertEqual(report["hosts"]["head"], dict(missing_packages=[], ready=True, disk=DISK, prepared=True))
        self.assertTrue(any("--check" in argv for argv in self.hosts.commands("head")))
        write_json(self.cluster.state / cluster_install.PREPARED, {"head": "another-instance"})
        report = cluster_install.check(self.cluster, self.root / "release")
        self.assertEqual(report["hosts"]["head"]["prepared"], False)

    def test_large_catalog_reaches_preparation_hosts_and_observer(self):
        import preparations
        import services
        policy = copy.deepcopy(POLICY)
        for i in range(40):
            name = f'package-{i}'
            policy['projects'][name] = dict(policy['projects']['example'], package_dir=name)
        projects = sorted(policy['projects'])
        policy['access']['principals']['ci']['projects'] = projects
        policy['access']['observer'] = dict(projects=projects)
        self.assertEqual(cluster_install.policy_shape(policy)[0], projects)
        self.assertEqual(json.loads(cluster_install.policy_bytes(policy)), policy)
        with self.assertRaisesRegex(ValueError, 'too large'):
            cluster_install.policy_shape(dict(policy, padding='x' * (1 << 20)))
        view = cluster_install.host_projects(policy)
        self.assertEqual(sorted(preparations.parse_view(json.dumps(view))), projects)
        service = services.observer_settings(dict(listen="127.0.0.1:8099", projects=projects))
        services.observer_projects(policy, service['projects'])

    def test_monorepo_checks_the_package_and_publication_before_installation(self):
        policy = copy.deepcopy(POLICY)
        first = policy["projects"]["example"]
        second = dict(first, repository=first["repository"] + ".git", package_dir="packages/second")
        policy["projects"]["second"] = second
        service = copy.deepcopy(CACHE_SERVICE)
        service["projects"]["second"] = dict(service["projects"]["example"])
        scope = service["projects"]["second"]["scope"]
        write_deployment(self.deployment, self.root / "release", policy=policy, cache_service=service)

        def inputs():
            return cluster_install.service_inputs(self.cluster, self.cluster.inventory(), self.runtime)

        self.assertEqual(set(inputs()[2]), {"example", "second"})
        for change, message in ((dict(package_dir="."), "duplicate package_dir"),
                                (dict(repository="https://github.com/another/project"), "repository scope"),
                                (dict(cache=dict(first["cache"], platform_independent=False)), "platform_independent")):
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, message):
                policy["projects"]["second"] = dict(second, **change)
                write_json(self.policy, policy)
                inputs()
        policy["projects"]["second"] = second
        write_json(self.policy, policy)
        write_profile(self.deployment, "second", scope.upper())
        with self.assertRaisesRegex(ValueError, "repository scope"):
            inputs()
        self.assertEqual(self.hosts.calls, [])

    def test_service_inputs_come_from_the_deployment_and_changes_need_full(self):
        self.apply()
        # A repeat with the same inputs installs nothing.
        self.assertEqual(self.apply()["installed"], [])
        changed = dict(CONTROLLER, request_retention_seconds=259200)
        write_json(self.controller, changed)
        with self.assertRaisesRegex(ValueError, "service inputs changed.*apply --full"):
            self.apply()
        self.hosts.installs.clear()
        self.apply(full=True)
        self.assertEqual(json.loads(self.hosts.payloads["control"]["controller/controller.json"])["request_retention_seconds"], 259200)
        self.assertEqual(self.apply()["installed"], [])
        # A changed profile is a changed input too.
        profile = self.deployment / "native-cache-profiles/example/profile.json"
        write_json(profile, dict(json.loads(profile.read_text()), mathlib_cache_directory="/state/artifact-cache/other"))
        with self.assertRaisesRegex(ValueError, "service inputs changed"):
            self.apply()
        self.apply(full=True)
        # An invalid input is refused before any host is contacted.
        self.hosts.calls.clear()
        for name, value, message in (("controller.json", dict(changed, machines=[]), "unknown machines"),
                                     ("policy.json", dict(POLICY, access=dict(principals={"observer": dict(
                                         projects=["example"], priority=1, patches=False)})), "internal")):
            original = (self.deployment / name).read_text()
            write_json(self.deployment / name, value)
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, message):
                self.apply(full=True)
            (self.deployment / name).write_text(original)
        self.assertEqual(self.hosts.calls, [])

    def test_every_setting_is_required(self):
        """A file that omits a setting is refused before any host is contacted."""
        def without(document, *path):
            value = copy.deepcopy(document)
            target = value
            for key in path[:-1]:
                target = target[key]
            del target[path[-1]]
            return value
        with_swap = document()
        with_swap["nodes"]["worker-a"]["swap_mb"] = 0
        with_budget = document()
        with_budget["nodes"]["head"]["preparation"]["git_cache_bytes"] = 1
        cases = [
            ("cluster.json", without(document(), "execution"), "missing execution"),
            ("cluster.json", without(document(), "execution", "min_free_bytes"), "missing min_free_bytes"),
            ("cluster.json", without(document(), "nodes", "control", "ssh_port"), "control: missing ssh_port"),
            ("cluster.json", without(document(), "nodes", "worker-a", "max_workers"), "worker-a: missing max_workers"),
            # A removed setting is refused as unknown.
            ("cluster.json", with_swap, "worker-a: unknown swap_mb"),
            ("cluster.json", without(document(), "nodes", "worker-b", "max_running_attempts"), "missing max_running_attempts"),
            ("cluster.json", without(document(), "nodes", "worker-b", "attempt_head_worker_slots"), "missing attempt_head_worker_slots"),
            ("cluster.json", with_budget, "head: preparation: unknown git_cache_bytes"),
            ("controller.json", without(CONTROLLER, "max_unpublished_attempts"), "missing max_unpublished_attempts"),
            ("policy.json", without(POLICY, "projects", "example", "build", "worker_slots"), "missing worker_slots"),
            ("policy.json", without(POLICY, "access", "principals", "ci", "patches"), "missing patches"),
            ("cache-service.json", without(CACHE_SERVICE, "projects", "example", "platform_independent"), "revision_maps and platform_independent"),
        ]
        for name, value, message in cases:
            original = (self.deployment / name).read_text()
            write_json(self.deployment / name, value)
            with self.subTest(name=name, message=message), self.assertRaisesRegex(ValueError, message):
                self.apply()
            (self.deployment / name).write_text(original)
        self.assertEqual(self.hosts.calls, [])
        # An optional block that is present states every field.
        policy = copy.deepcopy(POLICY)
        policy["access"]["github_login"] = dict(client_id="Iv23liExampleClient0", principal="ci",
                                                users={"583231": dict(projects=["example"], dashboard=False)})
        write_json(self.policy, policy)
        with self.assertRaisesRegex(ValueError, "github_login: missing session_seconds"):
            self.apply()

    def test_a_zero_or_empty_value_that_takes_a_default_is_refused(self):
        """The controller replaces these values by its defaults; the file must state the value that runs."""
        workflow = dict(principal="ci", repository="example-owner/example-repository", repository_id="1",
                        repository_owner_id="2", ref="refs/heads/main",
                        workflow_ref="example-owner/example-repository/.github/workflows/build.yml@refs/heads/main",
                        job_workflow_ref="mathlib-initiative/cuenca/.github/workflows/build.yml@" + "a" * 40,
                        revision_mode="")
        login = dict(client_id="Iv23liExampleClient0", principal="ci", session_seconds=0,
                     users={"583231": dict(projects=["example"], dashboard=False)})
        cases = [("controller.json", dict(CONTROLLER, **{field: 0}), field) for field in CONTROLLER]
        cases += [("controller.json", dict(CONTROLLER, reserve_bytes=False), "reserve_bytes"),
                  ("policy.json", copy.deepcopy(POLICY), "runtime_logs"),
                  ("policy.json", dict(POLICY, access=dict(POLICY["access"], github_oidc=dict(
                      audience="cuenca", projects={"example": workflow}))), "revision_mode"),
                  ("policy.json", dict(POLICY, access=dict(POLICY["access"], github_login=login)), "session_seconds")]
        cases[len(CONTROLLER) + 1][1]["projects"]["example"]["build"]["runtime_logs"] = ""
        for name, value, field in cases:
            original = (self.deployment / name).read_text()
            write_json(self.deployment / name, value)
            with self.subTest(name=name, field=field), self.assertRaisesRegex(ValueError, field + " must hold a value"):
                cluster_install.check(self.cluster, self.root / "release", remote=False)
            (self.deployment / name).write_text(original)
        self.assertEqual(self.hosts.calls, [])

    def test_release_command_writes_the_pinned_release_directory(self):
        manifest = (self.root / "release/manifest.json").read_bytes()
        target = self.root / "pinned"

        class Response(io.BytesIO):
            def __enter__(self):
                return self

        with patch("urllib.request.urlopen", return_value=Response(manifest)) as download:
            self.assertEqual(self.cluster.deployment.release_directory(target), target)
        self.assertEqual(download.call_args.args[0].full_url, MANIFEST_URL)
        self.assertEqual((target / "manifest.json").read_bytes(), manifest)
        self.assertEqual(json.loads((target / "release.json").read_text()), self.release)
        self.cluster.deployment.check_release(target)
        # A directory with the pinned release is used as it is.
        with patch("urllib.request.urlopen") as download:
            self.assertEqual(self.cluster.deployment.release_directory(target), target)
        download.assert_not_called()
        # A manifest that differs from the pin is refused.
        (target / "manifest.json").write_bytes(manifest + b" ")
        with patch("urllib.request.urlopen", return_value=Response(manifest + b" ")), \
             self.assertRaisesRegex(ValueError, "differs from the pinned SHA-256"):
            self.cluster.deployment.release_directory(target)
        # The pin names an HTTPS manifest.
        write_json(self.deployment / "release.json", dict(json.loads((self.deployment / "release.json").read_text()),
                                                          manifest_url="http://releases.example.org/manifest.json"))
        with self.assertRaisesRegex(ValueError, "manifest_url must be an HTTPS URL"):
            self.cluster.deployment.release_directory(target)

    def test_apply_needs_the_pinned_release(self):
        # The release directory holds another manifest.
        self.write_release(dict(self.release, image="sha256:" + "c" * 64))
        (self.root / "release/release.json").write_text(json.dumps(self.release))
        write_manifest(self.root / "release")
        with self.assertRaisesRegex(ValueError, "differs from the pinned release"):
            self.apply()
        with self.assertRaisesRegex(ValueError, "differs from the pinned release"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        # The release directory's record differs from its manifest.
        self.write_release(self.release)
        (self.root / "release/release.json").write_text(json.dumps(dict(self.release, image="sha256:" + "c" * 64)))
        with self.assertRaisesRegex(ValueError, "differs from its manifest"):
            self.apply()
        self.assertEqual(self.hosts.calls, [])

    def committed(self):
        """Put the cluster directory into a Git repository as production/ and commit it; give the commit."""
        repository = self.root / "repository"
        repository.mkdir()
        git(repository, "init", "-q")
        self.deployment.rename(repository / "production")
        self.deployment = repository / "production"
        self.path = self.deployment / "cluster.json"
        self.controller = self.deployment / "controller.json"
        self.policy = self.deployment / "policy.json"
        git(repository, "add", ".")
        git(repository, "commit", "-q", "-m", "Production")
        self.cluster.deployment = cluster.Deployment(self.deployment)
        return git(repository, "rev-parse", "HEAD")

    def test_apply_records_the_commit_and_refuses_uncommitted_changes(self):
        commit = self.committed()
        self.apply()
        deployed = json.loads((self.cluster.state / "deployed.json").read_text())
        self.assertEqual((deployed["commit"], deployed["path"], deployed["dirty"]), (commit, "production", False))
        # status prints the deployed commit.
        with patch("sys.stdout", io.StringIO()) as output:
            self.cluster.status()
        self.assertIn("Deployed commit " + commit + " of production", output.getvalue())
        self.assertNotIn("Warning", output.getvalue())
        # status warns about each recorded certificate with less than a year left.
        record = json.loads((self.cluster.state / cluster_install.CERTIFICATES).read_text())
        record["worker-a"]["host"] = identity_fixture.certificate("host", "worker-a", days=300)
        record["control"]["cache"] = identity_fixture.certificate("cache", "control", days=30)
        (self.cluster.state / cluster_install.CERTIFICATES).write_text(json.dumps(record))
        with patch("sys.stdout", io.StringIO()) as output:
            self.cluster.status()
        self.assertEqual([line.split(" expires on ")[0] for line in output.getvalue().splitlines() if line.startswith("Warning")],
                         ["Warning: the certificate of the service cache on control",
                          "Warning: the certificate of the service host on worker-a"])
        # An expired certificate makes only its machine unavailable.
        later = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=301)
        self.assertIn("worker-a is unavailable until it has a new identity",
                      cluster_install.expiring_certificates(self.cluster.state, later)[-1])
        # An uncommitted change, also a new file, is refused before any host is contacted.
        for change in (lambda: write_json(self.controller, dict(CONTROLLER, max_unpublished_attempts=2)),
                       lambda: (self.deployment / "notes.txt").write_text("draft")):
            change()
            self.hosts.calls.clear()
            with self.assertRaisesRegex(ValueError, "uncommitted changes.*--allow-dirty"):
                self.apply(full=True)
            self.assertEqual(self.hosts.calls, [])
        # --allow-dirty installs it and records the commit as dirty.
        self.cluster.deployment.allow_dirty = True
        self.apply(full=True)
        deployed = json.loads((self.cluster.state / "deployed.json").read_text())
        self.assertEqual((deployed["commit"], deployed["dirty"]), (commit, True))

    def test_every_input_must_be_in_the_commit(self):
        """git status shows no ignored file and no file with an index bit; apply compares each input with the commit."""
        self.committed()
        repository = self.deployment.parent
        self.apply()
        # An ignored observer.json is an input that is not in the commit.
        (repository / ".gitignore").write_text("observer.json\n")
        git(repository, "add", ".gitignore")
        git(repository, "commit", "-q", "-m", "Ignore")
        write_json(self.deployment / "observer.json", dict(listen="127.0.0.1:8099", projects=["example"]))
        self.hosts.calls.clear()
        with self.assertRaisesRegex(ValueError, "not in the commit.*observer.json.*--allow-dirty"):
            self.apply(full=True)
        # The services commands run the same check.
        with self.assertRaisesRegex(ValueError, "not in the commit.*observer.json"):
            import services
            services.cache(self.cluster)
        (self.deployment / "observer.json").unlink()
        # A changed file with the skip-worktree bit.
        git(repository, "update-index", "--skip-worktree", "production/controller.json")
        write_json(self.controller, dict(CONTROLLER, max_unpublished_attempts=2))
        self.assertEqual(git(repository, "status", "--porcelain"), "")
        with self.assertRaisesRegex(ValueError, "not in the commit.*controller.json"):
            self.apply(full=True)
        self.assertEqual(self.hosts.calls, [])

    def test_a_change_of_the_directory_during_apply_is_refused(self):
        self.apply()
        record = (self.cluster.state / "deployed.json").read_text()
        after_apply = cluster_install.owner_workers.after_apply

        def change(state, inventory):
            write_json(self.controller, dict(CONTROLLER, max_unpublished_attempts=2))
            return after_apply(state, inventory)
        with patch.object(cluster_install.owner_workers, "after_apply", side_effect=change), \
             self.assertRaisesRegex(ValueError, "changed during apply; run apply again"):
            self.apply(full=True)
        self.assertEqual((self.cluster.state / "deployed.json").read_text(), record)

    def test_a_state_of_an_earlier_release_needs_a_full_apply(self):
        state = self.cluster.state
        self.apply()
        self.hosts.calls.clear()
        # An earlier release kept the flat runtime record and copies of the inputs in the state.
        write_json(state / "deployed.json", RELEASE)
        copies = [state / name for name in cluster_install.EARLIER_INPUTS]
        for path in copies:
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("{}")
        write_json(state / "worker-input-cache.json", {})
        base = ["--deployment", str(self.deployment), "--state-root", str(self.root / "state"), "--allow-dirty"]
        with patch.object(cluster, "StaticCluster", return_value=self.cluster), patch.object(cluster.os, "umask"):
            for argv in (["status"], ["apply", str(self.root / "release")], ["services", "cache"], ["drain", "worker-a"],
                         ["owner", "list"], ["remove", "worker-a", str(self.root / "release")]):
                with self.subTest(argv=argv), self.assertRaisesRegex(SystemExit, "cluster: the state is from an earlier "
                                                                     "release; run apply --full"):
                    cluster.entrypoint(base + argv)
            # The readers give the same message, also on the path of a provider adapter.
            with self.assertRaisesRegex(ValueError, "earlier release; run apply --full"):
                cluster_install.reconcile(self.cluster, self.root / "release", grow=True)
            with self.assertRaisesRegex(ValueError, "earlier release; run apply --full"):
                cluster_install.deployed_release(state)
            cluster.main(base + ["check", "--offline", "--release", str(self.root / "release")])
            # The worker input cache limits are in cluster.json now.
            with self.assertRaisesRegex(SystemExit, "worker-input-cache.json holds worker input cache limits.*cluster.json"):
                cluster.entrypoint(base + ["apply", "--full", str(self.root / "release")])
            self.assertEqual(self.hosts.calls, [])
            (state / "worker-input-cache.json").unlink()
            cluster.main(base + ["apply", "--full", str(self.root / "release")])
        self.assertEqual(json.loads((state / "deployed.json").read_text())["release"], self.runtime)
        self.assertEqual([path for path in copies if path.exists()], [])
        self.assertFalse((state / "services/observer").exists())

    def test_stale_staging_directories_go_at_the_next_apply(self):
        stale = self.cluster.state / "configure-crashed/controller/credentials"
        stale.mkdir(parents=True)
        (stale / "github-client-secret").write_text("client-secret-value\n")
        self.apply()
        self.assertFalse((self.cluster.state / "configure-crashed").exists())

    def test_services_and_drain_need_the_configured_inventory(self):
        import services
        membership = self.control_cluster()
        membership.drain(self.cluster, "worker-a")
        reloads = len(self.reloads)
        value = self.control_document()
        value["nodes"]["worker-d"] = dict(value["nodes"]["worker-b"], instance_id=uuid(50), public_ipv4="198.51.100.50",
                                          overlay_ipv4="10.79.0.50", private_ipv4="10.0.0.50")
        self.write(value)
        for command in (lambda: services.cache(self.cluster), lambda: services.observer(self.cluster),
                        lambda: membership.drain(self.cluster, "worker-b"), lambda: membership.undrain(self.cluster, "worker-a")):
            with self.assertRaisesRegex(ValueError, "inventory of .* differs from the installed one; run apply first"):
                command()
        self.assertEqual(len(self.reloads), reloads)

    def test_an_observer_refresh_needs_its_token_before_any_host_changes(self):
        write_json(self.deployment / "observer.json", dict(listen="127.0.0.1:8099", projects=["example"]))
        with patch.dict("os.environ", {}, clear=True):
            self.cluster.secrets = cluster.Secrets(None)
        with self.assertRaisesRegex(ValueError, "needs the secret observer-token"):
            self.apply()
        self.assertEqual(self.hosts.calls, [])

    def test_a_secret_comes_from_its_variable_or_the_directory(self):
        secrets = self.root / "secrets"
        secrets.mkdir(mode=0o700)
        (secrets / "bucket-credentials.json").write_text('{"access_key": "a", "secret_key": "s"}')
        (secrets / "bucket-credentials.json").chmod(0o600)
        # A directory behind a link is resolved; the file itself must not be a link.
        link = self.root / "secrets-link"
        link.symlink_to(secrets)
        self.assertEqual(cluster.Secrets(link).read("bucket-credentials.json"), b'{"access_key": "a", "secret_key": "s"}')
        (secrets / "linked").symlink_to(secrets / "bucket-credentials.json")
        with self.assertRaisesRegex(ValueError, "linked must be a private"):
            cluster.Secrets(link).read("linked")
        variable = cluster_install.deployment.secret_variable("bucket-credentials.json")
        self.assertEqual(variable, "CUENCA_SECRET_BUCKET_CREDENTIALS_JSON")
        with patch.dict(cluster_install.deployment.ENVIRONMENT, {variable: b"value"}):
            self.assertEqual(cluster.Secrets(None).read("bucket-credentials.json"), b"value")
            self.assertEqual(cluster.Secrets(secrets).read("bucket-credentials.json"), b"value")
            with self.assertRaisesRegex(ValueError, "bucket-credentials.json is too large"):
                cluster.Secrets(None).read("bucket-credentials.json", 4)
            with self.assertRaisesRegex(ValueError, "needs the secret observer-token: .*CUENCA_SECRET_OBSERVER_TOKEN"):
                cluster.Secrets(None).read("observer-token")
            # The check of the sources reads no value. It refuses a secret in both sources.
            with patch.object(cluster_install.deployment.Path, "read_bytes", side_effect=AssertionError("read")):
                cluster.Secrets(None).check(["bucket-credentials.json"])
                with self.assertRaisesRegex(ValueError, "in the environment and in the secrets directory"):
                    cluster.Secrets(secrets).check(["bucket-credentials.json"])
        # Each secret variable names a secret of secrets.json and has a value.
        for environment in ({"CUENCA_SECRET_BUCKET_CREDENTIALS": b"value"}, {variable: b"\n"}):
            with patch.dict(cluster_install.deployment.ENVIRONMENT, environment), \
                    self.assertRaisesRegex(ValueError, "names no secret of secrets.json, or it is empty"):
                cluster.Deployment(self.deployment)

    def test_a_command_takes_the_secret_variables_before_any_child_process(self):
        program = ("import os, subprocess, sys; sys.path.insert(0, sys.argv[1]); import cluster; "
                   "print(cluster.Secrets(None).read('github-client-secret').decode(), 'CUENCA_SECRET_GITHUB_CLIENT_SECRET' in os.environ, "
                   "flush=True); subprocess.run([sys.executable, '-c', 'import os; print(sorted(os.environ))'])")
        environment = {key: value for key, value in os.environ.items() if key != "CUENCA_SECRETS"}
        result = subprocess.run([sys.executable, "-c", program, str(ROOT / "scripts")], capture_output=True, text=True, check=True,
                                env=dict(environment, CUENCA_SECRET_GITHUB_CLIENT_SECRET="client-secret-value"))
        own, child = result.stdout.splitlines()
        self.assertEqual(own, "client-secret-value False")
        self.assertNotIn("CUENCA_SECRET_", child)

    def test_a_directory_outside_git_needs_allow_dirty(self):
        self.cluster.deployment.allow_dirty = False
        with self.assertRaisesRegex(ValueError, "not inside a Git work tree"):
            self.apply()
        self.assertEqual(self.hosts.calls, [])

    def test_offline_check_finds_missing_secret_names_and_unsafe_secret_files(self):
        write_json(self.deployment / "observer.json", dict(listen="127.0.0.1:8099", projects=["example"]))
        policy = copy.deepcopy(POLICY)
        policy["access"]["observer"] = dict(projects=["example"])
        write_json(self.policy, policy)
        with self.assertRaisesRegex(ValueError, "does not list.*: observer-token"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        names = ["bucket-credentials.json", "observer-token"]
        write_json(self.deployment / "secrets.json", dict(version=1, secrets=names))
        self.assertEqual(cluster_install.check(self.cluster, self.root / "release", remote=False)["secrets"], names)
        # With a secrets directory, every listed secret must be there and private.
        secrets = self.root / "secrets"
        secrets.mkdir(mode=0o700)
        self.cluster.secrets = cluster.Secrets(secrets)
        with self.assertRaisesRegex(ValueError, "no bucket-credentials.json"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        for name in names:
            (secrets / name).write_text("value")
            (secrets / name).chmod(0o600)
        cluster_install.check(self.cluster, self.root / "release", remote=False)
        (secrets / "observer-token").chmod(0o644)
        with self.assertRaisesRegex(ValueError, "observer-token must be a private"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        (secrets / "observer-token").chmod(0o600)
        secrets.chmod(0o755)
        with self.assertRaisesRegex(ValueError, "secrets directory must be private"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        secrets.chmod(0o700)
        # The observer's projects must be the policy observer's.
        write_json(self.deployment / "observer.json", dict(listen="127.0.0.1:8099", projects=["other"]))
        with self.assertRaisesRegex(ValueError, "does not cover the projects other"):
            cluster_install.check(self.cluster, self.root / "release", remote=False)
        self.assertEqual(self.hosts.calls, [])

    def test_a_browser_login_installs_the_client_secret_from_the_secrets_directory(self):
        policy = copy.deepcopy(POLICY)
        policy["access"]["observer"] = dict(projects=["example"])
        policy["access"]["github_login"] = dict(client_id="Iv23liExampleClient0", principal="ci", session_seconds=43200,
                                                users={"583231": dict(projects=["example"], dashboard=True)},
                                                browser=dict(callback_url="https://dashboard.example.org/auth/callback"))
        write_json(self.policy, policy)
        with self.assertRaisesRegex(ValueError, "needs the secret github-client-secret: give --secrets"):
            self.apply()
        self.assertEqual(self.hosts.calls, [])
        secrets = self.root / "secrets"
        secrets.mkdir(mode=0o700)
        (secrets / "github-client-secret").write_text("client-secret-value\n")
        (secrets / "github-client-secret").chmod(0o600)
        write_json(secrets / "bucket-credentials.json", dict(access_key='fixture-key', secret_key='fixture-secret'))
        (secrets / "bucket-credentials.json").chmod(0o600)
        self.cluster.secrets = cluster.Secrets(secrets)
        self.apply()
        control = self.hosts.payloads["control"]
        self.assertEqual(control["controller/credentials/github-client-secret"], b"client-secret-value\n")
        self.assertFalse((self.cluster.state / "credentials/github-client-secret").exists())
        self.assertIn("github-client-secret", cluster.Deployment(self.deployment).needed_secrets())

    def test_the_full_installation_forgets_a_removed_worker(self):
        self.apply()
        value = document()
        del value["nodes"]["external-c"]
        self.write(value)
        self.hosts.calls.clear()
        self.apply(full=True)
        state = self.cluster.state
        self.assertNotIn("external-c", json.loads((state / "wireguard-public-keys.json").read_text()))
        self.assertNotIn("external-c", json.loads((state / cluster_install.CERTIFICATES).read_text()))
        for name in ("head", "worker-a", "worker-b"):
            self.assertNotIn("external-c/", self.hosts.payloads[name]["trust.json"].decode(), name)
        # The departed host is not contacted: removal never needs the cooperation of its administrator.
        self.assertEqual(self.hosts.commands("external-c"), [])

    def test_hosts_download_the_runtime_from_the_release_url_without_a_local_archive(self):
        release = dict(self.release, archive_url="https://releases.example.org/cuenca/runtime.tar.gz",
                       archive_bytes=123456789)
        self.write_release(release)
        fetched = []
        original = self.hosts.ssh

        def ssh(node, argv, **kwargs):
            if argv[:3] == ["docker", "image", "inspect"]:
                raise subprocess.CalledProcessError(1, argv)
            if argv[:2] == ["python3", "-c"] and argv[2] == (ROOT / "host/runtime_fetch.py").read_text():
                request = json.loads(kwargs["input"])
                fetched.append((self.hosts.names[node["public_ipv4"]], request))
                return subprocess.CompletedProcess(argv, 0, json.dumps(dict(
                    version=1, verified=True, image=request["image"], architecture=request["architecture"],
                    sha256=request["sha256"], bytes=request["bytes"], downloaded=True)))
            return original(node, argv, **kwargs)
        self.cluster.ssh = ssh
        self.assertFalse((self.root / "release/runtime.tar").exists())
        self.apply()
        # Only the head prepares sources and runs the runtime image in Docker.
        self.assertEqual(sorted(name for name, _ in fetched), ["head"])
        request = fetched[0][1]
        self.assertEqual({k: request[k] for k in ("url", "sha256", "bytes", "image", "architecture")},
                         dict(url=release["archive_url"], sha256=release["archive_sha256"], bytes=123456789,
                              image=release["image"], architecture="amd64"))
        for name, payload in self.hosts.payloads.items():
            if name == "control":
                continue
            # The head verified the archive while it loaded the image; the payload holds no archive.
            self.assertNotIn("runtime_preloaded", json.loads(payload["config.json"]))
            self.assertNotIn("runtime.tar", payload)
        # A receipt for another image fails the installation before any service changes.
        self.hosts.installs.clear()

        def wrong(node, argv, **kwargs):
            result = ssh(node, argv, **kwargs)
            if argv[:2] == ["python3", "-c"] and argv[2] == (ROOT / "host/runtime_fetch.py").read_text():
                result.stdout = result.stdout.replace(release["image"], "sha256:" + "c" * 64)
            return result
        self.cluster.ssh = wrong
        with self.assertRaisesRegex(ValueError, "receipt differs"):
            self.apply(full=True)
        self.assertEqual(self.hosts.installs, [])

    def test_release_archive_url_must_be_pinned_https(self):
        for changes, message in ((dict(archive_url="http://releases.example.org/runtime.tar.gz", archive_bytes=1), "HTTPS"),
                                 (dict(archive_url="https://user:pw@releases.example.org/r.tar", archive_bytes=1), "credentials"),
                                 (dict(archive_url="https://releases.example.org/r.tar"), "archive_bytes"),
                                 (dict(archive_url="https://releases.example.org/r.tar", archive_bytes=1, archive_sha256="x"), "archive_sha256"),
                                 (dict(architecture="sparc"), "architecture")):
            with self.subTest(message=message):
                (self.root / "release/release.json").write_text(json.dumps(dict(RELEASE, **changes)))
                with self.assertRaisesRegex(ValueError, message):
                    cluster_install.load_release(self.root / "release", self.cluster.deployment)

    def test_without_url_or_local_archive_the_missing_runtime_fails_before_installation(self):
        original = self.hosts.ssh
        self.cluster.ssh = lambda node, argv, **kw: ((_ for _ in ()).throw(subprocess.CalledProcessError(1, argv))
                                                     if argv[:2] == ["docker", "image"] else original(node, argv, **kw))
        with self.assertRaisesRegex(ValueError, "no verified archive"):
            self.apply()
        self.assertEqual(self.hosts.installs, [])


class CommandFailureTests(unittest.TestCase):
    def test_a_failed_command_shows_its_last_line_and_not_its_command_line(self):
        with self.assertRaises(subprocess.CalledProcessError) as raised:
            cluster_install.run(["sh", "-c", "echo progress >&2; echo 'step failed: the cause' >&2; exit 4", "program-source"],
                                capture_output=True, text=True)
        self.assertEqual(cluster_install.describe(raised.exception), "sh exited with status 4: step failed: the cause")
        with self.assertRaises(subprocess.TimeoutExpired) as raised:
            cluster_install.run(["sleep", "5"], timeout=0.1)
        self.assertEqual(cluster_install.describe(raised.exception), "sleep did not end in 0.1 seconds")
        ssh = ["ssh", "-T", "-o", "BatchMode=yes", "root@192.0.2.7", "python3 -c 'program-source'"]
        failed = subprocess.CalledProcessError(1, ssh, b"", b"cache service deployment failed: the cause\n")
        self.assertEqual(cluster_install.describe(failed),
                         "the command on 192.0.2.7 exited with status 1: cache service deployment failed: the cause")


class NativeHeadPolicyTests(unittest.TestCase):
    """A head with a native profile catalog has no default profile and one store; every policy project is native."""

    def policy(self):
        project = dict(repository="https://github.com/example/rh", toolchain="leanprover/lean4:v4.37.0-rc1")
        return dict(version=1, projects=dict(rh=project, tauceti=project), access=dict(principals={}))

    def test_one_attempt_at_a_time_passes(self):
        cluster_install.check_native_head(self.policy(), dict(role="worker", max_running_attempts=1))
        self.assertEqual(cluster_install.native_projects(self.policy()), ["rh", "tauceti"])

    def test_native_head_runs_one_attempt_at_a_time(self):
        cluster_install.check_native_head(self.policy(), dict(role="worker", max_running_attempts=2))

    def test_every_policy_project_needs_a_profile(self):
        with tempfile.TemporaryDirectory() as temp:
            ops = type("Ops", (), {"native_cache_profile": lambda self: Path(temp).resolve()})()
            with self.assertRaisesRegex(ValueError, "projects differ.*rh, tauceti"):
                cluster_install.native_catalog(ops, self.policy(), TABLE)


class ProviderIndependenceTests(unittest.TestCase):
    def test_static_cluster_imports_no_provider_module(self):
        code = ("import sys; sys.path[:0] = [%r, %r]\nimport cluster, cluster_install, services\n"
                "loaded = {'fleet', 'boto3'} & set(sys.modules)\n"
                "assert not loaded, loaded\n") % (str(ROOT / "scripts"), str(ROOT / "host"))
        result = subprocess.run([sys.executable, "-I", "-c", code], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_static_installation_runs_without_provider_modules(self):
        # A complete installation and a repeated one, in a fresh interpreter.
        code = ("import sys; sys.path[:0] = [%r]\nimport unittest, test_cluster, test_services\n"
                "names = ['test_first_apply_installs_every_node_with_per_role_secrets',\n"
                "         'test_repeat_apply_adds_a_worker_without_reinstalling_and_keeps_an_absent_external_worker']\n"
                "result = unittest.TextTestRunner(stream=open('/dev/null', 'w')).run(unittest.TestSuite(\n"
                "    [test_cluster.StaticClusterTests(name) for name in names]\n"
                "    + [test_services.ServiceTests('test_observer_gets_only_observation_credentials_and_refreshes_after_membership_changes')]))\n"
                "assert result.wasSuccessful(), result.failures + result.errors\n"
                "loaded = {'fleet', 'boto3'} & set(sys.modules)\n"
                "assert not loaded, loaded\n") % str(ROOT / "tests")
        result = subprocess.run([sys.executable, "-I", "-c", code], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_command_entrypoint_reports_errors_without_a_traceback(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "cluster.json"
            path.write_text(json.dumps(document(version=7)))
            # The command sets a private umask for the operator's process; keep it out of the test process.
            with patch.object(cluster.os, "umask") as umask, \
                 self.assertRaisesRegex(SystemExit, "cluster: cluster inventory: version must be 1"):
                cluster.entrypoint(["--deployment", tmp, "--state-root", tmp, "inventory"])
            umask.assert_called_once_with(0o077)


if __name__ == "__main__":
    unittest.main()
