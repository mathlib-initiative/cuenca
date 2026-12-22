"""Prepare the root part of the native supervisors: the build user, Bubblewrap and the units.

The supervisors run as the build user (UID 10001), from the software folder
that this user owns (software.py). Root installs the user account, the pinned
non-setuid Bubblewrap and the unit files, which name no release.

Compiler children run without network in a Bubblewrap sandbox whose root is
the runtime. On a native-cache head, every head Lake process also runs in a
Bubblewrap sandbox without /config, with the shared artifact store as a
read-only overlay lower and a private per-build upper. That sandbox keeps the
host network. It separates admitted, operator-reviewed repositories from each
other; it is not arbitrary-fork admission.
"""
import hashlib
import http.client
import io
import grp
import json
import os
from pathlib import Path
import platform
import pwd
import re
import shutil
import stat
import subprocess
import tarfile
import tempfile

from contracts import BUILD_FILE_LIMIT, BUILD_TASK_LIMIT, BUILD_STACK_LIMIT, LEANTAR_THREAD_STACK, SOFTWARE, attempt_memory_mb

BWRAP_VERSION = '0.12.0'
BWRAP_PACKAGE = '0.12.0-1~deb13u1'
BWRAP_PACKAGES = {
    'amd64': (56876, '70aca4fa8daeacb677ec00e8063eb586f08ae3d94b1f11e684370b5524c43431'),
    'arm64': (54820, 'd1ac1d0d81c815fc15842b9f04fdf414830ed14a0a602bf6344740f90bb36c00'),
}
BINARIES = ('cuenca-host', 'cuenca-build', 'worker', 'stub')
PATH = '/opt/cuenca:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin'
RUNTIME_USER = 'cuenca-runtime'
# The link of the software folder to the installed selection (software.py); its runtime is CURRENT/runtime.
CURRENT = SOFTWARE/'current'
# The Docker image of the runtime has this command. It identifies the runtime
# images that a host loaded (prune_runtimes).
RUNTIME_COMMAND = ['/opt/cuenca/cuenca-host', '--help']


