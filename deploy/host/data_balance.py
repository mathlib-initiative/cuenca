"""Keep unallocated space on the Btrfs data filesystem (cuenca-data-balance.service).

Btrfs gives its space to data and metadata in chunks of about 1 GiB. A chunk
returns to unallocated space only when it is empty, so deleted files leave
partly used chunks. Metadata can grow only into unallocated space, and the
seal of a workspace template on a head needs 16 GiB of it (cuenca-host
--template-min-unallocated-bytes). With too little, file creation fails or no
template is sealed, although the filesystem has free space.

Each run compares the unallocated space with the reserve. Below it, the run
balances with a data usage filter, cheapest first: a balance with -dusage=N
moves the data out of the chunks that are at most N % full and returns those
chunks. It stops at the first step that gives the reserve. It works on the
mounted filesystem while builds run and changes no file. When the last step
leaves less than the reserve, the run fails: the filesystem holds too much
data.
"""
import subprocess
import sys

MOUNT = '/var/lib/cuenca'
# Twice the seal's 16 GiB, so that the builds until the next run keep the
# seal's space. At most an eighth of the device: a small worker filesystem
# needs only room for metadata.
RESERVE_BYTES = 32 << 30
RESERVE_FRACTION = 8
STEPS = (0, 10, 25, 50, 75)


def usage(mount, runner=subprocess.run):
    """The device size and the unallocated space of the filesystem, in bytes."""
    out = runner(['btrfs', 'filesystem', 'usage', '-b', mount], check=True, capture_output=True, text=True).stdout
    values = {}
    for line in out.splitlines():
        key, _, value = line.strip().partition(':')
        if key in ('Device size', 'Device unallocated'):
            values[key] = int(value.split()[0])
    if len(values) != 2:
        raise ValueError('btrfs filesystem usage gave no device size or unallocated space')
    return values['Device size'], values['Device unallocated']


def reserve(size):
    return min(RESERVE_BYTES, size // RESERVE_FRACTION)


def keep_reserve(mount=MOUNT, runner=subprocess.run):
    """Balance until the unallocated space is at least the reserve. Returns the exit status."""
    size, unallocated = usage(mount, runner)
    goal = reserve(size)
    for step in STEPS:
        if unallocated >= goal:
            print(f'unallocated {unallocated >> 20} MiB, reserve {goal >> 20} MiB')
            return 0
        runner(['btrfs', 'balance', 'start', f'-dusage={step}', mount], check=True)
        _, unallocated = usage(mount, runner)
        print(f'balance -dusage={step}: unallocated {unallocated >> 20} MiB')
    if unallocated >= goal:
        return 0
    print(f'unallocated {unallocated >> 20} MiB is below the reserve {goal >> 20} MiB after every balance step',
          file=sys.stderr)
    return 1


if __name__ == '__main__':
    sys.exit(keep_reserve())
