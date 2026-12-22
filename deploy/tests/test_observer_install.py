"""The observer installs on the control node as an unprivileged dynamic user with only observation credentials."""
import base64
import io
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import observer_install as install

CREDENTIALS = install.CREDENTIALS


def payload(**changes):
    config = dict(listen='127.0.0.1:8099', projects=['example'], token_file=CREDENTIALS + 'token',
                  identity=dict(key=CREDENTIALS + 'identity-key', certificate=CREDENTIALS + 'identity-certificate'),
                  controller=dict(url='https://127.0.0.1:8095', certificate='controller certificate'),
                  machines=[dict(name='head', role='head', url='https://10.79.0.10:8090', certificate='head certificate'),
                            dict(name='worker-01', role='worker', url='https://10.79.0.20:8090', certificate='worker certificate')])
    value = dict(files={'build_observer.py': base64.b64encode(b'pinned').decode(),
                        'servicetls.py': base64.b64encode(b'helper').decode()}, config=config, token='t' * 64)
    value.update(changes)
    return value


class ObserverInstallTests(unittest.TestCase):
    def test_large_installation_has_a_separate_byte_budget(self):
        value = payload()
        machine = value['config']['machines'][1]
        value['config']['machines'] = [dict(machine, name='worker-%d' % i, certificate='x' * 10240)
                                       for i in range(128)]
        raw = json.dumps(value).encode()
        self.assertGreater(len(raw), 1024 * 1024)
        with patch.object(install.os, 'umask'), patch.object(install.sys, 'stdin') as stream, \
                patch.object(install, 'install', return_value={}) as apply, patch('builtins.print'):
            stream.buffer = io.BytesIO(raw)
            install.main()
            apply.assert_called_once_with(value)
            stream.buffer.seek(0)
            with patch.object(install, 'MAX_INSTALL_BYTES', len(raw) - 1), self.assertRaisesRegex(ValueError, 'exceeds bound'):
                install.main()
            apply.assert_called_once()

    def test_unit_is_a_dynamic_user_without_capabilities_or_host_tokens(self):
        unit = install.unit(Path('/opt/example')).decode()
        self.assertIn('DynamicUser=yes', unit)
        self.assertIn('\nCapabilityBoundingSet=\n', unit)
        self.assertIn('\nAmbientCapabilities=\n', unit)
        self.assertNotIn('User=root', unit)
        self.assertNotIn('CAP_', unit)
        # The dashboard's token and the observer's own identity, never a host's or another service's files.
        loads = [line for line in unit.splitlines() if line.startswith('LoadCredential=')]
        self.assertEqual(loads, ['LoadCredential=token:/etc/cuenca-observer/credentials/token',
                                 'LoadCredential=identity-key:/var/lib/cuenca-control/identity/observer/key.pem',
                                 'LoadCredential=identity-certificate:/var/lib/cuenca-control/identity/observer/cert.pem'])
        self.assertNotIn('/etc/cuenca/credentials', unit)
        self.assertNotIn('ReadWritePaths', unit)
        for hidden in ('/var/lib/cuenca-control', '/etc/cuenca-controller', '/etc/cuenca-cache'):
            self.assertIn('-' + hidden, unit)

    def test_observer_service_is_read_only_without_build_restart_or_tunnel(self):
        unit = install.unit(Path('/opt/example')).decode()
        self.assertIn('ProtectSystem=strict', unit)
        self.assertIn('NoNewPrivileges=yes', unit)
        self.assertNotIn('ExecStop=', unit)
        self.assertNotIn('Requires=cuenca-controller', unit)
        self.assertNotIn('cloudflared', unit)
        self.assertNotIn('tunnel', unit.lower())

    def test_the_payload_holds_the_files_the_token_and_the_configuration_only(self):
        files, token, config = install.check_payload(payload())
        self.assertEqual(files, {'build_observer.py': b'pinned', 'servicetls.py': b'helper'})
        self.assertEqual(token, 't' * 64)
        self.assertEqual(config['identity']['key'], CREDENTIALS + 'identity-key')
        for value in (payload(token='short'), payload(token='t' * 40 + ' x'), payload(files={}),
                      payload(files={'build_observer.py': payload()['files']['build_observer.py']}),
                      payload(extra=1), payload(upstream_token='u' * 64), payload(machine_tokens={'head': 'h' * 64})):
            with self.subTest(value=json.dumps(value)[:120]), self.assertRaises(ValueError):
                install.check_payload(value)

    def test_nonroot_installation_changes_nothing(self):
        calls = []
        with patch.object(install.os, 'geteuid', return_value=1000), self.assertRaisesRegex(ValueError, 'root'):
            install.install(payload(), lambda *a, **k: calls.append(a))
        self.assertEqual(calls, [])


if __name__ == '__main__':
    unittest.main()
