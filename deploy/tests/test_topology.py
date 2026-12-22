"""A worker applies a full signed snapshot, even after missing several deployments."""
import base64
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from test_deployment import identity, inventory
import cluster_install
import identity_fixture
import owner_workers
import topology
import topology_sign


class TopologyTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.state = Path(directory.name)
        self.etc = self.state / 'etc'
        self.etc.mkdir()
        self.nodes = inventory()
        self.name = 'worker-01'
        node = self.nodes[self.name]
        for key in ('private_ipv4', 'private_network'):
            del node[key]
        self.keys = {n: chr(65 + i) * 43 + '=' for i, n in enumerate(self.nodes)}
        self.certs = identity_fixture.machines(['head', self.name, 'new'])
        initial = self.issue()
        self.pin = topology_sign.bootstrap(initial, self.name, self.keys[self.name])
        topology_sign.stage(self.etc, self.pin)
        (self.etc / 'config.json').write_bytes(topology.canonical(node))
        trust = cluster_install.host_trust(self.name, self.nodes, self.certs)
        (self.etc / 'trust.json').write_bytes(topology.canonical(trust))
        self.first = initial['views']['public']
        self.nodes['new'] = dict(self.nodes['head'], instance_id=identity(42), overlay_ipv4='10.79.0.42',
                                 public_ipv4='192.0.2.42', private_ipv4='10.78.0.42')
        self.keys['new'] = 'N' * 43 + '='
        self.second = self.issue()['views']['public']

    def issue(self):
        roster = owner_workers.next_roster(self.state, self.nodes, self.keys, self.certs)
        return topology_sign.issue(self.state, roster, self.nodes, self.keys, self.certs)

    def receipt(self):
        return json.loads((self.etc / 'topology.json').read_bytes())

    def test_partial_failure_retries_and_does_not_advance_early(self):
        def fail(payload, trust):
            self.assertFalse(self.receipt()['complete'])
            self.assertIn('new/host', [e['name'] for e in trust])
            self.assertIn('192.0.2.42:51820', (payload / 'wireguard.conf').read_text())
            self.assertIn('203.0.113.10/32', (payload / 'firewall.nft').read_text())
            raise OSError('interrupted')
        with self.assertRaises(OSError):
            topology.reconcile(self.second, self.etc, fail)
        self.assertFalse(self.receipt()['complete'])
        apply = Mock()
        topology.reconcile(self.second, self.etc, apply)
        topology.reconcile(self.second, self.etc, apply)
        apply.assert_called_once()
        self.assertTrue(self.receipt()['complete'])
        with self.assertRaisesRegex(ValueError, 'stale'):
            topology.reconcile(self.first, self.etc, apply)
        topology_sign.stage(self.state, self.pin)
        with self.assertRaisesRegex(ValueError, 'stale'):
            topology.check_install(self.state, self.etc)

    def test_durable_issuance_and_catch_up_after_removal(self):
        self.assertEqual(self.issue()['views']['public'], self.second)
        self.assertNotIn(b'10.78.', base64.b64decode(self.second['data']))
        del self.nodes['head']
        latest = self.issue()['views']['public']
        self.assertEqual(latest['revision'], 3)
        def install(payload, trust):
            self.assertNotIn('head/host', [e['name'] for e in trust])
            self.assertNotIn('10.79.0.10/32', (payload / 'wireguard.conf').read_text())
        topology.reconcile(latest, self.etc, install)
        self.assertEqual(self.receipt()['revision'], 3)
        (self.state / topology_sign.KEY).unlink()
        with self.assertRaisesRegex(ValueError, 'restore'):
            self.issue()

    def test_superseded_inbox_after_manual_install_is_a_noop(self):
        pending = self.state / "topology.pending"
        pending.write_bytes(topology.canonical(self.first))
        topology.reconcile(self.second, self.etc, Mock())
        with patch.object(topology.os, "fstat", return_value=Mock(st_mode=0o100600, st_uid=10001, st_size=pending.stat().st_size)):
            topology.process(pending, self.etc)
        self.assertEqual(self.receipt()['revision'], 2)

    def test_invalid_signature_and_signed_but_wrong_scope(self):
        apply = Mock()
        with self.assertRaisesRegex(ValueError, 'signature'):
            topology.reconcile(dict(self.second, signature=self.first['signature']), self.etc, apply)
        for field in ('cluster', 'audience', 'ssh_port', 'identity', 'admin', 'revision'):
            view = json.loads(base64.b64decode(self.second['data']))
            if field == 'identity':
                view['members'][self.name]['id'] = identity(99)
            elif field == 'admin':
                view['callers'][0]['role'] = 'admin'
            else:
                view[field] = 1 if field == 'revision' else 'wrong'
            data = topology.canonical(view)
            sig = topology_sign.sign(self.state / topology_sign.KEY, data)
            envelope = dict(self.second, revision=view['revision'], sha256=topology.digest(data),
                            data=base64.b64encode(data), signature=base64.b64encode(sig))
            with self.subTest(field=field), self.assertRaises(ValueError):
                topology.reconcile(envelope, self.etc, apply)
        apply.assert_not_called()
        self.assertEqual(self.receipt()['revision'], 1)
