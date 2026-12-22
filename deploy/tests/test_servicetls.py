"""The Python side of the service identities: certificates, trust files, and calls to a real host service."""
import datetime
import json
import os
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.error

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "host"))
sys.path.insert(0, str(ROOT / "tests"))
import identity_fixture  # noqa: E402
import servicetls  # noqa: E402
from toolchain_fixture import HOST_TABLE  # noqa: E402


class Certificates(unittest.TestCase):
    def test_the_end_of_validity_and_the_structure_of_a_trust_file(self):
        pem = identity_fixture.certificate("host", "machine", days=200)
        end = servicetls.not_after(pem)
        self.assertLess(abs(end - datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(days=200)),
                        datetime.timedelta(hours=1))
        for bad in ("", "text", pem + pem, pem.replace("CERTIFICATE", "PRIVATE KEY"), pem.replace("M", "!", 1)):
            with self.subTest(bad=bad[:40]), self.assertRaises(ValueError):
                servicetls.not_after(bad)
        entry = dict(name="w/host", role="admin", certificate=pem)
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / "trust.json"
            for entries in ([entry, dict(entry, name="h/host", role="head")], [dict(entry, role="principal")], [dict(entry, extra=1)]):
                with self.subTest(entries=entries), self.assertRaises(ValueError):
                    servicetls.write_trust(path, entries)
            servicetls.write_trust(path, [entry])
            self.assertEqual((json.loads(path.read_text()), path.stat().st_mode & 0o777), ([entry], 0o644))


class IdentityScript(unittest.TestCase):
    def test_the_identity_is_made_once(self):
        program = identity_fixture.openssl()
        if program is None:
            self.skipTest("needs openssl 3.5 or later")
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp) / "etc" / "identity"
            pem = identity_fixture.make_identity(program, directory)
            key = (directory / "key.pem").read_bytes()
            # Only the owner (root on a machine) reads a new key; the installer gives the group access later.
            self.assertEqual([oct(path.stat().st_mode & 0o777) for path in (directory, directory / "key.pem", directory / "cert.pem")],
                             ["0o700", "0o600", "0o644"])
            self.assertEqual(oct(directory.parent.stat().st_mode & 0o777), "0o755")
            # An identity with the group's access keeps it, the key and the certificate.
            os.chmod(directory / "key.pem", 0o640)
            self.assertEqual(identity_fixture.make_identity(program, directory), pem)
            self.assertEqual(oct((directory / "key.pem").stat().st_mode & 0o777), "0o640")
            # Without its certificate, the identity gets a new certificate of the same key.
            (directory / "cert.pem").unlink()
            self.assertNotEqual(identity_fixture.make_identity(program, directory), pem)
            self.assertEqual((directory / "key.pem").read_bytes(), key)


def free_port():
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


