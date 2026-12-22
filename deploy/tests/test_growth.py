"""Peer growth keeps active endpoints and running services."""
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'host'))
sys.path.insert(0, str(ROOT / 'tests'))
import configure
import identity_fixture

OWN = identity_fixture.certificate('host', 'worker')
HEAD = identity_fixture.certificate('host', 'a')
NEW_HEAD = identity_fixture.certificate('host', 'b')
GONE = identity_fixture.certificate('host', 'gone')


def trust(*heads):
    """A worker's trust: its own certificate as admin and each (name, certificate) as head."""
    return json.dumps([dict(name='worker/host', role='admin', certificate=OWN)]
                      + [dict(name=name + '/host', role='head', certificate=pem) for name, pem in heads])


class GrowthTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.dest, self.payload = self.root / 'etc', self.root / 'payload'
        (self.dest / 'identity').mkdir(parents=True)
        self.payload.mkdir()
        (self.dest / 'identity/key.pem').write_text('key')
        (self.dest / 'identity/cert.pem').write_text(OWN)
        for d in (self.dest, self.payload):
            (d / 'config.json').write_text(json.dumps({'role': 'worker'}))
            (d / 'release.json').write_text('{"image":"fixed"}')
        (self.payload / 'wireguard.conf').write_text('[Interface]\nPrivateKey = @PRIVATE_KEY@\n[Peer]\nAllowedIPs = 10.79.0.20/32\n')
        (self.payload / 'firewall.nft').write_text('rules')
        self.key = self.root / 'key'
        self.key.write_text('private')

    def grow(self, removed=(), routes=frozenset({'10.79.0.20/32'})):
        real = Path

        def mapped(path):
            return {'/etc/cuenca': self.dest, '/etc/wireguard/cuenca.key': self.key}.get(str(path)) or real(path)
        with patch.object(configure, 'Path', side_effect=mapped), \
                patch.object(configure, 'run') as run, patch.object(configure.subprocess, 'check_output', return_value=b'wg config'), \
                patch.object(configure, 'installed_peer_routes', return_value=set(routes)), \
                patch.object(configure, 'write'), patch.object(configure.os, 'chown'), \
                patch.object(configure, 'IDENTITY', self.dest / 'identity'), patch.object(configure, 'TRUST', self.dest / 'trust.json'), \
                patch.object(configure, 'WIREGUARD_DIR', str(self.dest)):
            configure.grow_peers(self.payload, removed)
        return [c.args for c in run.call_args_list]

    def test_endpoints_are_additive(self):
        old = {'a': {'url': 'https://10.79.0.10:8090', 'certificate': HEAD}}
        configure.additive(old, dict(old, b={'url': 'https://10.79.0.11:8090', 'certificate': NEW_HEAD}))
        for changed in ({}, {'a': {'url': 'https://10.79.0.12:8090', 'certificate': HEAD}},
                        {'a': {'url': 'https://10.79.0.10:8090', 'certificate': NEW_HEAD}}):
            with self.assertRaises(ValueError):
                configure.additive(old, changed)

    def test_peer_growth_keeps_services_running_after_a_release_change(self):
        (self.dest / 'peers.json').write_text('{"a":{"url":"https://10.79.0.10:8090"}}')
        (self.dest / 'trust.json').write_text(trust(('a', HEAD)))
        # The worker installed the software of a later release itself; the installed record is older.
        (self.dest / 'release.json').write_text('{"image":"sha256:' + 'a' * 64 + '"}')
        (self.payload / 'release.json').write_text('{"image":"sha256:' + 'b' * 64 + '"}')
        (self.payload / 'peers.json').write_text('{"a":{"url":"https://10.79.0.10:8090"},"b":{"url":"https://10.79.0.11:8090"}}')
        (self.payload / 'trust.json').write_text(trust(('a', HEAD), ('b', NEW_HEAD)))
        (self.payload / 'wireguard.conf').write_text('[Interface]\nPrivateKey = @PRIVATE_KEY@\n[Peer]\nAllowedIPs = 10.79.0.20/32\n'
                                                     '[Peer]\nAllowedIPs = 10.79.0.23/32\n')
        installed = (self.dest / 'trust.json').stat().st_ino
        calls = self.grow()
        commands = [args[0] for args in calls]
        self.assertNotIn('systemctl', commands)
        self.assertNotIn('docker', commands)
        self.assertIn('wg', commands)
        self.assertIn(('ip', '-4', 'route', 'replace', '10.79.0.20/32', 'dev', 'cuenca'), calls)
        self.assertIn(('ip', '-4', 'route', 'replace', '10.79.0.23/32', 'dev', 'cuenca'), calls)
        self.assertEqual(json.loads((self.dest / 'peers.json').read_text())['b']['url'], 'https://10.79.0.11:8090')
        # The host service reads the new trust for its next connection: a new file took the old one's name.
        written = self.dest / 'trust.json'
        self.assertEqual({(e['name'], e['role']) for e in json.loads(written.read_text())},
                         {('worker/host', 'admin'), ('a/host', 'head'), ('b/host', 'head')})
        self.assertNotEqual(written.stat().st_ino, installed)
        self.assertEqual(written.stat().st_mode & 0o777, 0o644)
        self.assertEqual(sorted(path.name for path in self.dest.iterdir() if path.name.startswith('.')), [])

    def test_a_removal_drops_only_the_named_peer(self):
        (self.dest / 'peers.json').write_text('{"a":{"url":"https://10.79.0.10:8090"},"gone":{"url":"https://10.79.0.30:8090"}}')
        (self.payload / 'peers.json').write_text('{"a":{"url":"https://10.79.0.10:8090"}}')
        (self.dest / 'trust.json').write_text(trust(('a', HEAD), ('gone', GONE)))
        (self.payload / 'trust.json').write_text(trust(('a', HEAD)))
        # Without the removal, a missing peer is refused.
        with self.assertRaisesRegex(ValueError, 'cannot remove'):
            self.grow()
        calls = self.grow(['gone'], {'10.79.0.20/32', '10.79.0.30/32'})
        self.assertEqual(sorted(json.loads((self.dest / 'peers.json').read_text())), ['a'])
        self.assertEqual([e['name'] for e in json.loads((self.dest / 'trust.json').read_text())], ['worker/host', 'a/host'])
        self.assertIn(('ip', '-4', 'route', 'del', '10.79.0.30/32', 'dev', 'cuenca'), calls)
        self.assertNotIn('systemctl', [args[0] for args in calls])

    def test_growth_replaces_the_trust_file_and_refuses_a_foreign_identity(self):
        (self.dest / 'peers.json').write_text('{}')
        (self.payload / 'peers.json').write_text('{}')
        (self.dest / 'trust.json').write_text(trust(('a', HEAD)))
        # A payload that gives the role admin to another certificate than the machine's own is refused.
        (self.payload / 'trust.json').write_text(json.dumps([dict(name='worker/host', role='admin', certificate=HEAD)]))
        with self.assertRaisesRegex(ValueError, 'admin'):
            self.grow()
        self.assertEqual((self.dest / 'trust.json').read_text(), trust(('a', HEAD)))
        # A new certificate of an existing machine replaces the old one.
        (self.payload / 'trust.json').write_text(trust(('a', NEW_HEAD)))
        self.grow()
        self.assertEqual(json.loads((self.dest / 'trust.json').read_text()), json.loads(trust(('a', NEW_HEAD))))


if __name__ == "__main__":
    unittest.main()
