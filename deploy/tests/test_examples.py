from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
"""The template deployment repository passes the checks of the commands that read it."""
import ipaddress
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import tomllib
import unittest

ROOT = Path(__file__).resolve().parents[1]
TEMPLATE = ROOT.parent / "examples/deployment"
EXAMPLE = TEMPLATE / "example"
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "scripts"))
import build_observer  # noqa: E402
import cluster  # noqa: E402
import cluster_install  # noqa: E402
import contracts  # noqa: E402
import deployment  # noqa: E402
import intake_tunnel_install  # noqa: E402
import launch  # noqa: E402
import native_cache_config  # noqa: E402
import cache_service_config  # noqa: E402
import publisher_fleet  # noqa: E402
import services  # noqa: E402
from test_cluster import KEY, MANIFEST_URL, RELEASE, write_release  # noqa: E402

PLACEHOLDER = re.compile(r"REPLACE_WITH_[A-Z0-9_]+")
# The operator's value for each placeholder, as the deployment guide describes it. The release
# pin is the SHA-256 of the release directory's manifest.json; materialize() sets it.
VALUES = {
    "REPLACE_WITH_TOOLCHAIN_HOST": "releases.example.org",
    "REPLACE_WITH_TOOLCHAIN_RC1_SHA256": "c" * 64,
    "REPLACE_WITH_TOOLCHAIN_RC2_SHA256": "d" * 64,
    "REPLACE_WITH_TOOLCHAIN_RC1_COMMIT": "c" * 40,
    "REPLACE_WITH_TOOLCHAIN_RC2_COMMIT": "d" * 40,
    "REPLACE_WITH_VERIFIED_SSH_ED25519_HOST_KEY": KEY,


    "REPLACE_WITH_MANIFEST_URL": MANIFEST_URL,
    "REPLACE_WITH_MANIFEST_SHA256": None,
    "REPLACE_WITH_R2_ACCOUNT_ID": "0123456789abcdef0123456789abcdef",
    "REPLACE_WITH_R2_BUCKET": "example-cache",
    "REPLACE_WITH_PUBLIC_R2_BUCKET": "example-public-cache",
    "REPLACE_WITH_GITHUB_APP_CLIENT_ID": "Iv23liExampleClient0",
}


def replace(text, values=VALUES):
    unknown = set(PLACEHOLDER.findall(text)) - values.keys()
    if unknown:
        raise AssertionError("undocumented placeholders: %s" % sorted(unknown))
    return PLACEHOLDER.sub(lambda match: values[match.group()], text)


def example(name, values=VALUES):
    """A JSON file of the template with the operator's values."""
    return json.loads(replace((TEMPLATE / name).read_text(), dict(values, REPLACE_WITH_MANIFEST_SHA256="0" * 64)))


def materialize(target, release_dir):
    """The example cluster directory with the operator's values, pinned to the release directory."""
    values = dict(VALUES, REPLACE_WITH_MANIFEST_SHA256=cluster_install.digest(Path(release_dir) / "manifest.json"))
    for path in sorted(EXAMPLE.rglob("*")):
        destination = target / path.relative_to(EXAMPLE)
        if path.is_dir():
            destination.mkdir(parents=True, exist_ok=True)
        else:
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination.write_text(replace(path.read_text(), values))
    (target / "toolchains.json").write_text(json.dumps(SET))
    return target


def first_cluster(directory, release, source=ROOT.parent / "examples/first-cluster"):
    """Fill the two-host template with public test values, including the real example pin."""
    values = dict(VALUES,
                  REPLACE_WITH_OWNER="example-owner", REPLACE_WITH_REPO="parity",
                  REPLACE_WITH_CONTROL_IP="198.51.100.10", REPLACE_WITH_WORKER_IP="198.51.100.20",
                  REPLACE_WITH_OPERATOR_CIDR="203.0.113.7/32",
                  REPLACE_WITH_CONTROL_UUID="00000000-0000-4000-8000-000000000001",
                  REPLACE_WITH_WORKER_UUID="00000000-0000-4000-8000-000000000002",
                  REPLACE_WITH_STORAGE_ENDPOINT="https://storage.example.org",
                  REPLACE_WITH_PRIVATE_BUCKET="private-cache",
                  REPLACE_WITH_TOOLCHAIN_URL="https://releases.example.org/lean.tar.zst",
                  REPLACE_WITH_MANIFEST_SHA256=cluster_install.digest(release / "manifest.json"))
    shutil.copytree(source, directory)
    for path in directory.rglob("*.json"):
        path.write_text(replace(path.read_text(), values))
    table = directory / "toolchains.json"
    data = json.loads(table.read_text())
    pin = (ROOT.parent / "examples/lean-library/lean-toolchain").read_text().strip()
    data["toolchains"][pin]["amd64"]["bytes"] = 1234
    table.write_text(json.dumps(data))


