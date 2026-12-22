from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
sys.path.insert(0, str(ROOT / "host"))
import control_install  # noqa: E402
import membership  # noqa: E402

# A servicetls module for the programs of the control node, in place of the one that they embed
# (servicetls.embedded): it checks that a call comes with the controller's identity (role admin) and trusts
# the controller's certificate, then sends it over plain HTTP to the fake controller.
SERVICETLS = r'''import json, urllib.request
from pathlib import Path
def identity(directory):
    return (Path(directory) / 'key.pem', Path(directory) / 'cert.pem')
def call(url, method='GET', value=None, *, identity, receiver, service, timeout=30):
    assert service == 'controller' and receiver == identity[1].read_text() == 'controller certificate', (service, receiver)
    assert identity[0].read_text() == 'controller key'
    with urllib.request.urlopen(url.replace('https://', 'http://', 1), timeout=timeout) as response:
        return json.load(response)
'''


def with_test_helper(program):
    """The program with the servicetls module of this test in place of the embedded one."""
    return program.replace(repr((ROOT / "host/servicetls.py").read_text()), repr(SERVICETLS))


class Controller:
    """A controller's private status API whose reload generation moves after `after` requests."""

    def __init__(self, reload, after=None, error=""):
        self.reload, self.after, self.error, self.requests = reload, after, error, 0
        controller = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                controller.requests += 1
                view = dict(machines=[dict(name="m1", draining=True)])
                if controller.reload is not None:
                    view["reload"] = dict(controller.reload)
                    if controller.after is not None and controller.requests > controller.after:
                        view["reload"] = dict(generation=controller.reload["generation"] + 1, error=controller.error)
                body = json.dumps(view).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = "http://127.0.0.1:%d" % self.server.server_address[1]

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class ReloadProgramTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.current = dict(policy_file="/config/policy.json", credentials=dict(principals={}),
                            machines=[dict(name="m1", url="https://10.0.0.2:8090"), dict(name="m2", url="https://10.0.0.3:8090")])
        (self.root / "controller.json").write_text(json.dumps(self.current))
        identity = self.root / "identity"
        identity.mkdir()
        (identity / "key.pem").write_text("controller key")
        (identity / "cert.pem").write_text("controller certificate")
        # The program as it runs on the controller's machine, with this directory, the servicetls of this test,
        # no signal and no ownership change.
        self.program = (with_test_helper(membership.RELOAD).replace("/etc/cuenca-controller", str(self.root))
                        .replace(str(control_install.IDENTITY / "controller"), str(identity))
                        .replace("['systemctl', 'kill', '--signal=HUP', 'cuenca-controller.service']", "['true']")
                        .replace("os.chown(temp, 0, 10002)", "pass"))

    def run_reload(self, controller, new, seconds=10):
        self.addCleanup(controller.close)
        request = dict(controller=new, url=controller.url, seconds=seconds)
        return subprocess.run([sys.executable, "-I", "-c", self.program], input=json.dumps(request),
                              capture_output=True, text=True, timeout=60)

    def drained(self):
        return dict(self.current, machines=[self.current["machines"][0], dict(self.current["machines"][1], drain=True)])

    def installed(self):
        return json.loads((self.root / "controller.json").read_text())

    def test_a_reload_is_confirmed_by_a_new_generation(self):
        result = self.run_reload(Controller(dict(generation=4), after=2), self.drained())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["reload"]["generation"], 5)
        self.assertEqual(self.installed(), self.drained())

    def test_a_refused_reload_puts_the_file_back(self):
        result = self.run_reload(Controller(dict(generation=4), after=2, error="the machine still has work"), self.drained())
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("still has work", result.stderr)
        self.assertEqual(self.installed(), self.current)

    def test_an_unconfirmed_reload_keeps_the_file(self):
        result = self.run_reload(Controller(dict(generation=4)), self.drained(), seconds=2)
        self.assertEqual(result.returncode, 3, result.stderr)
        self.assertEqual(self.installed(), self.drained())

    def test_a_controller_without_reload_reports_changes_nothing(self):
        result = self.run_reload(Controller(None), self.drained())
        self.assertIn("cannot report a reload", result.stderr)
        self.assertEqual(self.installed(), self.current)

    def test_a_reload_only_changes_drain_marks_and_removals(self):
        added = dict(self.current, machines=self.current["machines"] + [dict(name="m3", url="https://10.0.0.4:8090")])
        result = self.run_reload(Controller(dict(generation=0)), added)
        self.assertIn("run apply", result.stderr)
        self.assertEqual(self.installed(), self.current)

    def test_the_status_program_calls_with_the_controllers_identity(self):
        controller = Controller(dict(generation=1))
        self.addCleanup(controller.close)
        program = with_test_helper(membership.STATUS).replace(str(control_install.IDENTITY / "controller"), str(self.root / "identity"))
        result = subprocess.run([sys.executable, "-I", "-c", program, controller.url], capture_output=True, text=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["reload"], dict(generation=1))
        # Another certificate is refused by the helper, as the real one refuses another receiver.
        (self.root / "identity" / "cert.pem").write_text("another certificate")
        result = subprocess.run([sys.executable, "-I", "-c", program, controller.url], capture_output=True, text=True, timeout=60)
        self.assertNotEqual(result.returncode, 0)


if __name__ == "__main__":
    unittest.main()
