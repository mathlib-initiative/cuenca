import subprocess
import unittest
from test_deployment import load

balance = load("data_balance", "host/data_balance.py")

GIB = 1 << 30


class Usage:
    """btrfs filesystem usage and balance on a filesystem of size bytes; each balance step frees what gains gives."""

    def __init__(self, size, unallocated, gains=None):
        self.size, self.unallocated, self.gains, self.balances = size, unallocated, gains or {}, []

    def __call__(self, args, **kwargs):
        if args[:3] == ["btrfs", "filesystem", "usage"]:
            out = f"Overall:\n    Device size:\t\t{self.size}\n    Device allocated:\t\t0\n    Device unallocated:\t\t{self.unallocated}\n"
            return subprocess.CompletedProcess(args, 0, out, "")
        step = int(args[3].split("=")[1])
        self.balances.append(step)
        self.unallocated += self.gains.get(step, 0)
        return subprocess.CompletedProcess(args, 0, "", "")


class DataBalanceTests(unittest.TestCase):
    """The balance service keeps the unallocated space at the reserve, with the cheapest steps."""

    def test_enough_unallocated_space_needs_no_balance(self):
        usage = Usage(498 * GIB, 40 * GIB)
        self.assertEqual(balance.keep_reserve("/m", usage), 0)
        self.assertEqual(usage.balances, [])

    def test_the_balance_stops_at_the_first_step_that_gives_the_reserve(self):
        usage = Usage(498 * GIB, 2 * GIB, {0: 1 * GIB, 10: 1 * GIB, 25: 140 * GIB, 50: 140 * GIB})
        self.assertEqual(balance.keep_reserve("/m", usage), 0)
        self.assertEqual(usage.balances, [0, 10, 25])

    def test_a_full_filesystem_fails_after_every_step(self):
        usage = Usage(498 * GIB, 2 * GIB)
        self.assertEqual(balance.keep_reserve("/m", usage), 1)
        self.assertEqual(usage.balances, [0, 10, 25, 50, 75])

    def test_a_small_filesystem_has_a_smaller_reserve(self):
        self.assertEqual(balance.reserve(498 * GIB), 32 * GIB)
        self.assertEqual(balance.reserve(80 * GIB), 10 * GIB)
        usage = Usage(80 * GIB, 11 * GIB)
        self.assertEqual(balance.keep_reserve("/m", usage), 0)
        self.assertEqual(usage.balances, [])


if __name__ == "__main__":
    unittest.main()