class FirstClusterTest(unittest.TestCase):
    def test_two_hosts_one_private_store(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            release = root / "release"
            write_release(release)
            directory = root / "first"
            first_cluster(directory, release)
            argv = [sys.executable, "-B", str(ROOT / "scripts/cluster.py"), "--deployment", str(directory),
                    "--state-root", str(root / "state"), "check", "--offline", "--release", str(release)]
            result = subprocess.run(argv, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads(result.stdout)
            self.assertEqual(report["nodes"], ["control", "head-1"])
            self.assertEqual(report["heads"], ["head-1"])
            self.assertEqual(report["secrets"], ["bucket-credentials.json"])
            cache = json.loads((directory / "cache-service.json").read_text())
            self.assertEqual(cache["projects"]["parity"]["store"], cache["build_records_store"])
            self.assertFalse(cache["stores"][cache["build_records_store"]].get("public"))


class ExampleTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        write_release(root / "release")
        directory = materialize(root / "deployment", root / "release")
        self.release = cluster_install.load_release(root / "release", deployment.Deployment(directory))[0]
        self.inventory = cluster.normalize(example("example/cluster.json"))
        self.control = cluster_install.control_name(self.inventory)
        self.control_node = self.inventory[self.control]
        self.head = cluster_install.head_name(self.inventory)
        self.head_node = self.inventory[self.head]
        self.builds = {name: node for name, node in self.inventory.items() if node["role"] != "control"}
        import identity_fixture
        self.certificates = identity_fixture.machines(sorted(self.builds), self.control)

    def test_every_template_file_has_only_documented_placeholders(self):
        files = sorted(path for path in TEMPLATE.rglob("*") if path.is_file())
        self.assertGreaterEqual(len(files), 12)
        for path in files:
            with self.subTest(path=path.relative_to(TEMPLATE)):
                text = path.read_text()
                if path.suffix == ".json":
                    example(path.relative_to(TEMPLATE))
                else:
                    replace(text)

    def test_the_template_passes_the_offline_check(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            write_release(root / "release")
            directory = materialize(root / "production", root / "release")
            # The command of the template's workflow, in a fresh interpreter.
            argv = [sys.executable, "-B", str(ROOT / "scripts/cluster.py"), "--deployment", str(directory),
                    "--state-root", str(root / "state"), "check", "--offline", "--release", str(root / "release")]
            result = subprocess.run(argv, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads(result.stdout)
            self.assertEqual(report["secrets"], ["bucket-credentials.json", "observer-token", "tunnel-credentials.json"])
            self.assertEqual(report["secrets"], deployment.Deployment(directory).secret_names())
            self.assertNotIn("hosts", report)
            # The unchanged template fails: its placeholders are not values.
            raw = root / "raw"
            shutil.copytree(EXAMPLE, raw)
            argv[argv.index(str(directory))] = str(raw)
            self.assertNotEqual(subprocess.run(argv, capture_output=True, text=True).returncode, 0)

    def test_the_workflow_checks_each_cluster_directory_offline_without_secrets(self):
        workflow = (TEMPLATE / ".github/workflows/check.yml").read_text()
        # Every directory with a cluster.json, with the tools and the release of its own release.json.
        self.assertIn("for inventory in */cluster.json", workflow)
        self.assertIn('"$cluster/release.json"', workflow)
        self.assertIn('cluster --deployment "$cluster" release', workflow)
        self.assertIn("check --offline --release", workflow)
        self.assertNotIn("example", workflow)
        self.assertNotIn("secrets.", workflow)
        self.assertIn("contents: read", workflow)

    def test_inventory_has_no_service_configuration(self):
        self.assertNotIn("controller", example("example/cluster.json"))

    def test_example_workers_keep_a_bounded_input_cache_within_their_data_filesystem(self):
        workers = {name: node for name, node in self.builds.items() if name not in cluster_install.head_names(self.inventory)}
        self.assertTrue(workers)
        self.assertNotIn("worker_input_cache", self.head_node)
        for name, node in workers.items():
            with self.subTest(worker=name):
                limits = contracts.worker_input_cache(node)
                self.assertEqual(set(limits), {"max_bytes", "max_entries", "min_free_bytes"})
                self.assertLessEqual(limits["max_bytes"] + limits["min_free_bytes"], node["data_gib"] * 1024**3)
                # The cache stops writing before it reaches the host's admission reserve.
                self.assertGreater(limits["min_free_bytes"], node["min_free_bytes"])
                args = launch.command(dict(node, image=RELEASE["image"], toolchains=HOST_TABLE), "host")
                self.assertEqual(args[args.index("--input-cache-max-bytes") + 1], str(limits["max_bytes"]))

    def reference(self):
        """The complete policy reference and a release whose toolchain is the reference's."""
        policy = deployment.policy_fields(example("policy-reference.json"))
        return policy, self.release

    def test_first_installation_policy_needs_no_github_app(self):
        # The guide installs the minimal policy first; GitHub login and workload identity come later.
        complete, _ = self.reference()
        policy = deployment.policy_fields(example("example/policy.json"))
        self.assertEqual({name: dict(project, toolchain=None) for name, project in policy["projects"].items()},
                         {name: dict(project, toolchain=None) for name, project in complete["projects"].items()})
        self.assertEqual(policy["access"], {key: value for key, value in complete["access"].items()
                                            if key not in ("github_oidc", "github_login")})
        self.assertFalse(cluster_install.browser_login(policy))
        config = cluster_install.controller_config(policy, example("example/controller.json"), self.inventory, self.release, self.certificates)
        self.assertNotIn("github_client_secret", config["credentials"])

    def test_controller_configuration_comes_from_the_policy_limits_and_inventory(self):
        policy, release = self.reference()
        limits = example("example/controller.json")
        self.assertEqual(set(limits), set(deployment.CONTROLLER_FIELDS))
        config = cluster_install.controller_config(policy, limits, self.inventory, release, self.certificates)
        self.assertEqual(config["policy_file"], "/config/policy.json")
        self.assertEqual(config["toolchains"], TABLE)
        for key, value in limits.items():
            self.assertEqual(config[key], value)
        credentials = config["credentials"]
        self.assertEqual(credentials["principals"], {name: "/config/credentials/principal-" + name
                                                     for name in policy["access"]["principals"]})
        self.assertEqual(set(credentials), {"principals", "github_client_secret"})
        self.assertEqual(credentials["github_client_secret"], "/config/credentials/github-client-secret")
        self.assertEqual({m["name"]: m["instance_id"] for m in config["machines"]},
                         {name: node["instance_id"] for name, node in self.builds.items()})
        self.assertEqual({m["name"]: m["certificate"] for m in config["machines"]},
                         {name: self.certificates[name]["host"] for name in self.builds})
        self.assertEqual(cluster_install.controller_credentials(config), ["principal-ci"])
        for name, project in policy["projects"].items():
            self.assertLessEqual(project["build"]["remote_workers"], len(self.builds))
        view = cluster_install.host_projects(policy)
        self.assertEqual(set(view["projects"]), set(policy["projects"]))
        self.assertEqual(cluster_install.controller_config(policy, limits, self.inventory, self.release, self.certificates)["toolchains"], TABLE)
        for reserved in ("observer", "cache-publisher"):
            changed = json.loads(json.dumps(policy))
            changed["access"]["principals"][reserved] = dict(projects=["rh"])
            with self.subTest(reserved=reserved), self.assertRaisesRegex(ValueError, "internal"):
                cluster_install.controller_config(changed, limits, self.inventory, release, self.certificates)
        with self.assertRaisesRegex(ValueError, "unknown field"):
            cluster_install.controller_config(policy, dict(limits, principals=[]), self.inventory, release, self.certificates)

    def test_native_cache_profiles_stage_for_the_release(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            write_release(root / "release")
            directory = materialize(root / "production", root / "release")
            catalog = native_cache_config.load_operator_catalog(directory / "native-cache-profiles", CACHE_KEY,
                                                                ["rh", "tauceti"])
            staged = native_cache_config.stage(directory / "native-cache-profiles/rh", root / "staged",
                                               CACHE_KEY, "rh")
        self.assertEqual({name: profile["mathlib_cache_directory"] for name, (_, profile) in catalog.items()},
                         {"rh": "/state/artifact-cache/mathlib-rh/" + CACHE_KEY, "tauceti": "/state/artifact-cache/mathlib-tauceti/" + CACHE_KEY})
        self.assertEqual(staged["directory"], "/state/native-lake-cache/" + CACHE_KEY)
        self.assertEqual(staged["service"], native_cache_config.SERVICE)

    def test_cache_service_serves_the_profile_readers_and_installs_for_the_fleet(self):
        service = cache_service_config.validate_service(example("example/cache-service.json"))
        # The read gateway listens on the control node's overlay address, where the heads' Lake reads
        # artifacts; installed profiles pin this reader configuration.
        self.assertEqual(service["listen"].split(":")[0], self.control_node["overlay_ipv4"])
        policy = deployment.policy_fields(example("example/policy.json"))
        origin = "http://%s/" % service["listen"]
        for project in policy["projects"]:
            readers = tomllib.loads((EXAMPLE / "native-cache-profiles" / project / "config.toml").read_text())["cache"]["service"]
            self.assertTrue(all(r[field].startswith(origin) for r in readers for field in ("artifactEndpoint", "revisionEndpoint")))
            # Each profile names its project's repository scope.
            profile = example("example/native-cache-profiles/%s/profile.json" % project)
            self.assertEqual("https://github.com/" + profile["scope"], policy["projects"][project]["repository"])
        network = ipaddress.IPv4Network(service["allow_cidr"])
        self.assertTrue(all(ipaddress.IPv4Address(n["overlay_ipv4"]) in network for n in self.inventory.values()))
        # The cache service projects are exactly the controller projects, each under its repository scope.
        self.assertEqual(set(service["projects"]), set(cluster_install.native_projects(policy)))
        for name, entry in service["projects"].items():
            self.assertEqual("https://github.com/" + entry["scope"], policy["projects"][name]["repository"])
        upload = cache_service_config.operator_policy(service)
        self.assertEqual(set(upload), {"version", "destinations"})
        config = publisher_fleet.inventory_config(service, self.inventory, self.control, self.release, self.certificates)
        self.assertEqual(config["controller"], dict(url="https://127.0.0.1:8095", certificate=self.certificates[self.control]["controller"]))
        # The export API listens on loopback, apart from the read gateway on the overlay address, on a
        # reserved port that is not the dashboard's default.
        self.assertEqual(config["export_listen"], "127.0.0.1:8101")
        self.assertIn(8101, contracts.CONTROL_PORTS)
        # The example listeners of the read gateway and the observer take no reserved port.
        for listen in (service["listen"], example("example/observer.json")["listen"]):
            self.assertNotIn(int(listen.rpartition(":")[2]), contracts.CONTROL_PORTS)
        self.assertEqual(set(config["hosts"]), set(self.builds))
        self.assertEqual(config["heads"], [self.head])
        self.assertEqual(config["profiles"], native_cache_config.CONTAINER_ROOT)

    def test_public_api_tunnel_forwards_to_the_controller(self):
        unit = (ROOT / "host/systemd/control/cuenca-controller.service").read_text()
        args = next(line for line in unit.splitlines() if line.startswith("ExecStart=")).split()
        self.assertEqual("http://" + args[args.index("--public-listen") + 1], intake_tunnel_install.ORIGIN)
        intake_tunnel_install.check_hostname(example("example/intake.json")["hostname"])

    def test_observer_configuration(self):
        config = services.observer_config(example("example/observer.json"), self.inventory, self.certificates)
        policy = example("example/policy.json")
        self.assertEqual(set(config["projects"]), set(policy["access"]["observer"]["projects"]))
        self.assertNotIn("intake_url", config)
        self.assertEqual(config["controller"]["url"], "https://127.0.0.1:8095")
        self.assertEqual({m["name"] for m in config["machines"]}, set(self.builds))
        build_observer.validate(config)


if __name__ == "__main__":
    unittest.main()
