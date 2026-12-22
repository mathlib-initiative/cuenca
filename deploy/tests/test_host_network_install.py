"""The firewall handoff restores Docker's chains on an idle host."""
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import call, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import configure


class HostNetworkInstallTests(unittest.TestCase):
    def test_docker_restarts_only_after_an_active_nftables_handoff(self):
        probe = ['systemctl', 'is-active', '--quiet', 'nftables.service']
        units = ('cuenca-firewall.service', 'wg-quick@cuenca.service')
        for status, docker in ((0, ('docker.service',)), (3, ()), (4, ())):
            with self.subTest(status=status), patch.object(configure.subprocess, 'run') as run:
                run.return_value = subprocess.CompletedProcess(probe, status)
                configure.activate_host_network()
                self.assertEqual(run.call_args_list, [
                    call(('systemctl', 'enable', *units), check=True),
                    call(probe),
                    call(('systemctl', 'disable', '--now', 'nftables.service'), check=True),
                    call(('systemctl', 'restart', *units, *docker), check=True),
                ])