def architecture():
    result = {'x86_64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}.get(platform.machine())
    if result is None: raise ValueError('unsupported native executor architecture')
    return result


def bubblewrap_path(arch=None):
    arch = arch or architecture()
    if arch not in BWRAP_PACKAGES: raise ValueError('unsupported native executor architecture')
    return Path('/opt/cuenca/sandbox')/('bwrap-'+BWRAP_VERSION)/arch/'bwrap'


def arguments(runtime):
    """The executor flags: the runtime in use, as a path without links, and the pinned Bubblewrap."""
    return ['--executor-mode', 'offline', '--executor-rootfs', str(runtime), '--executor-bubblewrap', str(bubblewrap_path())]


def trusted(path, directory=False):
    info = path.lstat()
    expected = stat.S_ISDIR if directory else stat.S_ISREG
    if (path.resolve() != path or not expected(info.st_mode) or info.st_uid != 0
            or info.st_mode & 0o6022):
        raise ValueError('native executor input is not protected and root-owned')
    for parent in path.parents:
        status = parent.lstat()
        if not stat.S_ISDIR(status.st_mode) or status.st_uid != 0 or status.st_mode & 0o022:
            raise ValueError('native executor ancestor is not protected and root-owned')
    return info


def ensure_runtime_user(runner=subprocess.run):
    """Reserve UID/GID10001 for a locked service account; never repurpose one."""
    def lookup(function, value):
        try:return function(value)
        except KeyError:return None
    group = lookup(grp.getgrnam, RUNTIME_USER)
    occupied_group = lookup(grp.getgrgid, 10001)
    user = lookup(pwd.getpwnam, RUNTIME_USER)
    occupied_user = lookup(pwd.getpwuid, 10001)
    if ((group is not None and group.gr_gid != 10001)
            or (occupied_group is not None and occupied_group.gr_name != RUNTIME_USER)
            or (user is not None and user.pw_uid != 10001)
            or (occupied_user is not None and occupied_user.pw_name != RUNTIME_USER)):
        raise ValueError('native runtime UID/GID already belongs to another account')
    if user is not None and (user.pw_gid != 10001 or user.pw_dir != '/nonexistent' or user.pw_shell != '/usr/sbin/nologin'):
        raise ValueError('existing native runtime account has unexpected authority')
    if group is not None and set(group.gr_mem)-{RUNTIME_USER}:
        raise ValueError('native runtime group has unrelated members')
    if group is None:
        runner(['groupadd','--system','--gid','10001',RUNTIME_USER],check=True,capture_output=True,timeout=15)
    if user is None:
        runner(['useradd','--system','--uid','10001','--gid','10001','--no-create-home','--home-dir','/nonexistent',
                '--shell','/usr/sbin/nologin','--password','*',RUNTIME_USER],check=True,capture_output=True,timeout=15)
    user = pwd.getpwnam(RUNTIME_USER); group = grp.getgrnam(RUNTIME_USER)
    if (user.pw_uid != 10001 or user.pw_gid != 10001 or group.gr_gid != 10001
            or user.pw_dir != '/nonexistent' or user.pw_shell != '/usr/sbin/nologin' or set(group.gr_mem)-{RUNTIME_USER}
            or set(os.getgrouplist(RUNTIME_USER,10001)) != {10001}):
        raise ValueError('native runtime account differs from the service identity')
    status = runner(['passwd','--status',RUNTIME_USER],check=True,capture_output=True,text=True,timeout=10).stdout.split()
    if len(status)<2 or status[:2] != [RUNTIME_USER,'L']:
        raise ValueError('native runtime account must have a locked password')


def private_directory(path):
    """Make a root-owned directory and its missing parents with mode 0755, whatever the umask is.

    The build user runs the sandbox launcher below it."""
    for directory in reversed([path, *path.parents]):
        if not directory.exists():
            directory.mkdir()
            directory.chmod(0o755)
    trusted(path, True)


def atomic_json(path, value):
    fd, name = tempfile.mkstemp(prefix='.native-', dir=path.parent)
    try:
        with os.fdopen(fd, 'w') as stream:
            json.dump(value, stream, sort_keys=True); stream.write('\n'); stream.flush(); os.fsync(stream.fileno())
        os.chmod(name, 0o644); os.replace(name, path)
        fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try: os.fsync(fd)
        finally: os.close(fd)
    finally: Path(name).unlink(missing_ok=True)


def install_bubblewrap(arch, destination, runner=subprocess.run):
    expected = dict(version=BWRAP_VERSION, package=BWRAP_PACKAGE, architecture=arch,
                    package_sha256=BWRAP_PACKAGES[arch][1])
    receipt = destination.parent/'verified.json'
    if destination.exists():
        trusted(destination); trusted(receipt)
        saved = json.loads(receipt.read_bytes())
        if any(saved.get(k) != v for k,v in expected.items()) or saved.get('binary_sha256') != hashlib.sha256(destination.read_bytes()).hexdigest():
            raise ValueError('installed bubblewrap differs from pin')
        return
    private_directory(destination.parent)
    size, digest = BWRAP_PACKAGES[arch]
    connection = http.client.HTTPSConnection('deb.debian.org', timeout=30)
    try:
        connection.request('GET', '/debian/pool/main/b/bubblewrap/bubblewrap_'+BWRAP_PACKAGE+'_'+arch+'.deb')
        response = connection.getresponse()
        if response.status != 200: raise ValueError('pinned bubblewrap package unavailable')
        package = response.read(size+1)
        if len(package) != size or hashlib.sha256(package).hexdigest() != digest:
            raise ValueError('bubblewrap package checksum differs')
    finally: connection.close()
    with tempfile.TemporaryDirectory(prefix='.bwrap-', dir=destination.parent) as temporary:
        deb = Path(temporary)/'package.deb'; deb.write_bytes(package)
        result = runner(['dpkg-deb', '--fsys-tarfile', str(deb)], check=True, capture_output=True, timeout=15)
        # Extract only the verified package's regular non-setuid executable.
        with tarfile.open(fileobj=io.BytesIO(result.stdout)) as archive:
            entry = archive.getmember('./usr/bin/bwrap')
            if not entry.isfile() or entry.mode & 0o6000 or not 0 < entry.size < 1024**2:
                raise ValueError('bubblewrap package executable differs')
            data = archive.extractfile(entry).read()
        binary = Path(temporary)/'bwrap'; binary.write_bytes(data); binary.chmod(0o755)
        result = runner([str(binary), '--version'], check=True, capture_output=True, text=True, timeout=5)
        if result.stdout.strip() != 'bubblewrap '+BWRAP_VERSION: raise ValueError('bubblewrap version differs')
        # Receipt first: an interrupted installation never trusts an unverified binary.
        atomic_json(receipt, dict(expected, binary_sha256=hashlib.sha256(data).hexdigest()))
        os.replace(binary, destination)


def allow_bubblewrap_userns(bubblewrap, runner=subprocess.run,
                          restriction=Path('/proc/sys/kernel/apparmor_restrict_unprivileged_userns'),
                          profiles=Path('/etc/apparmor.d')):
    """Allow only the pinned sandbox launcher to create Ubuntu user namespaces."""
    if not restriction.exists() or restriction.read_text().strip() == '0':
        return
    if restriction.read_text().strip() != '1':
        raise ValueError('unsupported AppArmor user namespace restriction')
    expected = {bubblewrap_path(arch) for arch in BWRAP_PACKAGES}
    if bubblewrap not in expected:
        raise ValueError('AppArmor exception requires the pinned bubblewrap path')
    trusted(bubblewrap)
    trusted(profiles, True)
    if shutil.which('apparmor_parser') is None:
        raise ValueError('AppArmor user namespace restriction requires apparmor_parser')
    # This exception must not give unrelated local users a namespace launcher.
    os.chown(bubblewrap, 0, 10001)
    bubblewrap.chmod(0o750)
    profile = profiles/'cuenca-bubblewrap'
    content = ('abi <abi/4.0>,\n'
               'profile cuenca-bubblewrap "'+str(bubblewrap)+'" flags=(unconfined) {\n'
               '  userns,\n}\n')
    if profile.exists() or profile.is_symlink():
        trusted(profile)
    fd, temporary = tempfile.mkstemp(prefix='.cuenca-bubblewrap-', dir=profiles)
    try:
        with os.fdopen(fd, 'w') as stream:
            stream.write(content); stream.flush(); os.fsync(stream.fileno())
        os.chmod(temporary, 0o644)
        os.replace(temporary, profile)
    finally:
        Path(temporary).unlink(missing_ok=True)
    runner(['apparmor_parser', '--replace', '--write-cache', str(profile)],
           check=True, capture_output=True, timeout=30)


def prune_runtimes(keep, idle, runner=subprocess.run):
    """Remove the runtime images that Docker holds, except the images in `keep`. Returns the removed images.

    Only a host that prepares sources runs the runtime in Docker; it keeps the
    installed image and the image that it replaces, for a rollback. Every other
    host keeps none. A runtime image is an untagged image with the runtime's
    command (RUNTIME_COMMAND): the installer loads an archive that the builder
    saved by image ID, so the loaded image has no repository tag. A tagged image
    comes from a build or an operator on this machine; it stays. Docker refuses
    to remove an image that a container or another image uses; that image also
    stays. Nothing goes when the host is not idle. A failed removal does not stop
    the installation.
    """
    if not idle:
        return []
    removed = []
    try:
        listed = runner(['docker', 'image', 'ls', '--quiet', '--no-trunc'],
                        capture_output=True, text=True, timeout=60)
        images = sorted(set(listed.stdout.split())) if listed.returncode == 0 else []
        for image in images:
            if image in keep or not re.fullmatch(r'sha256:[a-f0-9]{64}', image):
                continue
            found = runner(['docker', 'image', 'inspect', image], capture_output=True, text=True, timeout=30)
            info = json.loads(found.stdout)[0] if found.returncode == 0 else {}
            if info.get('RepoTags') or (info.get('Config') or {}).get('Cmd') != RUNTIME_COMMAND:
                continue
            result = runner(['docker', 'image', 'rm', image], capture_output=True, text=True, timeout=300)
            if result.returncode != 0:
                print('native runtime image stays:', image, result.stderr.strip())
            else:
                removed.append(image)
    except (OSError, ValueError, IndexError, subprocess.SubprocessError) as error:
        print('native runtime image removal failed:', error)
    if removed:
        print('removed native runtime images:', ', '.join(removed))
    return removed


def prepare(arch, runner=subprocess.run):
    """Install the root part of the supervisors: the build user, Bubblewrap and its AppArmor exception.

    The build user checks the runtime and the toolchains with this Bubblewrap
    (software.checks) before it uses them.
    """
    if os.geteuid() != 0: raise ValueError('native executor preparation requires root')
    if arch != architecture():
        raise ValueError('native executor architecture differs')
    missing = [name for name in ('git', 'curl', 'zstd') if not shutil.which(name)]
    if missing:
        raise ValueError('native supervisors need host packages: ' + ', '.join(missing))
    bubblewrap = bubblewrap_path(arch)
    ensure_runtime_user(runner)
    install_bubblewrap(arch, bubblewrap, runner)
    allow_bubblewrap_userns(bubblewrap, runner)


def unit(config, mode):
    """The unit of the host service or of one attempt. It names no release.

    The unit runs launch.py of the runtime in use (CURRENT) as the build user;
    the build user, not root, follows the link. launch.py runs the executors
    by their paths below the runtime. Only the host service writes the
    software folder. Its unit restarts after every end: the host service ends
    to install a new update pin (software.update).
    """
    if mode not in ('host','attempt'): raise ValueError('native executor unit must be host or attempt')
    args = 'host' if mode == 'host' else 'attempt %i'
    memory = attempt_memory_mb(config) if mode == 'attempt' else config['memory_mb']
    lines = ['[Unit]', 'Description=Cuenca native '+mode+' supervisor']
    if mode == 'attempt':
        # The attempt's record holds its result, so systemd keeps no failed unit.
        lines.append('CollectMode=inactive-or-failed')
    lines += ['Wants=network-online.target',
        'After=network-online.target apparmor.service wg-quick@cuenca.service cuenca-firewall.service',
        'Requires=wg-quick@cuenca.service cuenca-firewall.service', '', '[Service]', 'Type=simple',
        'User=10001','Group=10001','NoNewPrivileges=yes','CapabilityBoundingSet=','AmbientCapabilities=',
        # Both units check the data filesystem before their start. Only an
        # attempt also checks the free-space reserve: the host service frees
        # space, so it must start also below the reserve.
        # Root runs only its own files: precheck.py of the deployment, never a file of the software folder.
        'ExecStartPre=+/usr/bin/python3 -I /opt/cuenca/deployment/host/precheck.py ' + ('preflight' if mode == 'attempt' else 'data-check'),
        'ExecStart=/usr/bin/python3 -I '+str(CURRENT/'runtime/opt/cuenca/host/launch.py')+' '+args,
        'Restart='+('always' if mode == 'host' else 'no'),'RestartSec=5','TimeoutStopSec=60',
        # A compiler can die without taking the other jobs or the supervisor with it.
        'KillMode=control-group','OOMPolicy=continue','Slice=cuenca.slice','UMask=0077','ProtectSystem=strict','ProtectHome=tmpfs',
        'BindPaths=/var/lib/cuenca:/state','ReadWritePaths=/state'+(' '+str(SOFTWARE) if mode == 'host' else ''),
        # The build user reads the machine's identity at /config/identity (root:10001, the key 0640). The
        # compiler sandbox and the head's Lake sandbox have the runtime as their root and do not mount /config.
        'BindReadOnlyPaths=/etc/cuenca:/config /opt/cuenca/deployment/host:/deployment',
        'TemporaryFileSystem=/tmp:rw,exec,nosuid,nodev,size=1G,mode=1777 /home/cuenca:rw,nosuid,nodev,size=64M,mode=0700,uid=10001,gid=10001',
        'WorkingDirectory=/tmp','Environment=HOME=/home/cuenca TMPDIR=/tmp',
        'Environment=PATH='+PATH,'Environment=LAKE_NO_CACHE=true MATHLIB_NO_CACHE_ON_UPDATE=1 LEAN_ABORT_ON_PANIC=1 RUST_MIN_STACK='+str(LEANTAR_THREAD_STACK),
        'CPUQuota='+str(int(config['cpus']*100))+'%','MemoryMax='+str(memory)+'M',
        'MemorySwapMax=0','TasksMax='+str(BUILD_TASK_LIMIT),
        'LimitNOFILE='+str(BUILD_FILE_LIMIT),'LimitSTACK='+BUILD_STACK_LIMIT,
        # Keep the supervisor and its workers in a leaf so a worker can
        # create a sibling cgroup for each compiler try (its memory.peak and
        # oom_kill) and the host for each offline Lake preparation. The
        # unit's limits above still bound the whole tree.
        'Delegate=memory pids', 'DelegateSubgroup=supervisor']
    if mode == 'host':
        lines += ['', '[Install]', 'WantedBy=multi-user.target']
    return '\n'.join(lines)+'\n'
