#!/usr/bin/env python3
"""Check and install the prerequisites of a supported host dedicated to Cuenca.

Every node runs this program before its first installation, whatever its role and
whoever provisioned it. The operator runs it over SSH as one self-contained
program; it reads no deployment file and needs no provider metadata or cloud-init.

A head or a worker (`--role host`, the default) needs Docker and the data image,
and the image must leave a fixed margin of free space (check_disk). The control node (`--role control`) runs the controller
and the cache service as systemd services (host/control_install.py). It needs
no Docker, no data image and no space for a runtime, only a small floor of
CPUs, memory and free space on /var/lib.
"""

import argparse
import ipaddress
import json
import os
from pathlib import Path
import platform
import shutil
import stat
import subprocess
import sys
from uuid import UUID


GIB = 1024**3
MIB = 1024**2
# The free space that the data image must leave on its filesystem: one more runtime
# (13 GiB), one more toolchain with its temporary files (12 GiB), the journal (4 GiB)
# and 3 GiB spare. The other users of that disk do not grow with the disk, so the
# margin is fixed.
DATA_DISK_MARGIN_BYTES = 32 * GIB
# The software folder (/opt/cuenca/software) holds one runtime, with its archive while
# it unpacks, and each toolchain with its temporary files. A host without a data image
# keeps the space of one runtime free on /var/lib. /var/tmp holds the image archive.
RUNTIME_BYTES = 13 * GIB
TOOLCHAIN_BYTES = 12 * GIB
RUNTIME_ARCHIVE_BYTES = 3 * GIB
# What a later installation writes as root on the filesystem of a full data
# image: the runtime archive of the payload and a small slack. The build user
# installs the software and keeps the installed software when it lacks space
# (software.py).
INSTALL_BYTES = RUNTIME_ARCHIVE_BYTES + 2 * GIB
DATA_IMAGE = Path('/var/lib/cuenca-data.img')
HOST_CONFIG = Path('/etc/cuenca/config.json')
PACKAGES = (
    'ca-certificates', 'docker.io', 'docker-cli', 'wireguard-tools', 'nftables',
    'btrfs-progs', 'python3', 'python3-venv', 'curl', 'git', 'zstd', 'jq', 'openssl',
)
MACHINES = {'x86_64': 'amd64', 'aarch64': 'arm64'}
CONTROL_PACKAGES = ('ca-certificates', 'wireguard-tools', 'nftables', 'python3', 'curl', 'openssl')
CONTROL_CPUS = 2
CONTROL_MEMORY_BYTES = 4 * GIB
CONTROL_FREE_BYTES = 20 * GIB
CONTROL_STATE = Path('/var/lib/cuenca-control')
STATE_ON_ROOT_DISK = Path('/etc/cuenca-control/state-on-root-disk')
# The ephemeral TCP ports of the build workers and the build coordinator: the Linux default range.
# The firewall of a build machine accepts them from the overlay (cluster_install.firewall).
WORKER_PORTS = (32768, 60999)
PORT_RANGE = Path('/proc/sys/net/ipv4/ip_local_port_range')
# The receipt of the control installation names its identity (host/control_install.py).
CONTROL_RECEIPT = Path('/etc/cuenca-control/install.json')


def packages():
    release = platform.freedesktop_os_release()
    if (release.get('ID'), release.get('VERSION_ID')) == ('ubuntu', '26.04'):
        # Ubuntu includes the Docker CLI in docker.io.
        return tuple(p for p in PACKAGES if p != 'docker-cli') + ('apparmor',)
    return PACKAGES


def memory_bytes():
    for line in Path('/proc/meminfo').read_text().splitlines():
        if line.startswith('MemTotal:'):
            return int(line.split()[1]) * 1024
    raise ValueError('cannot determine host memory')


def data_allocation(data_bytes, image=DATA_IMAGE):
    """Bytes that the data image still needs from the filesystem that holds it.

    An existing image can be sparse: its holes need free space.
    """
    if not data_bytes:
        return 0
    try:
        info = image.lstat()
    except FileNotFoundError:
        return data_bytes
    if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_size != data_bytes:
        raise ValueError(f'existing {image} must be a root-owned file of the requested size')
    return max(0, data_bytes - info.st_blocks * 512)


