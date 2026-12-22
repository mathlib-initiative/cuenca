#!/usr/bin/env python3
"""Install a verified deployment payload on an idle, dedicated Debian host."""
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import platform
import secrets
import shutil
import subprocess
import sys
import tempfile

import native_cache_config
import native_executor
import preparations
import prerequisites
import profile_sync
import servicetls
import topology
from maintenance import ensure_idle, maintenance_mode, own_directory
from contracts import ATTEMPT_MAX_DEADLINE_SECONDS, BUILD_TASK_LIMIT, SOFTWARE, max_running_attempts, settings, worker_input_cache


# The exit status of a complete installation that refused before it stopped a unit:
# the host still runs its earlier installation (cluster_install.restart_controller).
REFUSED = 3
# Set when the complete installation stops the host's units.
UNITS_STOPPED = False


def slice_unit(config):
    """The slice of every build unit on this machine: the machine's CPU and memory for builds, no swap, and the task limit of one build unit."""
    return ("[Slice]\nCPUQuota=" + str(int(config["cpus"] * 100)) + "%\nMemoryMax=" + str(config["memory_mb"]) + "M\nMemorySwapMax=0"
            + "\nTasksMax=" + str(BUILD_TASK_LIMIT) + "\n")


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def write(path, data, mode=0o600):
    """Write a file that has its mode before it gets any content, whatever the umask is."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode), "w") as stream:
        os.fchmod(stream.fileno(), mode)
        stream.write(data)


# The installed copy of the host directory of the payload.
INSTALLED_HOST = Path("/opt/cuenca/deployment/host")


def install_host_files(source, root=Path("/opt/cuenca")):
    """Install public service code with traversal access for the service user.
    The installed directory is a copy of source: a file that source lacks does not stay."""
    dest = root / "deployment/host"
    staged = dest.with_name(".host.new")
    if staged.exists():
        shutil.rmtree(staged)
    shutil.copytree(source, staged)
    # copytree keeps the modes of the payload, which depend on the umask of its maker.
    for path in staged.rglob("*"):
        path.chmod(0o755 if path.is_dir() else 0o644)
    if dest.exists():
        shutil.rmtree(dest)
    staged.rename(dest)
    for path in (root, dest.parent, dest):
        path.chmod(0o755)
    return dest


def activate_host_network():
    """Hand off the firewall and restore Docker's rules if nftables stopped."""
    units = ("cuenca-firewall.service", "wg-quick@cuenca.service")
    run("systemctl", "enable", *units)
    nftables = subprocess.run(["systemctl", "is-active", "--quiet", "nftables.service"])
    run("systemctl", "disable", "--now", "nftables.service")
    # The distribution's nftables unit flushes the ruleset when it stops.
    # Recreate Docker's chains before starting any Cuenca workload.
    docker = ("docker.service",) if nftables.returncode == 0 else ()
    run("systemctl", "restart", *units, *docker)


# Time that an attempt gets after its deadline: the start (two minutes at
# most), the cleanup, and a margin. It equals the Go attemptrun.ExitMargin:
# the attempt's process ends itself at its own deadline plus this margin.
ATTEMPT_MARGIN_SECONDS = 600

DATA_IMAGE = Path("/var/lib/cuenca-data.img")
DATA_MOUNT = Path("/var/lib/cuenca")
DATA_UNIT = "cuenca-data.service"
# The root timer that returns almost empty data chunks of the data filesystem
# to unallocated space, and its service. Btrfs metadata needs that space.
DATA_BALANCE_TIMER = "cuenca-data-balance.timer"
DATA_BALANCE_UNITS = ("cuenca-data-balance.service", DATA_BALANCE_TIMER)
DATA_DEPENDENTS = ("cuenca-host.service", "cuenca-attempt@.service", "cuenca-preparation@.service", "cuenca-attempts.path")
# Units that other installers own. The generic copy leaves them alone.
SEPARATE_UNITS = (DATA_UNIT,) + DATA_BALANCE_UNITS


