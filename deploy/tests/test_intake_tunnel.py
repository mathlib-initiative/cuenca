import base64
import hashlib
import io
import json
import re
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]/'host'))
import intake_tunnel_install as tunnel


def config():
    return dict(hostname='build.example.org', tunnel_id='11111111-1111-4111-8111-111111111111',
                account_id='a'*32, architecture='amd64')


def credentials():
    return dict(AccountTag='a'*32, TunnelID=config()['tunnel_id'], TunnelSecret=base64.b64encode(b's'*32).decode())


class TunnelTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(); self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.runner = Mock(return_value=SimpleNamespace(returncode=0, stdout=b'cloudflared version 2026.11.2 (test)\n'))
        self.unit = self.root/'unit'; self.receipt = self.root/'receipt'

    def test_only_exact_hostname_and_intake_path_reach_loopback(self):
        value = json.loads(tunnel.configuration(config()))
        self.assertEqual(value['ingress'], [{'hostname': 'build.example.org', 'path': r'^/v1/(repo-builds|sessions|auth)(/.*)?$',
            'service': 'http://127.0.0.1:8097', 'originRequest': {'connectTimeout': '5s'}}, {'service': 'http_status:404'}])
        for path in ('/v1/repo-builds', '/v1/repo-builds/request/log', '/v1/sessions', '/v1/sessions/fix-1', '/v1/auth/config', '/v1/auth/device/poll'):
            self.assertIsNotNone(re.fullmatch(tunnel.ROUTE, path))
        for path in ('/v1/observation/builds', '/v1/workspaces', '/v1/authentication', '/healthz'):
            self.assertIsNone(re.fullmatch(tunnel.ROUTE, path))
        self.assertEqual(value['metrics'], '127.0.0.1:20247')
        self.assertNotIn('warp-routing', value)
        unit = tunnel.unit(Path('/opt/release')).decode()
        for required in ('DynamicUser=yes', 'LoadCredential=', '--no-autoupdate', 'NoNewPrivileges=yes', 'CapabilityBoundingSet='):
            self.assertIn(required, unit)
        self.assertNotIn(credentials()['TunnelSecret'], unit)
        self.assertNotIn('--token', unit)

    def test_identity_and_credentials_are_strict(self):
        tunnel.validate(config(), credentials())
        for updates in ({'hostname': '*.example.org'}, {'hostname': 'example.org\nservice: ssh://localhost'},
                        {'hostname': 'https://example.org'}, {'architecture': 'other'}, {'account_id': 'b'*32}):
            with self.subTest(updates=updates), self.assertRaises(ValueError):
                tunnel.validate(dict(config(), **updates), credentials())
        for changes in ({'TunnelID': '22222222-2222-4222-8222-222222222222'}, {'TunnelSecret': 'bad'}, {'extra': 'x'}):
            with self.assertRaises(ValueError): tunnel.validate(config(), dict(credentials(), **changes))

    def test_activation_receipt_last_and_repeat_does_not_restart(self):
        desired = dict(release='new', connector_ready=True)
        def ready(runner): self.assertFalse(self.receipt.exists())
        tunnel.activate(self.unit, self.receipt, b'new unit', desired, self.runner, ready)
        self.assertEqual(json.loads(self.receipt.read_bytes()), desired)
        self.runner.reset_mock()
        tunnel.activate(self.unit, self.receipt, b'new unit', desired, self.runner, lambda runner: None)
        commands = [call.args[0] for call in self.runner.call_args_list]
        self.assertIn(['systemctl', 'start', tunnel.SERVICE], commands)
        self.assertNotIn(['systemctl', 'restart', tunnel.SERVICE], commands)

    def test_failed_readiness_restores_previous_unit_and_receipt(self):
        self.unit.write_bytes(b'old unit'); self.receipt.write_bytes(b'old receipt')
        def fail(runner): raise RuntimeError('private connector detail')
        with self.assertRaisesRegex(RuntimeError, 'previous connector configuration restored') as caught:
            tunnel.activate(self.unit, self.receipt, b'new unit', {'release': 'new'}, self.runner, fail)
        self.assertNotIn('private', str(caught.exception))
        self.assertEqual(self.unit.read_bytes(), b'old unit'); self.assertEqual(self.receipt.read_bytes(), b'old receipt')
        commands = [call.args[0] for call in self.runner.call_args_list]
        self.assertEqual(commands[-1], ['systemctl', 'start', tunnel.SERVICE])
        self.assertTrue(all(tunnel.SERVICE in command or command == ['systemctl', 'daemon-reload'] for command in commands))

    def test_first_failed_install_removes_unit_and_keeps_inactive(self):
        def run(args, **kwargs):
            return SimpleNamespace(returncode=3 if args[1] in ('is-active','is-enabled') else 0)
        runner=Mock(side_effect=run)
        with self.assertRaises(RuntimeError):
            tunnel.activate(self.unit, self.receipt, b'new', {}, runner, Mock(side_effect=RuntimeError()))
        self.assertFalse(self.unit.exists()); self.assertFalse(self.receipt.exists())
        self.assertNotIn(['systemctl', 'start', tunnel.SERVICE], [call.args[0] for call in runner.call_args_list])

    def test_install_verifies_binary_before_activation_and_hides_secrets(self):
        (self.root/'etc/systemd/system').mkdir(parents=True)
        data=b'fixture binary'; digest=hashlib.sha256(data).hexdigest()
        payload=dict(version=1, config=config(), credentials=credentials())
        with patch.object(tunnel, 'ASSETS', {'amd64': (len(data), digest)}), patch.object(tunnel.platform, 'machine', return_value='x86_64'), patch.object(tunnel, 'get_status', return_value=401):
            receipt=tunnel.install(payload, io.BytesIO(data), self.root, self.runner, lambda runner: None)
            self.assertTrue(receipt['connector_ready']); self.assertFalse(receipt['public_https_verified'])
            self.assertEqual(receipt['binary_sha256'], digest)
            self.assertNotIn(credentials()['TunnelSecret'], json.dumps(receipt))
            self.assertNotIn(credentials()['TunnelSecret'], str(self.runner.call_args_list))
            self.assertEqual((self.root/'etc/cuenca-intake-tunnel/credentials.json').stat().st_mode & 0o777, 0o600)
            self.runner.reset_mock()
            with self.assertRaisesRegex(ValueError, 'checksum'):
                tunnel.install(payload, io.BytesIO(b'x'*len(data)), self.root, self.runner, lambda runner: None)
            self.runner.assert_not_called()

    def test_refuses_credential_rotation_before_service_changes(self):
        private=self.root/'etc/cuenca-intake-tunnel'; private.mkdir(parents=True)
        (private/'credentials.json').write_bytes(tunnel.canonical(dict(credentials(), TunnelSecret=base64.b64encode(b'z'*32).decode())))
        with patch.object(tunnel.platform, 'machine', return_value='x86_64'), patch.object(tunnel, 'get_status', return_value=401):
            with self.assertRaisesRegex(ValueError, 'rotation'):
                tunnel.install(dict(version=1, config=config(), credentials=credentials()), io.BytesIO(), self.root, self.runner)
        self.runner.assert_not_called()

    def test_symlink_and_writable_existing_files_are_rejected(self):
        target=self.root/'real'; target.write_bytes(b'hello'); self.unit.symlink_to(target)
        with self.assertRaises(ValueError): tunnel.write(self.unit, b'replaced', 0o644)
        self.unit.unlink(); self.unit.write_bytes(b'hello'); self.unit.chmod(0o666)
        with self.assertRaises(ValueError): tunnel.read_owned(self.unit)


if __name__ == '__main__': unittest.main()