class HostServiceEndToEnd(unittest.TestCase):
    """The real cuenca-host with identities that the installer's openssl commands made, called through servicetls."""

    @classmethod
    def setUpClass(cls):
        cls.openssl = identity_fixture.openssl()
        if cls.openssl is None:
            raise unittest.SkipTest("no openssl 3.5 or later")
        if ssl.OPENSSL_VERSION_INFO < (3, 5):
            raise unittest.SkipTest("Python's OpenSSL is older than 3.5: " + ssl.OPENSSL_VERSION)
        if shutil.which("go") is None:
            raise unittest.SkipTest("no Go toolchain to build cuenca-host")
        cls.temp = tempfile.TemporaryDirectory()
        cls.root = Path(cls.temp.name)
        cls.program = cls.root / "cuenca-host"
        subprocess.run(["go", "build", "-o", str(cls.program), "./cmd/cuenca-host"], cwd=ROOT.parent / "go", check=True,
                       capture_output=True, timeout=600)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def identity(self, name, service="host"):
        directory = self.root / self.id().rsplit(".", 1)[1] / name
        pem = identity_fixture.make_identity(self.openssl, directory, service, "test " + name + " " + service)
        return servicetls.identity(directory), pem

    def setUp(self):
        (self.machine, self.own), (self.head, self.head_pem) = self.identity("machine"), self.identity("head")
        self.trust = self.root / self.id().rsplit(".", 1)[1] / "trust.json"
        servicetls.write_trust(self.trust, [dict(name="machine/host", role="admin", certificate=self.own),
                                            dict(name="head/host", role="head", certificate=self.head_pem)])
        table = self.trust.with_name("toolchains.json")
        table.write_text(json.dumps(HOST_TABLE))
        self.url = "https://127.0.0.1:%d" % free_port()
        # The flags of launch.runtime_command, with the paths of this test.
        self.log = self.trust.with_name("host.log").open("w")
        self.process = subprocess.Popen(
            [str(self.program), "--state", str(self.trust.with_name("state")), "--listen", self.url[len("https://"):],
             "--advertise-host", "127.0.0.1", "--identity-key", str(self.machine[0]), "--identity-certificate", str(self.machine[1]),
             "--trust", str(self.trust), "--toolchains", str(table), "--worker", "/bin/true"],
            stdout=self.log, stderr=subprocess.STDOUT)
        self.addCleanup(self.stop)
        deadline = time.monotonic() + 30
        while True:
            try:
                self.call(self.machine, "/v1/info")
                break
            except OSError:
                if self.process.poll() is not None or time.monotonic() > deadline:
                    self.fail("the host service did not start: " + self.trust.with_name("host.log").read_text()[-2000:])
                time.sleep(0.1)

    def stop(self):
        self.process.terminate()
        self.process.wait(timeout=30)
        self.log.close()

    def call(self, identity, path, receiver=None):
        return servicetls.call(self.url + path, identity=identity, receiver=receiver or self.own, service="host", timeout=10)

    def refused(self, identity, path="/v1/info"):
        """The receiver ends the handshake: no HTTP answer."""
        with self.assertRaises(OSError) as caught:
            self.call(identity, path)
        self.assertNotIsInstance(caught.exception, urllib.error.HTTPError)

    def test_a_caller_in_the_trust_file_is_accepted_and_another_is_refused(self):
        status = self.call(self.machine, "/v1/status")
        self.assertEqual((status["workers"], status["attempts"]), ([], []))
        stranger, _ = self.identity("stranger")
        self.refused(stranger)
        # The caller trusts exactly the receiver's certificate: another one is refused.
        with self.assertRaises(ssl.SSLError):
            self.call(self.machine, "/v1/info", receiver=self.head_pem)
        self.assertEqual(self.process.poll(), None)

    def test_the_activation_probe_reads_the_status_of_a_worker_with_the_role_head(self):
        """owner_workers.ACTIVATION_PROBE as a head runs it, with a fake `wg`, this port and the head's identity."""
        sys.path.insert(0, str(ROOT / "scripts"))
        import owner_workers
        prefix = servicetls.embedded("servicetls")
        self.assertTrue(owner_workers.ACTIVATION_PROBE.startswith(prefix))
        body = owner_workers.ACTIVATION_PROBE[len(prefix):]
        self.assertIn(":8090/", body)
        program = (prefix + "servicetls.HOST_IDENTITY = %r\n" % str(self.head[0].parent)
                   + body.replace(":8090/", ":%s/" % self.url.rsplit(":", 1)[1]))
        tools = self.trust.with_name("bin")
        tools.mkdir()
        (tools / "wg").write_text("#!/bin/sh\nprintf 'private\\tpublic\\t51820\\toff\\n'\n"
                                  "printf 'KEY\\tpsk\\t127.0.0.1:51820\\t127.0.0.1/32\\t%s\\t0\\t0\\toff\\n' \"$(date +%s)\"\n")
        (tools / "wg").chmod(0o755)
        request = dict(public_key="KEY", overlay_ipv4="127.0.0.1", certificate=self.own)
        result = subprocess.run([sys.executable, "-c", program], input=json.dumps(request), capture_output=True, text=True,
                                env=dict(os.environ, PATH=str(tools) + os.pathsep + os.environ["PATH"]), timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr[-2000:])
        receipt = json.loads(result.stdout)
        self.assertEqual(receipt["wireguard"]["allowed_ips"], "127.0.0.1/32")
        self.assertIsInstance(receipt["status"]["info"], dict)
        self.assertIn("max_slots", receipt["status"])