def generic_units(directory):
    """Names of the generic units in a systemd directory of a payload; none when it does not exist."""
    directory = Path(directory)
    if not directory.is_dir():
        return set()
    return {unit.name for unit in directory.iterdir() if unit.is_file() and unit.name not in SEPARATE_UNITS}


def copy_units(source, target=Path("/etc/systemd/system"), previous=(), runner=subprocess.run):
    """Copy the generic units of the payload. A unit of the previous payload that this
    payload lacks is disabled, stopped and removed. The data unit is installed only on a
    host that has a data filesystem. The units of the control node (systemd/control) are
    for host/control_install.py only."""
    current = generic_units(source)
    for name in sorted(set(previous) - current):
        # A unit that is not loaded makes systemctl fail; the file goes in any case.
        runner(["systemctl", "disable", "--now", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        (Path(target) / name).unlink(missing_ok=True)
    for name in current:
        shutil.copyfile(Path(source) / name, Path(target) / name)


def data_mount(mount=DATA_MOUNT):
    """Filesystem type and mount options of the state directory, or None when it is not a mount point."""
    found = subprocess.run(["findmnt", "-n", "-o", "FSTYPE,OPTIONS", "--mountpoint", str(mount)], capture_output=True, text=True)
    if found.returncode != 0 or not found.stdout.strip():
        return None
    fstype, options = found.stdout.split()[:2]
    return fstype, options.split(",")


def enable_data_filesystem(gibibytes, unit_source, image=DATA_IMAGE, mount=DATA_MOUNT, systemd=Path("/etc/systemd/system"), toolchains=1):
    """Give the state directory a Btrfs filesystem of its own, in a preallocated image.

    The data of a workspace is one subvolume, which its release deletes with
    one call; a filesystem without subvolumes needs one call for each file. A
    head also seals workspaces as templates and starts builds from snapshots
    of them. The image is allocated
    in full on every installation, and the filesystem is mounted with nodiscard,
    so freed blocks stay reserved in the image instead of returning to the host
    disk. A full host disk then cannot make the data filesystem fail.
    The filesystem of the image must have the free space that
    prerequisites.check_disk asks for; otherwise the call changes nothing.
    The call also rewrites the unit files and checks the mount. It never
    formats or resizes an image that exists.
    unit_source is the data unit in the payload; the balance units are beside
    it. The balance timer is enabled on every run.
    """
    if type(gibibytes) is not int or gibibytes < 0:
        sys.exit("invalid data filesystem size")
    # Also a host without a data image keeps the free space of the deployment.
    try:
        disk = prerequisites.check_disk(gibibytes * 1024**3, image, toolchains)
    except ValueError as error:
        sys.exit(str(error))
    print("free space beside the data image: %(free_after_gib)s GiB on %(path)s" % disk)
    if not gibibytes:
        return
    if os.geteuid() != 0:
        sys.exit("configure requires root")
    if not shutil.which("mkfs.btrfs"):
        sys.exit("btrfs-progs is not installed on this host")
    # Write the unit and the dependencies of the services on every run.
    shutil.copyfile(unit_source, systemd / DATA_UNIT)
    for unit in DATA_BALANCE_UNITS:
        shutil.copyfile(Path(unit_source).parent / unit, systemd / unit)
    for dependent in DATA_DEPENDENTS:
        write(systemd / (dependent + ".d") / "data.conf", "[Unit]\nRequires=" + DATA_UNIT + "\nAfter=" + DATA_UNIT + "\n", 0o644)
    run("systemctl", "daemon-reload")
    mounted = data_mount(mount)
    new_image = not image.exists()
    if mounted is None:
        if image.exists():
            if image.stat().st_size != gibibytes * 1024**3:
                sys.exit("data filesystem image exists with another size; resize or remove it by hand")
        else:
            if mount.exists() and any(mount.iterdir()):
                sys.exit("state directory holds files; move them before the data filesystem takes its place")
    if not new_image or mounted is None:
        size = str(gibibytes) + "G" if new_image else str(image.stat().st_size)
        try:
            run("fallocate", "-l", size, str(image), capture_output=True, text=True)
        except subprocess.CalledProcessError as exc:
            if new_image:
                image.unlink(missing_ok=True)
            sys.exit(f"cannot reserve the full data image {image} ({size}): {(exc.stderr or '').strip() or 'fallocate failed'}; check free disk space")
        if new_image:
            image.chmod(0o600)
            # Formatting must not discard the blocks just reserved.
            run("mkfs.btrfs", "-q", "-K", str(image))
    if mounted is None:
        run("systemctl", "enable", "--now", DATA_UNIT)
    mounted = data_mount(mount)
    if mounted is None or mounted[0] != "btrfs" or "user_subvol_rm_allowed" not in mounted[1]:
        sys.exit("state directory is not the Btrfs data filesystem with user_subvol_rm_allowed")
    # A filesystem mounted before nodiscard was set returns freed blocks to the host disk.
    if any(option == "discard" or option.startswith("discard=") for option in mounted[1]):
        run("mount", "-o", "remount,nodiscard", str(mount))
    run("systemctl", "enable", "--now", DATA_BALANCE_TIMER)


# The machine's identity (servicetls.HOST_IDENTITY). The host service and the attempts read it as the
# build user. The trust file of the host service: the callers' certificates and their roles. The host
# service reads it again when it changes, so the installer replaces it atomically (servicetls.write_trust).
IDENTITY = servicetls.HOST_IDENTITY
TRUST = servicetls.HOST_TRUST


def machine_identity(trust):
    """Check the machine's identity against the trust of the payload.

    The trust must give the role admin to exactly the machine's own certificate.
    """
    directory = IDENTITY
    key, certificate = servicetls.identity(directory)
    if any(path.is_symlink() or not path.exists() for path in (directory, key, certificate)):
        raise ValueError("this machine has no identity in " + str(directory) + "; run apply again: its inspection makes one")
    own = servicetls.certificate_der(certificate.read_text())
    admins = [entry["certificate"] for entry in trust if entry["role"] == "admin"]
    if len(admins) != 1 or servicetls.certificate_der(admins[0]) != own:
        raise ValueError("the trust of the payload does not give the role admin to this machine's certificate; run apply again")


def own_identity():
    """Give the build user (group 10001) read access to the machine's identity: the directory and the key.

    The certificate is public. Call it only after the check of the build user's account
    (native_executor.prepare): until then, only root reads the key (servicetls.identity_script).
    """
    key, certificate = servicetls.identity(IDENTITY)
    for path, mode in ((IDENTITY, 0o750), (key, 0o640), (certificate, 0o644)):
        os.chown(path, 0, 10001, follow_symlinks=False)
        os.chmod(path, mode)


def install_configuration(payload, trust, etc=Path("/etc/cuenca")):
    """Install the configuration files of the payload and the trust file in /etc/cuenca.

    The identity directory stays as it is. A file that this payload does not have stays too.
    """
    os.chmod(etc, 0o755)
    servicetls.write_trust(etc / TRUST.name, trust)
    for name in ("config.json", "peers.json", "release.json", "cache-publisher.json"):
        source = payload / name
        if source.exists():
            write(etc / name, source.read_text(), 0o644)


def installed_image(path=Path("/etc/cuenca/release.json")):
    """The runtime image of the installed release record, or None when there is none or it cannot be read."""
    try:
        image = json.loads(Path(path).read_text()).get("image")
    except (OSError, ValueError, AttributeError):
        return None
    return image if isinstance(image, str) else None


# The paths of the runtimes and toolchains that root installed before the build user owned them.
ROOT_SOFTWARE = (Path("/opt/cuenca/runtime"), Path("/opt/cuenca/toolchains"), Path("/etc/cuenca/toolchains.json"))
# The unit of the software installation has the sandbox of the host service (native_executor.unit).
SOFTWARE_UNIT = ("User=10001", "Group=10001", "NoNewPrivileges=yes", "CapabilityBoundingSet=", "AmbientCapabilities=",
                 "ProtectSystem=strict", "ProtectHome=tmpfs", "UMask=0077", "BindPaths=/var/lib/cuenca:/state",
                 "BindReadOnlyPaths=/etc/cuenca:/config", "TemporaryFileSystem=/tmp:rw,exec,nosuid,nodev,size=1G,mode=1777",
                 "Environment=HOME=/tmp TMPDIR=/tmp", "RuntimeMaxSec=4h", "ReadWritePaths=/state " + str(SOFTWARE))


def install_software(pin, wipe=False, folder=SOFTWARE, program=Path("/opt/cuenca/deployment/host/software.py"), runner=subprocess.run):
    """Install the pin's software in the folder of the build user. Returns whether it succeeded.

    Root makes the folder once and runs software.py of the deployment as the
    build user, in a unit with the sandbox of the host service. The build user
    installs in place: it reuses what the folder holds, and a failure keeps the
    installed software (software.py). With wipe, the build user first removes
    every entry of the folder. Root never reads, runs or removes a file below
    the folder.
    """
    if not os.path.lexists(folder):
        folder.mkdir(mode=0o755)
        os.chown(folder, 10001, 10001)
    command = ["systemd-run", "--quiet", "--wait", "--pipe", "--collect", "--unit=cuenca-software-" + secrets.token_hex(8)]
    command += ["--property=" + value for value in SOFTWARE_UNIT]
    command += ["/usr/bin/python3", "-I", str(program), "install"] + (["--wipe"] if wipe else [])
    result = runner(command, input=json.dumps(pin), capture_output=True, text=True)
    if result.returncode != 0:
        print("the software installation failed:", (result.stderr or result.stdout).strip()[-2000:], file=sys.stderr)
    return result.returncode == 0


def load_runtime_image(payload, config, release):
    """Load the runtime image into Docker on a host that prepares sources: the capture container runs it."""
    # The payload holds the archive when the host had not loaded the image yet (cluster_install.stage).
    archive_file = release.get("archive_file", "runtime.tar")
    if archive_file not in ("runtime.tar", "runtime.tar.gz"):
        sys.exit("unsupported runtime archive filename")
    if (payload / archive_file).exists():
        with (payload / archive_file).open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        if digest != release["archive_sha256"]:
            sys.exit("runtime archive digest mismatch")
        run("docker", "load", "-i", str(payload / archive_file), stdout=subprocess.DEVNULL)
    info = json.loads(subprocess.check_output(["docker", "image", "inspect", release["image"]]))[0]
    if info["Id"] != release["image"] or info["Architecture"] != release["architecture"]:
        sys.exit("loaded image identity mismatch")
    capture = subprocess.run(["docker", "run", "--rm", "--network", "none", release["image"],
                              "/opt/cuenca/cuenca-prep", "pinned", "-h"], capture_output=True, text=True)
    if "-control" not in capture.stdout + capture.stderr:
        sys.exit("runtime lacks host source preparation; deploy the matching runtime first")


def host_idle(check=ensure_idle):
    """Check again that no attempt, worker or source preparation is active. A failed check counts as busy.

    main took the maintenance lock and made this check before install, so the
    host service starts no worker and takes no attempt until the lock ends.
    """
    try:
        check()
    except (RuntimeError, OSError, ValueError, subprocess.SubprocessError) as exc:
        print("old native runtimes stay:", exc)
        return False
    return True


def install(payload, wipe_software=False):
    if os.geteuid() != 0:
        sys.exit("configure requires root")
    payload = Path(payload)
    config = json.loads((payload / "config.json").read_text())
    # Every setting is checked before a unit stops.
    settings(config)
    worker_input_cache(config)
    preparation = preparations.settings(config)
    if preparation is not None:
        # The host and the root launcher resolve projects from this view only.
        if not (payload / preparations.HOST_PROJECTS_FILE).exists():
            sys.exit("source preparation needs the payload's " + preparations.HOST_PROJECTS_FILE)
        preparations.parse_view((payload / preparations.HOST_PROJECTS_FILE).read_bytes())
    release = json.loads((payload / "release.json").read_text())
    cache_enabled = native_cache_config.enabled(config)
    outbox_enabled = bool(native_cache_config.outbox_arguments(config))
    import publisher_config
    publisher_config.check_payload(payload, config)
    trust = json.loads((payload / "trust.json").read_text())
    machine_identity(trust)
    # Check the catalog against the installed one before a unit stops.
    native_cache_config.plan(payload, release["toolchains"], cache_enabled)
    if cache_enabled:
        # Workers pack native artifacts remotely into their outboxes.
        if not outbox_enabled:
            sys.exit("a native cache head needs the cache outbox")
    replica_gateway = None
    if cache_enabled and profile_sync.replica(config):
        # The reader configuration names the gateway that serves the catalog.
        try:
            replica_gateway = profile_sync.gateway(payload / "native-lake-cache")
        except ValueError as error:
            sys.exit("native cache profile replica: " + str(error))
    if subprocess.check_output(["docker", "info", "--format", "{{.CgroupDriver}}"], text=True).strip() != "systemd":
        sys.exit("Docker must use its systemd cgroup driver for the shared host resource budget")
    arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(platform.machine())
    if release["architecture"] != arch:
        sys.exit("runtime and server architectures differ")
    # The build user checks every field of the pin before it uses it (software.py); root only passes it on.
    try:
        pin = json.loads((payload / "update-pin.json").read_text())
        if not isinstance(pin, dict):
            raise ValueError("the pin is not a JSON object")
    except (OSError, ValueError) as error:
        sys.exit("the host payload has no valid update pin: " + str(error))
    previous_image = installed_image()
    if preparation is not None:
        load_runtime_image(payload, config, release)
    native_executor.prepare(arch)
    # The build user's account is checked: it may read the identity now.
    own_identity()
    # A missing unit is normal on the first install. No attempt starts while
    # the files of the deployment change.
    global UNITS_STOPPED
    UNITS_STOPPED = True
    for unit in ("cuenca-topology.timer", "cuenca-topology.service", "cuenca-attempts.path", "cuenca-host.service"):
        subprocess.run(["systemctl", "stop", unit], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    previous_units = generic_units(INSTALLED_HOST / "systemd")
    dest = install_host_files(payload / "host")
    if not os.path.lexists("/var/lib/cuenca"):
        os.makedirs("/var/lib/cuenca")
    own_directory("/var/lib/cuenca")
    install_configuration(payload, trust)
    # The build user installs the runtime and the toolchains of the pin and checks them with the new configuration.
    if not install_software(pin, wipe_software):
        # The installed software stays: the host service starts again with it.
        subprocess.run(["systemctl", "start", "cuenca-host.service", "cuenca-attempts.path"],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        sys.exit("the software installation failed; the host service runs the installed software")
    # The old runtimes fill the OS disk. The host service removes the stores of old environments.
    idle = host_idle()
    keep = {release["image"], previous_image} if preparation is not None else set()
    native_executor.prune_runtimes(keep, idle)
    for path in ROOT_SOFTWARE:
        if path.is_dir() and not path.is_symlink():
            shutil.rmtree(path)
        elif os.path.lexists(path):
            path.unlink()
    # Root-owned and readable by the host service as /config/host-projects.json.
    preparations.install_view(payload)
    native_cache_config.install(payload, release["toolchains"], cache_enabled)
    if cache_enabled:
        # The replica belongs to root; only the profile sync changes it.
        publisher_config.own_catalog(user=0)
    write("/etc/cuenca/firewall.nft", (payload / "firewall.nft").read_text())
    run("nft", "-c", "-f", "/etc/cuenca/firewall.nft")
    private = Path("/etc/wireguard/cuenca.key").read_text().strip()
    wireguard = (payload / "wireguard.conf").read_text().replace("@PRIVATE_KEY@", private)
    write("/etc/wireguard/cuenca.conf", wireguard)
    copy_units(dest / "systemd", previous=previous_units)
    write('/etc/systemd/system/cuenca-host.service',native_executor.unit(config,'host'),0o644)
    write('/etc/systemd/system/cuenca-attempt@.service',native_executor.unit(config,'attempt'),0o644)
    # The process of an attempt ends itself at the attempt's deadline plus
    # ATTEMPT_MARGIN_SECONDS. This bound of the unit is for a process that
    # cannot: it follows the longest deadline that the host service takes.
    write("/etc/systemd/system/cuenca-attempt@.service.d/deadline.conf",
          "[Service]\nRuntimeMaxSec=" + str(ATTEMPT_MAX_DEADLINE_SECONDS + ATTEMPT_MARGIN_SECONDS) + "\n", 0o644)
    install_profile_sync(replica_gateway)
    if preparation is not None:
        # The host takes no preparation with a longer deadline; the capture ends itself at its expiry mark.
        write("/etc/systemd/system/cuenca-preparation@.service.d/deadline.conf",
              "[Service]\nRuntimeMaxSec=" + str(preparations.UNIT_RUNTIME_SECONDS) + "\n", 0o644)
    write("/etc/systemd/system/cuenca.slice", slice_unit(config), 0o644)
    run("systemctl", "daemon-reload")
    activate_host_network()
    if replica_gateway:
        # A new head gets the current profiles before its first attempt.
        sync_replica(replica_gateway)
    # Every machine runs the host service: it gives worker hosts to builds,
    # and it takes the attempts that a controller places here.
    if (payload / "topology-pin.json").exists():
        install_topology(payload)
        run("systemctl", "enable", "--now", "cuenca-topology.timer")
    else:
        subprocess.run(["systemctl", "disable", "--now", "cuenca-topology.timer"], capture_output=True)
        for item in ("topology-pin.json", "topology.json"):
            (Path("/etc/cuenca") / item).unlink(missing_ok=True)
    run("systemctl", "enable", "--now", "cuenca-host.service")
    publisher_config.wait_ready(config, release["toolchains"])
    if max_running_attempts(config) or preparation is not None:
        # The path unit was stopped above; it starts with the new files.
        run("systemctl", "enable", "--now", "cuenca-attempts.path")
    else:
        subprocess.run(["systemctl", "disable", "--now", "cuenca-attempts.path"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    # The caller removes its root-only payload after successful installation.


# The WireGuard configuration directory; its AppArmor profile allows only this place on Ubuntu.
WIREGUARD_DIR = '/etc/wireguard'


PROFILE_SYNC_DROPIN = "cuenca-attempt@.service.d/profile-sync.conf"


def profile_sync_command(gateway, catalog=native_cache_config.INSTALLED_ROOT):
    """The sync before the start of an attempt; systemd gives the attempt's name (%i)."""
    return ["/usr/bin/python3", "-I", "/opt/cuenca/deployment/host/profile_sync.py",
            "--gateway", profile_sync.parse_gateway(gateway), "--catalog", str(catalog), "--attempt", "%i"]


def install_profile_sync(gateway, systemd=Path("/etc/systemd/system")):
    """On a head with a replica of the catalog, sync it before each attempt.

    The drop-in adds a privileged ExecStartPre after the unit's preflight. A
    machine without a replica has no drop-in.
    """
    path = Path(systemd) / PROFILE_SYNC_DROPIN
    if gateway is None:
        path.unlink(missing_ok=True)
        return
    write(path, "[Service]\nExecStartPre=+" + " ".join(profile_sync_command(gateway)) + "\n", 0o644)


def sync_replica(gateway, catalog=native_cache_config.INSTALLED_ROOT):
    """Sync the replica once. A gateway failure keeps the installed static profiles."""
    ok, lines = profile_sync.sync_catalog(profile_sync.parse_gateway(gateway), catalog)
    for line in lines:
        print("profile sync:", line)
    if not ok:
        sys.exit("the native cache profile replica is not valid")


def prepare_data_filesystem(payload):
    config = json.loads((Path(payload) / "config.json").read_text())
    toolchains = len(json.loads((Path(payload) / "release.json").read_text())["toolchains"])
    enable_data_filesystem(config.get("data_gib", 0), Path(payload) / "host" / "systemd" / DATA_UNIT, toolchains=toolchains)


def additive(old, new):
    """Require all existing named entries to remain identical."""
    if any(new.get(key) != value for key, value in old.items()):
        raise ValueError("peer growth cannot remove or change existing entries")


def peer_routes(wireguard):
    routes = set()
    for line in wireguard.splitlines():
        key, separator, value = line.partition('=')
        if separator and key.strip() == 'AllowedIPs':
            for value in value.split(','):
                route = ipaddress.ip_network(value.strip())
                if route.version != 4 or route.prefixlen != 32:
                    raise ValueError('fleet peers need individual IPv4 routes')
                routes.add(str(route))
    return sorted(routes)


def installed_peer_routes():
    """The IPv4 host routes on the WireGuard interface; wg-quick made one for each peer."""
    output = subprocess.check_output(['ip', '-4', 'route', 'show', 'dev', 'cuenca'])
    routes = set()
    for line in (output.decode() if isinstance(output, bytes) else output).splitlines():
        words = line.split()
        if not words:
            continue
        try:
            route = ipaddress.ip_network(words[0])
        except ValueError:
            continue
        if route.version == 4 and route.prefixlen == 32:
            routes.add(str(route))
    return routes


def sync_peer_routes(wireguard):
    # syncconf updates WireGuard peers, but only wg-quick creates their routes. A peer that
    # left (an owner-managed worker's peer update after a removal) also loses its route.
    desired = peer_routes(wireguard)
    for route in desired:
        run('ip', '-4', 'route', 'replace', route, 'dev', 'cuenca')
    for route in sorted(installed_peer_routes() - set(desired)):
        run('ip', '-4', 'route', 'del', route, 'dev', 'cuenca')


def grow_peers(payload, removed=()):
    """Add peers, drop the `removed` ones, and replace the trust file, without taking maintenance mode or
    restarting any build service.

    A removed peer left the fleet after a drain (membership.remove): its peer entry goes; every other
    existing peer entry stays identical. The trust file of the payload replaces the installed one
    completely; it must give the role admin to this machine's certificate. The host service reads the
    new trust file for its next connection.
    """
    payload = Path(payload)
    removed = set(removed)
    dest = Path('/etc/cuenca')
    old = json.loads((dest / 'config.json').read_text())
    new = json.loads((payload / 'config.json').read_text())
    # Access-rule updates do not change machine identity or the runtime.
    old.pop('operator_cidrs', None)
    new.pop('operator_cidrs', None)
    # The release can differ: the build user installs the software of a release itself (software.py).
    if old != new:
        raise ValueError('peer growth cannot change the deployed machine')
    import publisher_config
    publisher_config.check_payload(payload,new)
    publisher_config.check_growth(payload,dest,new)
    new_peers = json.loads((payload / 'peers.json').read_text())
    if removed & set(new_peers):
        raise ValueError('a removed peer is still in the payload')
    additive({name: value for name, value in json.loads((dest / 'peers.json').read_text()).items() if name not in removed}, new_peers)
    trust = json.loads((payload / 'trust.json').read_text())
    machine_identity(trust)
    with topology.locked(dest):
        topology.check_install(payload, dest)
        if (payload / 'topology-pin.json').exists():
            mark = json.loads((payload / 'topology.json').read_bytes())
            servicetls.atomic_write(dest / 'topology.json', topology.canonical(dict(mark, complete=False)), 0o644)
        install_network(payload, trust)
        for item in ('peers.json', 'config.json'):
            servicetls.atomic_write(dest / item, (payload / item).read_bytes(), 0o644)
        if (payload / 'topology-pin.json').exists():
            install_topology(payload)


def install_topology(payload):
    for item in ('topology-pin.json', 'topology.json'):
        servicetls.atomic_write(Path('/etc/cuenca') / item, (payload / item).read_bytes(), 0o644)


def install_network(payload, trust):
    dest = Path('/etc/cuenca')
    # Check the complete firewall before changing any host files.
    run('nft', '-c', '-f', str(payload / 'firewall.nft'))
    private = Path('/etc/wireguard/cuenca.key').read_text().strip()
    wireguard = (payload / 'wireguard.conf').read_text().replace('@PRIVATE_KEY@', private)
    peer_routes(wireguard)
    # Ubuntu's AppArmor profile of wg-quick and wg reads only below /etc/wireguard, not /tmp.
    with tempfile.TemporaryDirectory(dir=WIREGUARD_DIR, prefix='.cuenca-') as temp:
        wgfile = Path(temp) / 'cuenca.conf'
        write(wgfile, wireguard)
        stripped = subprocess.check_output(['wg-quick', 'strip', str(wgfile)])
        syncfile = Path(temp) / 'sync.conf'
        syncfile.write_bytes(stripped)
        syncfile.chmod(0o600)
        run('wg', 'syncconf', 'cuenca', str(syncfile))
    sync_peer_routes(wireguard)
    write('/etc/wireguard/cuenca.conf', wireguard)
    servicetls.atomic_write(dest / 'firewall.nft', (payload / 'firewall.nft').read_bytes(), 0o600)
    run('nft', '-f', str(dest / 'firewall.nft'))
    servicetls.write_trust(TRUST, trust)


def main(payload, wipe_software=False):
    # The data filesystem comes first: the maintenance lock and every later
    # directory live on it.
    prepare_data_filesystem(payload)
    with maintenance_mode(), topology.locked():
        topology.check_install(Path(payload))
        install(payload, wipe_software)


if __name__ == "__main__":
    try:
        if sys.argv[2:] == ["--peers-only"]:
            grow_peers(sys.argv[1])
        elif sys.argv[2:3] == ["--peers-only"] and sys.argv[3:4] == ["--remove"] and len(sys.argv) == 5:
            grow_peers(sys.argv[1], [name for name in sys.argv[4].split(",") if name])
        elif sys.argv[2:] in ([], ["--wipe-software"]):
            main(sys.argv[1], sys.argv[2:] == ["--wipe-software"])
        else:
            sys.exit("usage: configure.py PAYLOAD [--peers-only [--remove NAMES] | --wipe-software]")
    except subprocess.CalledProcessError as error:
        # The command printed its own output; name it on one line, without a traceback.
        message = "configure: %s failed with exit status %d" % (" ".join(map(str, error.cmd))[:200], error.returncode)
    except (ValueError, RuntimeError, OSError) as error:
        message = "configure: " + str(error)
    except SystemExit as error:
        if error.code in (0, None):
            raise
        message = error.code
    else:
        sys.exit(0)
    # A complete installation that stopped no unit changed no running service.
    if sys.argv[2:3] != ["--peers-only"] and not UNITS_STOPPED:
        print(message, file=sys.stderr)
        sys.exit(REFUSED)
    sys.exit(message)