def check_disk(data_bytes, image=DATA_IMAGE, toolchains=1):
    """Check that the data image leaves DATA_DISK_MARGIN_BYTES free on its filesystem, and report the free space.

    An image that still needs space must leave DATA_DISK_MARGIN_BYTES free
    after it. The software folder, Docker, the journal and /var/tmp then use
    that margin. A full image takes no more space: an installation then needs
    only INSTALL_BYTES free, the space that it writes as root. The report
    gives the free space; it is the margin that is left.
    A host without a data image needs RUNTIME_BYTES free on that filesystem.
    Always, the software folder on another filesystem needs the runtime and the
    `toolchains` toolchains, and /var/tmp on another filesystem the image archive.
    """
    gib = lambda value: round(value / GIB, 1)
    parent = image.parent
    to_reserve = data_allocation(data_bytes, image)
    free = shutil.disk_usage(parent).free
    free_after = free - to_reserve
    if not data_bytes and free < RUNTIME_BYTES:
        raise ValueError(f'{parent} needs {RUNTIME_BYTES / GIB:.1f} GiB free for deployment, has {free / GIB:.1f} GiB')
    if data_bytes and to_reserve == 0 and free < INSTALL_BYTES:
        raise ValueError(f'{parent} has {gib(free)} GiB free beside the data image {image}; an installation needs '
                         f'{INSTALL_BYTES // GIB} GiB; remove other files from that filesystem')
    if to_reserve > 0 and free_after < DATA_DISK_MARGIN_BYTES:
        largest = max(0, (free + data_bytes - to_reserve - DATA_DISK_MARGIN_BYTES) // GIB)
        raise ValueError(f'data image {image} ({data_bytes // GIB} GiB) leaves {gib(max(0, free_after))} GiB free on {parent}; '
                         f'{DATA_DISK_MARGIN_BYTES // GIB} GiB must stay free for runtime images, toolchains and logs; '
                         f'set data_gib to {largest} or less')
    others = {}
    for path, amount in ((Path('/opt'), RUNTIME_BYTES + toolchains * TOOLCHAIN_BYTES), (Path('/var/tmp'), RUNTIME_ARCHIVE_BYTES)):
        device = path.stat().st_dev
        if device != parent.stat().st_dev:
            known, required = others.get(device, (path, 0))
            others[device] = (known, required + amount)
    for path, required in others.values():
        available = shutil.disk_usage(path).free
        if available < required:
            raise ValueError(f'{path} needs {required / GIB:.1f} GiB free for deployment, has {available / GIB:.1f} GiB')
    return dict(path=str(parent), free_gib=gib(free), to_reserve_gib=gib(to_reserve), free_after_gib=gib(free_after),
                margin_gib=gib(DATA_DISK_MARGIN_BYTES))


def check_identity(expected, config=None):
    """Refuse a host that already holds another Cuenca installation.

    A configured host records its installation identity in its host configuration.
    A wrong address or a reused machine in the inventory then fails here, before
    any package, credential or service changes.
    """
    try:
        UUID(expected)
    except (TypeError, ValueError):
        raise ValueError('instance-id must be a UUID') from None
    config = HOST_CONFIG if config is None else config
    try:
        installed = json.loads(config.read_text())
    except FileNotFoundError:
        return
    except (OSError, ValueError):
        raise ValueError(f'{config} exists but is not readable host configuration') from None
    if not isinstance(installed, dict) or installed.get('instance_id') != expected:
        raise ValueError('this host holds another Cuenca installation; remove it or correct the inventory')


def check_system(architecture):
    """The operating system checks of every role."""
    if os.geteuid() != 0:
        raise ValueError('host preparation requires root')
    machine = MACHINES.get(platform.machine())
    if platform.system() != 'Linux' or machine is None or sys.maxsize < 2**32:
        raise ValueError(f'host preparation requires 64-bit Linux {architecture}')
    if machine != architecture:
        raise ValueError(f'host preparation requires Linux {architecture}; the runtime release has that architecture')
    release = platform.freedesktop_os_release()
    if (release.get('ID'), release.get('VERSION_ID')) not in {('debian', '13'), ('ubuntu', '26.04')}:
        raise ValueError('host preparation requires Debian 13 or Ubuntu 26.04')
    if release.get('ID') == 'ubuntu' and machine != 'amd64':
        raise ValueError('Ubuntu host preparation requires Linux amd64')
    if not Path('/run/systemd/system').is_dir() or not Path('/sys/fs/cgroup/cgroup.controllers').is_file():
        raise ValueError('host preparation requires systemd and cgroup v2')


def check_control_identity(expected, config=None, receipt=None):
    """Refuse a control node that holds a host installation or another control installation."""
    try:
        UUID(expected)
    except (TypeError, ValueError):
        raise ValueError('instance-id must be a UUID') from None
    config = HOST_CONFIG if config is None else config
    receipt = CONTROL_RECEIPT if receipt is None else receipt
    if os.path.lexists(config):
        raise ValueError(f'this host holds a host service installation ({config}); a control node runs none')
    try:
        installed = json.loads(receipt.read_text())
    except FileNotFoundError:
        return
    except (OSError, ValueError):
        raise ValueError(f'{receipt} exists but is not a readable control installation receipt') from None
    if not isinstance(installed, dict) or installed.get('instance_id') != expected:
        raise ValueError('this host holds another Cuenca control installation; remove it or correct the inventory')


def check_state_mount(state, marker):
    if not os.path.ismount(state) and not marker.exists():
        raise ValueError(f'{state} is not a mount point; mount the state volume there (docs/operators/operations.md)')


def check_ssh(connection, cidrs, port):
    """Compare the connection seen by sshd with the proposed input rules."""
    fields = connection.split()
    if len(fields) != 4:
        raise ValueError('cannot determine the SSH client address and server port from SSH_CONNECTION')
    source, _, _, local_port = fields
    if local_port != str(port) or not any(ipaddress.ip_address(source) in ipaddress.IPv4Network(c) for c in cidrs):
        raise ValueError(f'the firewall would block SSH from {source} to port {local_port}; check SSH sources and port')


def control_preflight(args, installing):
    check_system(args.architecture)
    if len(os.sched_getaffinity(0)) < CONTROL_CPUS:
        raise ValueError(f'a control node needs at least {CONTROL_CPUS} CPUs')
    # The kernel keeps part of the memory: a machine with 4 GB reports about 3.8 GiB.
    if memory_bytes() < CONTROL_MEMORY_BYTES * 7 // 8:
        raise ValueError(f'a control node needs at least {CONTROL_MEMORY_BYTES // GIB} GiB of memory')
    check_control_identity(args.instance_id)
    check_state_mount(CONTROL_STATE, STATE_ON_ROOT_DISK)
    free = shutil.disk_usage(CONTROL_STATE.parent).free
    if installing and free < CONTROL_FREE_BYTES:
        raise ValueError(f'/var/lib needs {CONTROL_FREE_BYTES / GIB:.1f} GiB free for a control node, has {free / GIB:.1f} GiB')
    path = CONTROL_STATE if CONTROL_STATE.exists() else CONTROL_STATE.parent
    usage = shutil.disk_usage(path)
    return dict(path=str(path), total_bytes=usage.total, free_bytes=usage.free, free_gib=round(usage.free / GIB, 1))


def preflight(args, *, installing=True):
    if getattr(args, 'ssh_cidr', None):
        check_ssh(os.environ.get('SSH_CONNECTION', ''), args.ssh_cidr, args.ssh_port)
    if getattr(args, 'role', 'host') == 'control':
        return control_preflight(args, installing)
    check_system(args.architecture)
    available_cpus = len(os.sched_getaffinity(0))
    if not 1 <= args.cpus <= available_cpus:
        raise ValueError(f'cpus must be between 1 and {available_cpus}')
    available_memory_mb = memory_bytes() // MIB
    if not 1024 <= args.memory_mb <= available_memory_mb:
        raise ValueError(f'memory-mb must be between 1024 and {available_memory_mb}')
    if args.data_gib < 0:
        raise ValueError('data-gib must be 0 (no data filesystem) or positive')
    data_bytes = args.data_gib * GIB
    if args.min_free_bytes <= 0 or (data_bytes and args.min_free_bytes >= data_bytes):
        raise ValueError('min-free-bytes must be positive and below the data filesystem size')
    check_identity(args.instance_id)
    low, high = (int(value) for value in PORT_RANGE.read_text().split())
    if low < WORKER_PORTS[0] or high > WORKER_PORTS[1]:
        raise ValueError(f'net.ipv4.ip_local_port_range must be within {WORKER_PORTS[0]}-{WORKER_PORTS[1]}, '
                         'the ports that the firewall opens to the overlay for the build workers')
    if installing:
        return check_disk(data_bytes, toolchains=args.toolchains)


def required_packages(args):
    return CONTROL_PACKAGES if getattr(args, 'role', 'host') == 'control' else packages()


def missing_packages(required=None):
    required = packages() if required is None else required
    status = subprocess.run(['dpkg-query', '-W', '-f=${db:Status-Status}\n', *required],
                            capture_output=True, text=True)
    if status.returncode == 0 and status.stdout.splitlines() == ['installed'] * len(required):
        return []
    installed = subprocess.run(['dpkg-query', '-W', '-f=${Package} ${db:Status-Status}\n', *required],
                               capture_output=True, text=True).stdout.splitlines()
    present = {line.split()[0] for line in installed if line.endswith(' installed')}
    return [package for package in required if package not in present] or list(required)


def check(args):
    """Report readiness without installing or starting anything. A host also reports its disk (check_disk)."""
    disk = preflight(args, installing=not getattr(args, 'existing', False))
    missing = missing_packages(required_packages(args))
    report = dict(ready=not missing, missing_packages=missing)
    if disk is not None:
        report["disk"] = disk
    # Connecting to a socket-activated daemon would start it during a read-only check.
    if (getattr(args, 'head', False) and shutil.which('docker')
            and subprocess.run(['systemctl', 'is-active', '--quiet', 'docker.service']).returncode == 0):
        status = subprocess.run(['docker', '--host', 'unix:///var/run/docker.sock', 'info', '--format',
                                 '{{json .DriverStatus}}'], capture_output=True, text=True, check=True)
        report["docker_driver_status"] = json.loads(status.stdout)
    return report


def bootstrap(args):
    preflight(args)
    required = required_packages(args)
    status = subprocess.run(['dpkg-query', '-W', '-f=${db:Status-Status}\n', *required],
                            capture_output=True, text=True)
    if status.returncode or status.stdout.splitlines() != ['installed'] * len(required):
        env = dict(os.environ, DEBIAN_FRONTEND='noninteractive')
        subprocess.run(['apt-get', 'update'], check=True, env=env)
        subprocess.run(['apt-get', 'install', '-y', '--no-upgrade', '--no-install-recommends', *required],
                       check=True, env=env)
    if getattr(args, 'role', 'host') == 'control':
        # The control node runs no Docker.
        return
    subprocess.run(['systemctl', 'enable', '--now', 'docker.service'], check=True)
    # Debian's Docker uses the systemd driver by default with cgroup v2.
    docker = subprocess.run(['docker', '--host', 'unix:///var/run/docker.sock', 'info', '--format',
                             '{{.CgroupDriver}}'], check=True, capture_output=True, text=True)
    if docker.stdout.strip() != 'systemd':
        raise ValueError('the local Docker service must use its systemd cgroup driver')


def arguments(node, architecture, check_only=False, toolchains=1):
    """The command-line arguments of this program for one inventory node, with the count of pinned toolchains."""
    options = ['--check'] if check_only else []
    if 'ssh_host_key' in node:
        options += ['--ssh-port', str(node.get('ssh_port', 22))]
        for cidr in node['operator_cidrs']:
            options += ['--ssh-cidr', cidr]
    if check_only and 'preparation' in node:
        options.append('--head')
    if node.get('role') == 'control':
        return (['--role', 'control', '--dedicated-host', '--instance-id', node['instance_id'], '--architecture', architecture]
                + options)
    return (['--dedicated-host', '--instance-id', node['instance_id'], '--architecture', architecture,
             '--cpus', str(node['cpus']), '--memory-mb', str(node['memory_mb']),
             '--data-gib', str(node.get('data_gib', 0)), '--min-free-bytes', str(node['min_free_bytes']),
             '--toolchains', str(toolchains)]
            + options)


def main(argv=None):
    roles = ('host', 'control')
    # The role decides which budget arguments are required.
    selector = argparse.ArgumentParser(add_help=False)
    selector.add_argument('--role', choices=roles, default='host')
    host = selector.parse_known_args(argv)[0].role == 'host'
    parser = argparse.ArgumentParser(description=__doc__)
    # Without --role the arguments are exactly those of a host.
    parser.add_argument('--role', choices=roles, default=argparse.SUPPRESS,
                        help='host (default): a head or a worker; control: the control node')
    parser.add_argument('--dedicated-host', action='store_true', required=True,
                        help='confirm the trusted host is dedicated to Cuenca')
    parser.add_argument('--instance-id', required=True, help='installation identity from the inventory')
    parser.add_argument('--architecture', required=True, choices=sorted(set(MACHINES.values())),
                        help='architecture of the runtime release')
    parser.add_argument('--ssh-cidr', action='append')
    parser.add_argument('--ssh-port', type=int, default=22)
    parser.add_argument('--head', action='store_true')
    parser.add_argument('--existing', action='store_true', help='check without a new software installation')
    parser.add_argument('--cpus', required=host, type=int)
    parser.add_argument('--memory-mb', required=host, type=int)
    parser.add_argument('--data-gib', required=host, type=int)
    parser.add_argument('--min-free-bytes', required=host, type=int)
    parser.add_argument('--toolchains', type=int, default=1, help='count of pinned toolchains in the software folder')
    parser.add_argument('--check', action='store_true', help='report readiness; install nothing')
    args = parser.parse_args(argv)
    try:
        if args.check:
            print(json.dumps(check(args), sort_keys=True))
        else:
            bootstrap(args)
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(f'host preparation: {error}')


if __name__ == '__main__':
    main()