def private_address():
    """This machine's RFC 1918 address, or None: the read gateway of the cache service listens on one."""
    import ipaddress
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as probe:
        try:
            probe.connect(("192.0.2.1", 9))
            address = ipaddress.IPv4Address(probe.getsockname()[0])
        except OSError:
            return None
    networks = [ipaddress.IPv4Network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")]
    return str(address) if any(address in network for network in networks) else None


class ControlServicesEndToEnd(unittest.TestCase):
    """The real cuenca-controller and cuenca-cache with the configuration that the installer writes
    (cluster_install.controller_config, controller_trust, publisher_fleet.inventory_config, export_trust),
    with identities that the installer's openssl commands made. The callers use servicetls."""

    @classmethod
    def setUpClass(cls):
        cls.openssl = identity_fixture.openssl()
        if cls.openssl is None:
            raise unittest.SkipTest("no openssl 3.5 or later")
        if ssl.OPENSSL_VERSION_INFO < (3, 5):
            raise unittest.SkipTest("Python's OpenSSL is older than 3.5: " + ssl.OPENSSL_VERSION)
        if shutil.which("go") is None:
            raise unittest.SkipTest("no Go toolchain to build the control services")
        cls.temp = tempfile.TemporaryDirectory()
        cls.root = Path(cls.temp.name).resolve()
        for program in ("cuenca-controller", "cuenca-cache"):
            subprocess.run(["go", "build", "-o", str(cls.root / program), "./cmd/" + program], cwd=ROOT.parent / "go", check=True,
                           capture_output=True, timeout=600)

    @classmethod
    def tearDownClass(cls):
        cls.temp.cleanup()

    def setUp(self):
        sys.path.insert(0, str(ROOT / "scripts"))
        import cluster_install
        import publisher_fleet
        from toolchain_fixture import SET, TABLE
        self.base = Path(tempfile.mkdtemp(dir=self.root))
        # The identities of the control node and of one build machine.
        self.identities, certificates = {}, {"control": {}, "worker": {}}
        for machine, service in (("control", "controller"), ("control", "cache"), ("control", "observer"), ("worker", "host")):
            directory = self.base / "identity" / service
            certificates[machine][service] = identity_fixture.make_identity(self.openssl, directory, service,
                                                                            "test " + machine + " " + service)
            self.identities[service] = servicetls.identity(directory)
        self.certificates = certificates
        inventory = {"control": dict(role="control", instance_id="00000000-0000-4000-8000-000000000001", overlay_ipv4="10.79.0.9"),
                     "worker": dict(role="worker", instance_id="00000000-0000-4000-8000-000000000002", overlay_ipv4="10.79.0.20")}
        release = dict(toolchains=TABLE, toolchain_set=SET, architecture="amd64", rootfs_url="https://releases.example.org/rootfs.tar.zst",
                       rootfs_sha256="e" * 64, rootfs_bytes=1)
        examples = ROOT.parent / "examples/deployment/example"
        policy = json.loads((examples / "policy.json").read_text())
        self.controller_port, self.export_port = free_port(), free_port()
        self.controller_url = "https://127.0.0.1:%d" % self.controller_port

        # The controller's directory, as control_install installs it, with this test's paths for /config.
        config = self.base / "controller"
        (config / "credentials").mkdir(parents=True)
        (config / "credentials" / "principal-ci").write_text("c" * 64 + "\n")
        (config / "credentials" / "principal-ci").chmod(0o600)
        (config / "policy.json").write_text(json.dumps(policy))
        servicetls.write_trust(config / "trust.json", cluster_install.controller_trust("control", certificates))
        controller = cluster_install.controller_config(policy, json.loads((examples / "controller.json").read_text()),
                                                       inventory, release, certificates)
        controller["cache_service"] = dict(url="https://127.0.0.1:%d" % self.export_port, certificate=certificates["control"]["cache"])
        text = json.dumps(controller).replace('"/config/identity/', '"%s/' % (self.base / "identity/controller"))
        (config / "controller.json").write_text(text.replace('"/config/', '"%s/' % config))
        self.controller = self.start("controller", [str(self.root / "cuenca-controller"), "--config", str(config / "controller.json"),
                                                    "--state", str(self.base / "controller-state"), "--listen", self.controller_url[8:]])
        self.wait(lambda: self.call("controller", self.controller_url + "/v1/status", "controller"), self.controller)

        # The cache service's directory, as publisher_fleet installs it.
        self.address = private_address()
        if self.address is None:
            return
        service = json.loads((examples / "cache-service.json").read_text())
        service.update(listen="%s:%d" % (self.address, free_port()), allow_cidr=self.address + "/32")
        for store in service["stores"].values():
            store["endpoint"] = "https://objects.example.org"
        service["stores"]["public"]["bucket"] = "public-cache"
        service["stores"]["private"]["bucket"] = "private-cache"
        cache = self.base / "cache"
        (cache / "catalog").mkdir(parents=True)
        (cache / "state").mkdir(mode=0o700)
        (cache / "credentials.json").write_text(json.dumps(dict(access_key="a", secret_key="s")))
        (cache / "credentials.json").chmod(0o600)
        servicetls.write_trust(cache / publisher_fleet.EXPORT_TRUST, publisher_fleet.export_trust(certificates, "control"))
        settings = publisher_fleet.inventory_config(service, inventory, "control", release, certificates)
        self.assertEqual((settings["export_listen"], settings["controller"]["url"]), ("127.0.0.1:8101", "https://127.0.0.1:8095"))
        settings.update(export_listen="127.0.0.1:%d" % self.export_port, controller=dict(settings["controller"], url=self.controller_url),
                        state=str(cache / "state"), profiles=str(cache / "catalog"))
        text = json.dumps(settings).replace('"/config/identity/', '"%s/' % (self.base / "identity/cache"))
        (cache / "cache.json").write_text(text.replace('"/config/', '"%s/' % cache))
        self.cache = self.start("cache", [str(self.root / "cuenca-cache"), "serve", "--config", str(cache / "cache.json")])
        self.export_url = "https://127.0.0.1:%d" % self.export_port

    def start(self, name, argv):
        log = (self.base / (name + ".log")).open("w")
        process = subprocess.Popen(argv, stdout=log, stderr=subprocess.STDOUT)

        def stop():
            process.terminate()
            process.wait(timeout=30)
            log.close()
        self.addCleanup(stop)
        process.log = self.base / (name + ".log")
        return process

    def wait(self, call, process, seconds=60):
        deadline = time.monotonic() + seconds
        while True:
            try:
                return call()
            except (OSError, ValueError) as error:
                if process.poll() is not None or time.monotonic() > deadline:
                    self.fail("no answer: %s: %s" % (error, process.log.read_text()[-3000:]))
                time.sleep(0.2)

    def call(self, caller, url, service):
        receiver = self.certificates["control"].get(service) or self.certificates["worker"]["host"]
        return servicetls.call(url, identity=self.identities[caller], receiver=receiver, service=service, timeout=10)

    def code(self, caller, url, service):
        with self.assertRaises(urllib.error.HTTPError) as caught:
            self.call(caller, url, service)
        return caught.exception.code

    def refused(self, caller, url, service):
        with self.assertRaises(OSError) as caught:
            self.call(caller, url, service)
        self.assertNotIsInstance(caught.exception, urllib.error.HTTPError)

    def test_the_private_api_accepts_a_control_service_and_refuses_a_host(self):
        # The observer program reaches the controller with its identity (role observer).
        import build_observer
        token = self.base / "observer-token"
        token.write_text("o" * 64)
        token.chmod(0o600)
        key, certificate = self.identities["observer"]
        observer = build_observer.Observer(dict(
            listen="127.0.0.1:8099", token_file=str(token), projects=["rh"], machines=[],
            identity=dict(key=str(key), certificate=str(certificate)),
            controller=dict(url=self.controller_url, certificate=self.certificates["control"]["controller"])))
        self.assertEqual(observer.queue()["requests"], [])
        self.assertNotIn("error", observer.queue())
        # A host certificate is no caller of the private API.
        self.refused("host", self.controller_url + "/v1/status", "controller")

    def test_the_export_api_accepts_the_controller_and_refuses_another_service(self):
        if self.address is None:
            self.skipTest("no RFC 1918 address for the read gateway of the cache service")
        self.assertEqual(self.wait(lambda: self.code("controller", self.export_url + "/v1/publications/unknown-a1", "cache"), self.cache), 404)
        self.refused("observer", self.export_url + "/v1/publications/unknown-a1", "cache")


if __name__ == "__main__":
    unittest.main()
