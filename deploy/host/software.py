#!/usr/bin/env python3
"""Install the software of this machine: its runtime and its toolchains.

The build user (UID 10001) owns the software folder (SOFTWARE) and runs this
program; root never runs it and never reads, runs or removes a file below the
folder. The folder holds:

  pin.json             the update pin to install
  current              a link to selections/NAME, the installed software
  selections/NAME      one installed pin: installed.json (the pin),
                       toolchains.json (the toolchain table of the host
                       service and the builds) and runtime (a link to
                       runtimes/SHA256)
  runtimes/SHA256      the root filesystem of a runtime, from its archive
  toolchains/SHA256    a toolchain, from its archive

One replacement of the `current` link selects the runtime, the table and the
installed pin together.

An update pin is {id, runtime: {url, sha256, bytes}, toolchain_set}. The
runtime is the root filesystem archive of a release (.tar.zst), and
toolchain_set is the cluster's toolchains.json. The id is the SHA-256 of the
other fields. The pin holds no secret: this program checks each archive
against its SHA-256 before use.

`install` reads a pin on standard input and installs it in the folder; the
host installer runs it as the build user (host/configure.py). With --wipe it
first removes every entry of the folder. update() installs pin.json when it
differs from installed.json; launch.py calls it when the host service starts.
The host service writes pin.json only when it ends, idle, for a new pin
(PUT /v1/update). Both download and check each archive that the folder does
not hold yet, unpack it, check the runtime's host service and run the offline
preflight on the runtime with each toolchain. Only then do they write a new
selection and move `current` to it, and then remove what the selection does
not name. A failed step keeps `current`, and puts the installed pin back into
pin.json, so that a later start does not try the failed pin while builds run.
"""
import hashlib
import http.client
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
from contracts import SOFTWARE  # noqa: E402
import native_executor  # noqa: E402
import runtime_fetch  # noqa: E402
import toolchain_fetch  # noqa: E402

CONFIG = Path('/etc/cuenca/config.json')
# The state directory of the build units (native_executor.unit), on the data filesystem.
STATE = Path('/state')
MAX_PIN = 64 * 1024
# The download and the unpack of one runtime archive.
RUNTIME_SECONDS = 7200
# The programs of /opt/cuenca/host that a runtime must hold, beside its executors (native_executor.BINARIES).
HOST_PROGRAMS = ('launch.py', 'software.py')


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':')).encode()


def make_pin(runtime, toolchain_set):
    """The pin of a runtime archive ({url, sha256, bytes}) and a toolchain set."""
    body = dict(runtime=dict(runtime), toolchain_set=toolchain_set)
    return dict(body, id=hashlib.sha256(canonical(body)).hexdigest())


def check_pin(pin):
    """Return the pin when every field is valid and its id is the digest of the others."""
    if not isinstance(pin, dict) or set(pin) != {'id', 'runtime', 'toolchain_set'}:
        raise ValueError('an update pin has exactly id, runtime and toolchain_set')
    runtime = pin['runtime']
    if (not isinstance(runtime, dict) or set(runtime) != {'url', 'sha256', 'bytes'}
            or not isinstance(runtime['sha256'], str) or not runtime_fetch.SHA.fullmatch(runtime['sha256'])
            or type(runtime['bytes']) is not int or not 0 < runtime['bytes'] <= runtime_fetch.MAX_ARCHIVE):
        raise ValueError('the update pin has an invalid runtime')
    runtime_fetch.check_url(runtime['url'])
    toolchain_fetch.validate(pin['toolchain_set'])
    if make_pin(runtime, pin['toolchain_set']) != pin:
        raise ValueError('the update pin id differs from its content')
    return pin


def read_pin(path):
    """The pin in a file, or None when there is none."""
    try:
        data = Path(path).read_bytes()
    except FileNotFoundError:
        return None
    if len(data) > MAX_PIN:
        raise ValueError('the update pin file is too large')
    return check_pin(json.loads(data))


def installed_pin(root=SOFTWARE):
    """The pin of the installed software (the selection of `current`), or None."""
    try:
        return read_pin(Path(root) / 'current/installed.json')
    except (OSError, ValueError, TypeError):
        return None


