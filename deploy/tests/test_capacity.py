"""Fleet size and full-capacity host settings."""
import unittest

from test_deployment import identity, inventory, load
import cluster_install
native_executor = load("native_executor_for_capacity", "host/native_executor.py")


class FleetSizeTests(unittest.TestCase):
    def test_inventory_can_exceed_the_worker_limit_of_one_build(self):
        nodes = inventory()
        for number in range(21, 147):
            nodes["worker-%d" % number] = dict(nodes["worker-01"], public_ipv4="192.0.2.%d" % number, instance_id=identity(number),
                                               private_ipv4="10.78.0.%d" % number, overlay_ipv4="10.79.0.%d" % number)
        self.assertEqual(len(cluster_install.validate_inventory(nodes)), 129)
        keys = {name: "%043d=" % index for index, name in enumerate(nodes)}
        config = cluster_install.wireguard("head", nodes, keys)
        self.assertEqual(config.count("[Peer]"), 128)
        self.assertIn("AllowedIPs = 10.79.0.146/32", config)
        nodes["worker-146"]["overlay_ipv4"] = nodes["worker-01"]["overlay_ipv4"]
        with self.assertRaisesRegex(ValueError, "duplicate address"):
            cluster_install.validate_inventory(nodes)


class HostCapacityTests(unittest.TestCase):
    def test_worker_supervisor_has_no_swap(self):
        config = dict(inventory()["worker-01"], image="sha256:" + "a" * 64, cache_key="e" * 64, memory_mb=29696, source_toolchain="pin")
        unit = native_executor.unit(config, "host")
        self.assertIn("MemoryMax=29696M\nMemorySwapMax=0\n", unit)


if __name__ == "__main__":
    unittest.main()


if __name__ == "__main__":
    unittest.main()