def installed_id(root=SOFTWARE):
    """The id of the installed software, or None."""
    pin = installed_pin(root)
    return None if pin is None else pin['id']


def selection(root=SOFTWARE):
    """The selection of `current`, as a path without links."""
    return Path(os.path.realpath(Path(root) / 'current'))


def write_json(path, value):
    """Replace a file of the folder; no reader sees a partial file."""
    fd, name = tempfile.mkstemp(prefix='.' + Path(path).name + '.', dir=Path(path).parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(canonical(value) + b'\n')
            stream.flush()
            os.fsync(stream.fileno())
        os.chmod(name, 0o644)
        os.replace(name, path)
    finally:
        Path(name).unlink(missing_ok=True)


def remove(path):
    """Remove a file or a tree of the folder. The tree can hold directories without write permission."""
    path = Path(path)
    if path.is_symlink() or not path.is_dir():
        path.unlink(missing_ok=True)
        return
    for directory, dirs, _ in os.walk(path):
        for name in dirs:
            child = Path(directory) / name
            if not child.is_symlink():
                child.chmod(0o700)
    path.chmod(0o700)
    shutil.rmtree(path)


def unpack_runtime(archive, destination):
    """Unpack a root filesystem archive (.tar.zst) into destination and check it.

    The archive is pinned by its SHA-256. The tar filter also refuses paths
    outside the destination and clears set-ID and group or other write bits.
    """
    destination.mkdir()
    with subprocess.Popen(['zstd', '-d', '-q', '-c', str(archive)], stdout=subprocess.PIPE) as child:
        try:
            with tarfile.open(fileobj=child.stdout, mode='r|') as tar:
                tar.extractall(destination, filter='tar')
        finally:
            child.stdout.close()
            code = child.wait(timeout=RUNTIME_SECONDS)
    if code:
        raise ValueError('the runtime archive does not decompress')
    for name in ('state', 'proc', 'dev', 'tmp'):
        path = destination / name
        if path.is_symlink() or (path.exists() and not path.is_dir()):
            raise ValueError('runtime sandbox mount point is not a directory: ' + name)
        path.mkdir(exist_ok=True)
    if any((destination / 'state').iterdir()):
        raise ValueError('the runtime contains state')
    lean = destination / 'opt/lean'
    if lean.is_symlink() or not lean.is_dir() or any(lean.iterdir()):
        raise ValueError('runtime /opt/lean must be an empty directory')
    for path in ([destination / 'opt/cuenca' / name for name in native_executor.BINARIES]
                 + [destination / 'opt/cuenca/host' / name for name in HOST_PROGRAMS]):
        if path.is_symlink() or not path.is_file():
            raise ValueError('the runtime lacks ' + str(path.relative_to(destination)))
    destination.chmod(0o755)


def fetch_runtime(runtime, root, connection=http.client.HTTPSConnection):
    """Download, check and unpack a runtime archive. Returns its directory."""
    destination = root / 'runtimes' / runtime['sha256']
    if destination.is_dir() and not destination.is_symlink():
        return destination
    destination.parent.mkdir(exist_ok=True)
    deadline = time.monotonic() + RUNTIME_SECONDS

    def remaining():
        left = deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError('runtime download deadline exceeded')
        return left
    fd, name = tempfile.mkstemp(prefix='.download-', dir=root)
    stage = Path(tempfile.mkdtemp(prefix='.unpack-', dir=root))
    try:
        with os.fdopen(fd, 'wb') as stream:
            runtime_fetch.download(runtime, runtime_fetch.check_url(runtime['url']), stream, remaining, connection)
        unpack_runtime(Path(name), stage / 'rootfs')
        os.rename(stage / 'rootfs', destination)
    finally:
        Path(name).unlink(missing_ok=True)
        remove(stage)
    return destination


def sandbox(rootfs, bwrap, toolchain, code, network=False, extra=()):
    """Run Python code in the offline sandbox of the builds: the runtime as the root, the toolchain at /opt/lean."""
    return ([str(bwrap), '--die-with-parent', '--unshare-user', '--unshare-pid', '--unshare-ipc', '--unshare-uts']
            + ([] if network else ['--unshare-net'])
            + ['--disable-userns', '--assert-userns-disabled', '--cap-drop', 'ALL', '--ro-bind', str(rootfs), '/']
            + (['--ro-bind', str(toolchain), '/opt/lean'] if toolchain is not None else [])
            + ['--proc', '/proc', '--dev', '/dev', '--tmpfs', '/tmp', '--tmpfs', '/state', *extra, '--clearenv',
               '--setenv', 'PATH', '/opt/lean/bin:' + native_executor.PATH, '--setenv', 'HOME', '/tmp',
               '--setenv', 'LEAN_SYSROOT', '/opt/lean', '/usr/bin/python3', '-c', code])


def preflight(rootfs, bwrap, toolchain, runner=subprocess.run):
    """Check the offline sandbox on the real kernel as UID 10001, with no build state in the child."""
    # Bubblewrap disables nested namespaces through the namespace limit. Linux
    # can report that limit as ENOSPC instead of a permission denial (EPERM).
    code = ('import ctypes,errno,os,pathlib,socket,subprocess; '
            'assert os.getuid()==10001; assert pathlib.Path("/proc/self/exe").exists(); '
            'assert not list(pathlib.Path("/state").iterdir()); '
            'assert not pathlib.Path("/config").exists(); '
            'assert set(socket.if_nameindex())=={(1,"lo")}; '
            'r=subprocess.run(["/opt/lean/bin/lean","--version"],capture_output=True,timeout=10); '
            'assert r.returncode==0; '
            'libc=ctypes.CDLL(None,use_errno=True); '
            'assert libc.unshare(0x10000000)==-1 and ctypes.get_errno() in (errno.EPERM,errno.ENOSPC); '
            'print("offline executor preflight passed")')
    result = runner(sandbox(rootfs, bwrap, toolchain, code), check=True, capture_output=True, text=True, timeout=45)
    if result.stdout.strip() != 'offline executor preflight passed':
        raise ValueError('offline executor preflight did not complete')


def preparation_preflight(rootfs, bwrap, toolchain, runner=subprocess.run):
    """Check that the pinned Lake and C toolchain build a native program in the offline sandbox."""
    for name in ('clang', 'llvm-ar', 'leanc'):
        if not (Path(toolchain) / 'bin' / name).is_file():
            raise ValueError('pinned Lean release lacks ' + name)
    code = r'''import os,pathlib,subprocess,tempfile
assert os.getuid()==10001
for name in ('LEAN_CC','CC','AR'):os.environ.pop(name,None)
os.environ['LAKE_NO_CACHE']='true'
with tempfile.TemporaryDirectory(prefix='cuenca-preparation-') as directory:
    root=pathlib.Path(directory)
    subprocess.run(['git','init','--quiet',directory],check=True,timeout=10)
    (root/'lakefile.lean').write_text('import Lake\nopen Lake DSL\npackage probe\nlean_exe probe where\n  root := `Main\n')
    (root/'Main.lean').write_text('def main : IO Unit := IO.println "native preparation passed"\n')
    subprocess.run(['/opt/lean/bin/lake','--no-cache','build','probe'],cwd=root,check=True,capture_output=True,timeout=60)
    result=subprocess.run([str(root/'.lake/build/bin/probe')],check=True,capture_output=True,text=True,timeout=10)
    assert result.stdout.strip()=='native preparation passed'
print('native preparation passed')
'''
    result = runner(sandbox(rootfs, bwrap, toolchain, code), check=True, capture_output=True, text=True, timeout=100)
    if result.stdout.strip() != 'native preparation passed':
        raise ValueError('native preparation preflight did not complete')


OVERLAY_PROBE = r'''import errno,os,pathlib,socket,subprocess
assert os.getuid()==10001
assert not pathlib.Path("/config").exists()
assert sorted(os.listdir("/state"))==["view","workspace"], os.listdir("/state")
view=pathlib.Path("/state/view/artifacts")
assert (view/"0000000000000000.art").read_bytes()==b"lower"
(view/"0000000000000001.art").write_bytes(b"new")
os.chmod(view/"0000000000000000.art",0o644)
(view/"0000000000000000.art").write_bytes(b"changed")
(pathlib.Path("/state/workspace")/"build.olean").write_bytes(b"workspace")
try:
    os.link("/state/workspace/build.olean",view/"1111111111111111.olean")
    raise SystemExit("hard link into the artifact overlay succeeded")
except OSError as error:
    assert error.errno==errno.EXDEV, error
try:
    os.link(view/"0000000000000001.art","/state/workspace/alias.art")
    raise SystemExit("hard link out of the artifact overlay succeeded")
except OSError as error:
    assert error.errno==errno.EXDEV, error
assert subprocess.run(["curl","--version"],capture_output=True,timeout=10).returncode==0
socket.getaddrinfo("deb.debian.org",443)
print("overlay preflight passed")
'''


def overlay_preflight(rootfs, bwrap, runner=subprocess.run, state=STATE):
    """Check the head Lake sandbox on the real kernel and data filesystem.

    The probe mounts two read-only lowers, as a build that does not publish
    does, and a private upper with the pinned Bubblewrap, as UID 10001, with
    network and without /config. It asserts that the published lower covers the
    unpublished one, that writes land in the upper, that hard links across the overlay fail with EXDEV,
    and that curl and DNS work. There is no unsandboxed fallback.
    """
    probe = Path(tempfile.mkdtemp(prefix='.overlay-probe-', dir=state))
    try:
        directories = {name: probe / name for name in ('unpublished', 'lower', 'upper', 'work', 'workspace')}
        for path in directories.values():
            path.mkdir(mode=0o700)
        # The shared store is never writable by the build; only the upper is.
        for name in ('unpublished', 'lower'):
            (directories[name] / '0000000000000000.art').write_bytes(name.encode())
            (directories[name] / '0000000000000000.art').chmod(0o444)
            directories[name].chmod(0o555)
        extra = ['--ro-bind', '/etc/resolv.conf', '/etc/resolv.conf', '--bind', str(directories['workspace']), '/state/workspace',
                 '--overlay-src', str(directories['unpublished']), '--overlay-src', str(directories['lower']),
                 '--overlay', str(directories['upper']), str(directories['work']), '/state/view/artifacts']
        result = runner(sandbox(rootfs, bwrap, None, OVERLAY_PROBE, network=True, extra=extra),
                        check=True, capture_output=True, text=True, timeout=45)
        if result.stdout.strip() != 'overlay preflight passed':
            raise ValueError('overlay preflight did not complete')
        lower, upper = directories['lower'], directories['upper']

        def content(path):
            return path.read_bytes() if path.is_file() and not path.is_symlink() else None
        if (content(lower / '0000000000000000.art') != b'lower' or sorted(p.name for p in lower.iterdir()) != ['0000000000000000.art']
                or content(upper / '0000000000000001.art') != b'new' or content(upper / '0000000000000000.art') != b'changed'):
            raise ValueError('overlay preflight wrote outside its private upper')
    finally:
        remove(probe)


def checks(rootfs, bwrap, directories, native_lake_cache, runner=subprocess.run):
    """The offline preflight of a runtime with each toolchain, and the overlay preflight of a native cache head."""
    for directory in directories:
        for runtime in toolchain_fetch.capabilities(Path(directory)):
            preflight(rootfs, bwrap, runtime, runner)
            preparation_preflight(rootfs, bwrap, runtime, runner)
    if native_lake_cache:
        overlay_preflight(rootfs, bwrap, runner)


def native_lake_cache(config=CONFIG):
    try:
        return json.loads(Path(config).read_text()).get('native_lake_cache') is True
    except FileNotFoundError:
        return False


def check_host_program(rootfs, runner=subprocess.run):
    """The host service of the runtime runs here and takes the flags of the update pin."""
    result = runner([str(rootfs / 'opt/cuenca/cuenca-host'), '--help'], capture_output=True, text=True, timeout=30)
    if result.returncode != 0 or '-update-pin' not in result.stdout + result.stderr:
        raise ValueError('the host service of the runtime does not start')


def apply(pin, root=SOFTWARE, arch=None, runner=subprocess.run, connection=http.client.HTTPSConnection, config=CONFIG):
    """Install a checked pin in the folder, then remove what it does not use.

    An archive whose directory the folder holds already is not downloaded again.
    """
    root = Path(root)
    arch = arch or native_executor.architecture()
    rootfs = fetch_runtime(pin['runtime'], root, connection)
    # The toolchain table names the directories below the folder.
    table = toolchain_fetch.install(pin['toolchain_set'], arch, root / 'toolchains')
    check_host_program(rootfs, runner)
    checks(rootfs, native_executor.bubblewrap_path(arch), [entry['directory'] for entry in table.values()], native_lake_cache(config), runner)
    # A new selection names the pin, the table and the runtime; one link replacement installs it.
    (root / 'selections').mkdir(exist_ok=True)
    chosen = Path(tempfile.mkdtemp(prefix=pin['id'][:16] + '-', dir=root / 'selections'))
    write_json(chosen / 'toolchains.json', table)
    write_json(chosen / 'installed.json', pin)
    (chosen / 'runtime').symlink_to(Path('../../runtimes') / pin['runtime']['sha256'])
    switch(root, chosen)
    clean(root)


def switch(root, chosen):
    """Point `current` at a selection with one rename."""
    link = root / ('.current-' + uuid.uuid4().hex)
    link.symlink_to(Path('selections') / chosen.name)
    os.replace(link, root / 'current')


def clean(root=SOFTWARE):
    """Remove every entry of the folder that the selection of `current` does not name.

    Without an installed selection, nothing is known to be unused, and nothing goes.
    """
    root = Path(root)
    pin = installed_pin(root)
    if pin is None:
        return
    for entry in root.iterdir():
        if entry.name not in ('pin.json', 'current', 'selections', 'runtimes', 'toolchains'):
            remove(entry)
    used = {'selections': {selection(root).name}, 'runtimes': {pin['runtime']['sha256']},
            'toolchains': {archives[arch]['sha256'] for archives in pin['toolchain_set']['toolchains'].values() for arch in archives}}
    for name, kept in used.items():
        directory = root / name
        if directory.is_dir() and not directory.is_symlink():
            for entry in directory.iterdir():
                if entry.name not in kept:
                    remove(entry)


def attempt(pin, root, **kwargs):
    """Apply the pin; after a failure, pin.json names the installed software again."""
    try:
        apply(pin, root, **kwargs)
    except BaseException:
        installed = installed_pin(root)
        if installed:
            write_json(root / 'pin.json', installed)
        raise


def update(root=SOFTWARE, **kwargs):
    """Install pin.json when the installed software differs. Returns whether `current` moved."""
    root = Path(root)
    pin = read_pin(root / 'pin.json')
    if pin is None:
        return False
    if installed_id(root) == pin['id']:
        clean(root)
        return False
    attempt(pin, root, **kwargs)
    return True


def install(data, root=SOFTWARE, wipe=False, **kwargs):
    """Install the pin of the host installer in the folder. wipe removes every entry of the folder first."""
    pin = check_pin(json.loads(data))
    root = Path(root)
    if wipe:
        for entry in root.iterdir():
            remove(entry)
    write_json(root / 'pin.json', pin)
    attempt(pin, root, **kwargs)
    return pin['id']


if __name__ == '__main__':
    if os.geteuid() != 10001:
        sys.exit('the software of this machine belongs to the build user')
    if sys.argv[1:] not in (['install'], ['install', '--wipe']):
        sys.exit('usage: software.py install [--wipe] < pin.json')
    try:
        print('installed software', install(sys.stdin.buffer.read(MAX_PIN + 1), wipe=sys.argv[2:] == ['--wipe']))
    except (OSError, ValueError, subprocess.SubprocessError, tarfile.TarError) as error:
        sys.exit('software installation failed: ' + str(error))
