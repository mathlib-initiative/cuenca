#!/usr/bin/env python3
"""Install or remove an owner-managed Cuenca worker on this machine. The machine owner needs no cluster access.

The machine owner runs these commands as root on a dedicated Debian 13 or Ubuntu 26.04 amd64
machine, with the public Cuenca tools release that the operator names. `request` needs
the `wg` command (apt-get install wireguard-tools) and OpenSSL 3.5 or later first:

  cuenca worker request --name NAME --public-ipv4 ADDRESS --cpus N --memory-mb N --slots N --data-gib N
                        [--min-free-bytes N] [--input-cache-max-bytes N --input-cache-max-entries N
                        --input-cache-min-free-bytes N] --output request.json
  cuenca worker install --auto-peers (--invitation FILE | --invitation-url HTTPS_URL) --sha256 DIGEST
                        --ssh-cidr CIDR [--ssh-cidr CIDR ...] [--ssh-port PORT] [--full]
  cuenca worker remove

`request` runs the prerequisite check of the installation (host/prerequisites.py
--check), makes the machine's installation UUID, its WireGuard private key
(/etc/wireguard/cuenca.key) and its service identity (/etc/cuenca/identity: an
ML-DSA-87 key and a self-signed certificate), and writes a public request without
secrets: it holds the WireGuard public key and the certificate. The private keys stay
on this machine.

`install` reads the invitation from the operator and checks its SHA-256, every
field, this machine's UUID, WireGuard key and certificate, and the pinned tools
release. It then runs the shared host prerequisites, renders the host payload from
the invitation's structured fields, and runs the shared host configuration. The
record /etc/cuenca/invitation.json holds the SHA-256, the generation and the peer
revision of the last invitation that the installer tried, and whether its
installation is complete. The host service reports a complete one, and the
operator's activation reads the report from a build head. With --auto-peers,
the invitation also pins the operator key for signed network updates.

The installation is the root part of the worker: the host programs that root runs,
the units, the settings, the peers, the trust file and the publisher destination. The
build user (UID 10001) then downloads, checks and installs the runtime and the
toolchains of the invitation's release in its software folder (host/software.py);
with --full it first empties the folder. After that, the worker installs the software of each
new release itself: the request controller sends it the update pin. The owner
installs again only when the root part changes; the operator then exports a new
invitation.

The invitation is JSON, not an archive or a script: no file path, shell text or
WireGuard hook from it is executed. The SSH sources and port of the firewall are the
owner's own values. A repeated install with the same invitation changes nothing
else. With the same root part, a new invitation updates only the peers: it adds and
removes WireGuard peers, their routes and their firewall rules, and replaces the
trust file. Each export has a higher generation; the installer refuses an
invitation older than the installed one.

The operator holds no SSH access to this machine and never sees its private keys. The
invitation holds no secret: the trust file gives the certificates of the services that
call this machine's host service (the control services and the build heads) and their
roles. The SHA-256 of the invitation must come from the operator through a channel that
the owner trusts.

`remove` stops and removes what `request` and `install` made: the units, the build
user and its group, the firewall table, the WireGuard interface, its configuration
and key, /opt/cuenca (with the tools), /etc/cuenca, /etc/cuenca-worker, the AppArmor
profile and the data image. It leaves the packages, and nftables.service stays
disabled. It acts only when /etc/cuenca-worker exists and refuses a control node.
A second run removes nothing.
"""
import argparse
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import platform
import shutil
import stat
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
for _path in (ROOT / "scripts", ROOT / "host"):
    if str(_path) not in sys.path:
        sys.path.insert(0, str(_path))

import cluster_install  # noqa: E402
from contracts import settings  # noqa: E402
from host_identity import new_instance_id  # noqa: E402
import owner_workers  # noqa: E402
from native_executor import RUNTIME_USER  # noqa: E402
import prerequisites  # noqa: E402
import runtime_fetch  # noqa: E402
import servicetls  # noqa: E402

LOCAL = Path("/etc/cuenca-worker")
KEY = Path("/etc/wireguard/cuenca.key")
HOST_CONFIG = Path("/etc/cuenca/config.json")
# Beside HOST_CONFIG: the machine's identity (host/configure.py IDENTITY) and the record of the installed
# invitation, which the host service reports (host/launch.py INVITATION).
IDENTITY, INVITATION = servicetls.HOST_IDENTITY.name, "invitation.json"
DEPLOYMENT = Path("/opt/cuenca/deployment/host")
TOOLS_MANIFEST = ROOT.parent / "release.json"
MAX_MANIFEST = 1024 * 1024


class Local:
    """Runs the shared host programs on this machine, as the operator's installer runs them over SSH."""

    def __init__(self, runner=subprocess.run):
        self.runner = runner

    def ssh(self, node, args, **kwargs):
        return self.runner([str(a) for a in args], check=True, **kwargs)


def bounded(path, maximum):
    with Path(path).open("rb") as stream:
        if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
            raise ValueError(str(path) + " must be a regular file")
        data = stream.read(maximum + 1)
    if len(data) > maximum:
        raise ValueError(str(path) + " is too large")
    return data


def write_public(path, document):
    """Write a public file as a new file of our own: an existing link or file at the path is replaced, not followed."""
    servicetls.atomic_write(path, (json.dumps(document, indent=2, sort_keys=True) + "\n").encode(), 0o644)


def local_request(local):
    path = Path(local) / "request.json"
    return json.loads(bounded(path, owner_workers.MAX_DOCUMENT)) if path.exists() else None


def public_key(key, runner):
    info = Path(key).lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
        raise ValueError("the WireGuard private key must be a private regular file: " + str(key))
    private = Path(key).read_text().strip()
    return owner_workers.wireguard_key(
        runner(["wg", "pubkey"], input=private, capture_output=True, text=True, check=True).stdout.strip())


def ensure_key(key, runner):
    """Make the WireGuard private key once; it never leaves this machine."""
    key = Path(key)
    if not key.exists():
        try:
            private = runner(["wg", "genkey"], capture_output=True, text=True, check=True).stdout.strip()
        except FileNotFoundError:
            raise ValueError("the wg command is missing; install wireguard-tools first (apt-get install wireguard-tools)") from None
        key.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd = os.open(key, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w") as stream:
            stream.write(private + "\n")
    return public_key(key, runner)


def ensure_identity(directory, name, runner):
    """Make the service identity of this machine once (servicetls.identity_script); give its certificate.

    The key never leaves this machine. Only root reads a new key. The installation (configure.py)
    gives the build user (group 10001) read access after it checks the build user's account: the
    host service and the attempts use the key, as on a managed machine (servicetls.HOST_IDENTITY).
    """
    script = servicetls.identity_script(directory, "owner-managed %s host" % name, "host")
    try:
        made = runner(["sh", "-c", script], capture_output=True, text=True, check=True).stdout
    except subprocess.CalledProcessError as error:
        raise ValueError("the identity in %s was not made; OpenSSL 3.5 or later is necessary: %s"
                         % (directory, (error.stderr or "").strip())) from None
    return cluster_install.read_certificate(made)


def make_request(fields, local=LOCAL, key=KEY, host_config=HOST_CONFIG, runner=subprocess.run, architecture=None):
    """The public request of this machine. A repeated request with the same values gives the same request."""
    architecture = architecture or prerequisites.MACHINES.get(platform.machine())
    document = dict(fields, version=1, kind=owner_workers.REQUEST_KIND, dedicated_host=True, architecture=architecture)
    previous = local_request(local)
    if previous is not None:
        if {k: v for k, v in previous.items() if k not in ("instance_id", "wireguard_public_key", "certificate")} != document:
            raise ValueError("this machine already has a request with other values (" + str(Path(local) / "request.json") + ")")
        instance_id = previous["instance_id"]
    else:
        instance_id = new_instance_id()
    # Check every field before a key is made.
    owner_workers.validate_request(dict(document, instance_id=instance_id, wireguard_public_key=None, certificate=None), keys=False)
    # A machine that holds another Cuenca installation is refused.
    prerequisites.check_identity(instance_id, Path(host_config))
    # The installation's own check, before the first message to the operator.
    missing = check_prerequisites(dict(document, instance_id=instance_id, min_free_bytes=settings(document)["min_free_bytes"]),
                                  architecture, runner)
    if missing:
        print("The installation adds these packages:", " ".join(missing), flush=True)
    document.update(instance_id=instance_id, wireguard_public_key=ensure_key(key, runner),
                    certificate=ensure_identity(Path(host_config).parent / IDENTITY, document["name"], runner))
    if previous is not None and previous["wireguard_public_key"] != document["wireguard_public_key"]:
        raise ValueError("the WireGuard key differs from the recorded request")
    if previous is not None and previous["certificate"] != document["certificate"]:
        raise ValueError("the identity in " + str(Path(host_config).parent / IDENTITY) + " differs from the recorded request")
    owner_workers.validate_request(document)
    Path(local).mkdir(mode=0o700, parents=True, exist_ok=True)
    servicetls.atomic_write(Path(local) / "request.json", (json.dumps(document, indent=2, sort_keys=True) + "\n").encode())
    return document


def check_prerequisites(node, architecture, runner):
    """Run the prerequisite check of the installation with one toolchain; return the packages that it adds."""
    result = runner(["python3", "-c", (ROOT / "host/prerequisites.py").read_text(),
                     *prerequisites.arguments(node, architecture, check_only=True)], capture_output=True, text=True)
    if result.returncode != 0:
        # The program ends with one line: the cause and the value to change.
        lines = (result.stderr or "").strip().splitlines()
        raise ValueError(lines[-1] if lines else "the prerequisite check failed")
    return json.loads(result.stdout)["missing_packages"]


def download_invitation(url, connection=http.client.HTTPSConnection):
    """Fetch a presigned HTTPS invitation. The URL can hold a signature, so no message names it."""
    try:
        parsed = runtime_fetch.check_url(url)
    except ValueError:
        raise ValueError("the invitation URL must be HTTPS without user credentials or fragment") from None
    try:
        conn = connection(parsed.hostname, parsed.port or 443, timeout=30)
        try:
            # HTTPSConnection verifies the certificate and follows no redirect.
            conn.request("GET", parsed.path + ("?" + parsed.query if parsed.query else ""),
                         headers={"Accept-Encoding": "identity", "User-Agent": "cuenca-worker/1"})
            response = conn.getresponse()
            status = response.status
            data = response.read(owner_workers.MAX_DOCUMENT + 1) if status == 200 else b""
        finally:
            conn.close()
    except (OSError, http.client.HTTPException):
        raise ValueError("the invitation download failed") from None
    if status != 200:
        raise ValueError("the invitation download answered status %d; redirects are not followed" % status)
    if len(data) > owner_workers.MAX_DOCUMENT:
        raise ValueError("the invitation exceeds its size bound")
    return data


def read_invitation(path=None, url=None, sha256=None, connection=http.client.HTTPSConnection):
    if (path is None) == (url is None):
        raise ValueError("give an invitation file or an invitation URL")
    if not isinstance(sha256, str) or not owner_workers.HEX64.fullmatch(sha256):
        raise ValueError("--sha256 must be the invitation's SHA-256 from the operator")
    data = download_invitation(url, connection) if url is not None else bounded(path, owner_workers.MAX_DOCUMENT)
    if hashlib.sha256(data).hexdigest() != sha256:
        raise ValueError("the invitation's SHA-256 differs from --sha256")
    return owner_workers.validate_invitation(json.loads(data))


def check_local_identity(invitation, sha256, local=LOCAL, key=KEY, host_config=HOST_CONFIG, runner=subprocess.run):
    """Check this machine's identity and return the record of its latest invitation (INVITATION), if any."""
    request = local_request(local)
    if request is None:
        raise ValueError("this machine has no request; run `cuenca worker request` first")
    own = servicetls.certificate_der(owner_workers.own_certificate(invitation))
    if (request["name"], request["instance_id"], request["wireguard_public_key"]) != (
            invitation["name"], invitation["instance_id"], invitation["wireguard_public_key"]
    ) or servicetls.certificate_der(request["certificate"]) != own:
        raise ValueError("the invitation belongs to another machine or request")
    if public_key(key, runner) != invitation["wireguard_public_key"]:
        raise ValueError("this machine's WireGuard key differs from the invitation")
    host = invitation["host"]
    for field in ("public_ipv4", "cpus", "memory_mb", "slots", "data_gib", "min_free_bytes", "worker_input_cache"):
        if field in request and request[field] != host.get(field):
            raise ValueError("the invitation's " + field + " differs from this machine's request")
    if request.get("worker_input_cache") != host.get("worker_input_cache"):
        raise ValueError("the invitation's worker_input_cache differs from this machine's request")
    prerequisites.check_identity(invitation["instance_id"], Path(host_config))
    installed = Path(host_config).parent / INVITATION
    if not installed.exists():
        return None
    previous = json.loads(bounded(installed, 4096))
    # The record keeps the latest attempted generation even if the last installation failed.
    if previous.get("sha256") != sha256 and (
            previous.get("generation", 0) >= invitation["generation"]
            or previous.get("peer_revision", 0) > invitation["peer_revision"]):
        raise ValueError("this invitation is older than the installed one")
    return previous


def check_tools(invitation, manifest=TOOLS_MANIFEST):
    """These tools must be the release that the invitation pins, with the same runtime."""
    try:
        data = bounded(manifest, MAX_MANIFEST)
    except FileNotFoundError:
        raise ValueError("these tools have no release manifest; install the pinned tools release") from None
    pin = invitation["tools"]
    if hashlib.sha256(data).hexdigest() != pin["manifest_sha256"]:
        raise ValueError("these tools are not the pinned release " + pin["version"] + "; install it with its manifest SHA-256")
    document = json.loads(data)
    runtime = document.get("runtime")
    if isinstance(runtime, dict):
        runtime = {key: value for key, value in runtime.items() if key in owner_workers.RELEASE_FIELDS}
    # The invitation pins deployment toolchains separately from the published runtime.
    if document.get("version") != pin["version"] or runtime != cluster_install.published_runtime(invitation["release"]):
        raise ValueError("the tools release and the invitation's runtime differ")


def ssh_sources(cidrs, port):
    networks = sorted({str(ipaddress.IPv4Network(cidr)) for cidr in cidrs or []})
    if not networks or any(ipaddress.IPv4Network(cidr).prefixlen < 24 for cidr in networks):
        raise ValueError("give the owner's SSH sources with --ssh-cidr, each an IPv4 /24 or narrower")
    if type(port) is not int or not 1 <= port <= 65535:
        raise ValueError("invalid SSH port")
    return networks


def build_payload(invitation, payload, ssh_cidrs, ssh_port=22):
    """Render the host payload from the invitation's validated fields with the shared payload writer."""
    host = dict(invitation["host"], operator_cidrs=ssh_sources(ssh_cidrs, ssh_port))
    if ssh_port != 22:
        host["ssh_port"] = ssh_port
    name = invitation["name"]
    network = {name: host}
    keys = {name: invitation["wireguard_public_key"]}
    for peer in invitation["peers"]:
        # This machine reaches every peer at its public endpoint.
        network[peer["name"]] = dict(overlay_ipv4=peer["overlay_ipv4"], public_ipv4=peer["endpoint_ipv4"])
        keys[peer["name"]] = peer["public_key"]
    config = dict(host)
    # The trust of the host service: the callers' certificates, and this machine's own with the role admin.
    cluster_install.write_host_payload(payload, name, network, keys, invitation["release"], config, invitation["trust"], {},
                                       invitation.get("publisher"))
    if "topology" in invitation:
        import topology_sign
        topology_sign.stage(payload, invitation["topology"])
    return config


def peer_update(config, payload, host_config=HOST_CONFIG, deployment=DEPLOYMENT):
    """Whether a peer update installs the payload: the machine, the upload policy and the deployment files match
    the installation (the root part). Else the machine needs the complete installation.

    The software of a new release does not count; the worker installs it itself.
    """
    host_config, payload = Path(host_config), Path(payload)
    if not host_config.exists():
        return False

    def core(value):
        return {key: item for key, item in value.items() if key != "operator_cidrs"}
    if core(json.loads(host_config.read_text())) != core(config):
        return False
    installed_policy, policy = host_config.parent / "cache-publisher.json", payload / "cache-publisher.json"
    if installed_policy.exists() != policy.exists():
        return False
    if policy.exists() and installed_policy.read_bytes() != policy.read_bytes():
        return False
    # The files of the root part, as the compatibility key counts them; the build user runs the others from the runtime.
    try:
        installed = owner_workers.root_files(Path(deployment))
    except ValueError:
        # The installation lacks a root program of these tools.
        return False
    return owner_workers.root_files(payload / "host") == installed


def run_step(ops, host, name, args, refused=None, **kwargs):
    """Run one program of the installation. It prints its own cause of a failure on one line.

    `refused` runs when the program refused before it changed the machine (CONFIGURE_REFUSED)."""
    try:
        ops.ssh(host, args, **kwargs)
    except subprocess.CalledProcessError as error:
        if refused is not None and error.returncode == cluster_install.CONFIGURE_REFUSED:
            refused()
        raise ValueError("%s failed with exit status %d; correct the cause above and run the same command again"
                         % (name, error.returncode)) from None


def install(invitation, sha256, ssh_cidrs, ssh_port=22, full=False, *, local=LOCAL, key=KEY, host_config=HOST_CONFIG,
            deployment=DEPLOYMENT, tools_manifest=TOOLS_MANIFEST, runner=subprocess.run, seconds=1800,
            staging=Path("/var/tmp")):
    """Install or update this machine from a verified invitation; give the record of the installed invitation."""
    previous = check_local_identity(invitation, sha256, local, key, host_config, runner)
    path = Path(host_config).parent / INVITATION
    record = dict(sha256=sha256, generation=invitation["generation"], peer_revision=invitation["peer_revision"])
    check_tools(invitation, tools_manifest)
    networks = ssh_sources(ssh_cidrs, ssh_port)
    if os.environ.get("SSH_CONNECTION"):
        prerequisites.check_ssh(os.environ["SSH_CONNECTION"], networks, ssh_port)
    else:
        print("No SSH session information. Verify the owner SSH sources and port before reconnecting.", file=sys.stderr)
    host, release = invitation["host"], invitation["release"]
    ops = Local(runner)
    print("Check and prepare this machine", flush=True)
    run_step(ops, host, "the prerequisite check", ["python3", "-c", (ROOT / "host/prerequisites.py").read_text(),
                                                   *cluster_install.prerequisite_arguments(host, release)], timeout=seconds)
    payload = Path(tempfile.mkdtemp(prefix="cuenca-worker-", dir=staging))
    try:
        config = build_payload(invitation, payload, ssh_cidrs, ssh_port)
        import topology
        topology.check_install(payload, path.parent)
        peers_only = (not full and previous is not None and previous.get("complete") is True
                      and ("topology" not in invitation or (path.parent / "topology-pin.json").exists())
                      and peer_update(config, payload, host_config, deployment))
        # A complete installation that configure refuses in its checks changes nothing: the record stays.
        kept = path.read_bytes() if path.exists() else None

        def restore():
            if kept is None:
                path.unlink(missing_ok=True)
            else:
                servicetls.atomic_write(path, kept, 0o644)
        if not peers_only:
            # The host service reports an invitation only after its complete installation.
            servicetls.atomic_write(path, owner_workers.canonical(dict(record, complete=False)) + b"\n", 0o644)
        print("Configure:", "update the peers" if peers_only else "install", flush=True)
        # --full also gives the build user an empty software folder: the owner's installation replaces the software.
        option = ["--peers-only"] if peers_only else ["--wipe-software"] if full else []
        run_step(ops, host, "the host configuration", ["python3", payload / "host/configure.py", payload] + option,
                 refused=None if peers_only else restore)
    finally:
        shutil.rmtree(payload, ignore_errors=True)
    servicetls.atomic_write(path, owner_workers.canonical(dict(record, complete=True)) + b"\n", 0o644)
    return record


# What `request` and `install` make, besides the units (/etc/systemd/system/cuenca*) and the build user.
DATA_IMAGE = prerequisites.DATA_IMAGE
DATA_MOUNT = Path("/var/lib/cuenca")
# The owner's folder goes last: a later run after a failure finds it and repeats the removal.
INSTALLED_PATHS = (Path("/opt/cuenca"), Path("/etc/cuenca"), Path("/etc/wireguard/cuenca.conf"), KEY, DATA_MOUNT, LOCAL)
APPARMOR_PROFILE = Path("/etc/apparmor.d/cuenca-bubblewrap")


def remove(root=Path("/"), runner=subprocess.run):
    """Stop and remove the worker installation of this machine; return what was removed.

    It acts only on a machine with the owner's folder (LOCAL), which `request` makes first
    and which it removes last, and it refuses a control node. root is the file system root
    (a test gives another one). A second run removes nothing.
    """
    def at(path):
        return Path(root) / str(path).lstrip("/")

    def present(*args):
        return runner(list(args), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0

    def run(*args):
        runner(list(args), check=True, stdout=subprocess.DEVNULL)

    if os.path.lexists(at(prerequisites.CONTROL_RECEIPT)):
        raise ValueError("this machine is a control node; remove refuses it")
    if not os.path.lexists(at(LOCAL)):
        return []
    removed = []
    systemd = at("/etc/systemd/system")
    units = sorted(path.name for path in systemd.glob("cuenca*")) if systemd.is_dir() else []
    # The work stops first, also when an earlier run removed the unit files; the slice holds every
    # build process. Then the other units stop; the data unit unmounts the data filesystem last.
    present("systemctl", "stop", "cuenca-attempts.path", "cuenca-host.service", "cuenca-attempt@*.service",
            "cuenca-preparation@*.service", "cuenca-software-*.service", "cuenca.slice")
    stoppable = [name for name in units if not name.endswith(".d") and "@." not in name]
    stoppable.sort(key=lambda name: name == "cuenca-data.service")
    for name in stoppable:
        present("systemctl", "disable", "--now", name)
    interface = present("ip", "link", "show", "cuenca")
    if interface or os.path.lexists(at("/etc/wireguard/cuenca.conf")):
        present("systemctl", "disable", "--now", "wg-quick@cuenca.service")
    if present("ip", "link", "show", "cuenca"):
        run("ip", "link", "delete", "cuenca")
    if interface:
        removed.append("the WireGuard interface cuenca")
    if present("nft", "list", "table", "inet", "cuenca"):
        run("nft", "delete", "table", "inet", "cuenca")
        removed.append("the firewall table inet cuenca")
    if present("findmnt", "--mountpoint", str(DATA_MOUNT)):
        run("umount", "--detach-loop", str(DATA_MOUNT))
        removed.append("the data filesystem mount at " + str(DATA_MOUNT))
    if os.path.lexists(at(DATA_IMAGE)):
        size = at(DATA_IMAGE).lstat().st_size
        at(DATA_IMAGE).unlink()
        removed.append("%s (%d GiB)" % (DATA_IMAGE, size // 1024**3))
    if os.path.lexists(at(APPARMOR_PROFILE)):
        present("apparmor_parser", "--remove", str(at(APPARMOR_PROFILE)))
        at(APPARMOR_PROFILE).unlink()
        removed.append(str(APPARMOR_PROFILE))
    if present("getent", "passwd", RUNTIME_USER):
        run("userdel", RUNTIME_USER)
        removed.append("the user " + RUNTIME_USER)
    if present("getent", "group", RUNTIME_USER):
        run("groupdel", RUNTIME_USER)
        removed.append("the group " + RUNTIME_USER)
    for name in units:
        path = systemd / name
        if path.is_dir() and not path.is_symlink():
            shutil.rmtree(path)
        else:
            path.unlink()
        removed.append(str(Path("/etc/systemd/system") / name))
    if units:
        present("systemctl", "daemon-reload")
        present("systemctl", "reset-failed")
    for path in INSTALLED_PATHS:
        if at(path).is_dir() and not at(path).is_symlink():
            shutil.rmtree(at(path))
        elif os.path.lexists(at(path)):
            at(path).unlink()
        else:
            continue
        removed.append(str(path))
    return removed


def parser():
    parser = argparse.ArgumentParser(prog="cuenca worker", description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="action", required=True)
    p = sub.add_parser("request", help="make this machine's identity and key, and write its public request")
    p.add_argument("--name", required=True)
    p.add_argument("--public-ipv4", required=True)
    for option in ("--cpus", "--memory-mb", "--slots", "--data-gib"):
        p.add_argument(option, type=int, required=True)
    p.add_argument("--min-free-bytes", type=int)
    p.add_argument("--input-cache-max-bytes", type=int)
    p.add_argument("--input-cache-max-entries", type=int)
    p.add_argument("--input-cache-min-free-bytes", type=int)
    p.add_argument("--output", required=True, help="public request file for the operator")
    p = sub.add_parser("install", help="install or update this machine from an invitation")
    source = p.add_mutually_exclusive_group(required=True)
    source.add_argument("--invitation", help="invitation file")
    source.add_argument("--invitation-url", help="presigned HTTPS URL of the invitation; it is not printed")
    p.add_argument("--sha256", required=True, help="the invitation's SHA-256 from the operator")
    p.add_argument("--ssh-cidr", action="append", required=True, help="the owner's SSH source network (repeat)")
    p.add_argument("--ssh-port", type=int, default=22)
    p.add_argument("--auto-peers", action="store_true", help="accept signed automatic peer and head updates")
    p.add_argument("--full", action="store_true", help="reinstall the host services and the software; the machine must be idle")
    p.add_argument("--transfer-seconds", type=int, default=1800)
    sub.add_parser("remove", help="stop and remove the worker installation of this machine")
    return parser


def main(argv=None):
    args = parser().parse_args(argv)
    if os.geteuid() != 0:
        raise ValueError("run as root on the dedicated worker machine")
    if args.action == "request":
        fields = dict(name=args.name, public_ipv4=args.public_ipv4, cpus=args.cpus, memory_mb=args.memory_mb,
                      slots=args.slots, data_gib=args.data_gib)
        if args.min_free_bytes is not None:
            fields["min_free_bytes"] = args.min_free_bytes
        cache = (args.input_cache_max_bytes, args.input_cache_max_entries, args.input_cache_min_free_bytes)
        if any(value is not None for value in cache):
            if None in cache:
                raise ValueError("the worker input cache needs all three --input-cache options")
            fields["worker_input_cache"] = dict(max_bytes=cache[0], max_entries=cache[1], min_free_bytes=cache[2])
        write_public(args.output, make_request(fields))
        print("Send this public request to the cluster operator:", args.output)
    elif args.action == "remove":
        removed = remove()
        print("Removed:" if removed else "This machine holds no owner-managed worker installation (" + str(LOCAL) + ").")
        for item in removed:
            print("  " + item)
    else:
        invitation = read_invitation(args.invitation, args.invitation_url, args.sha256)
        if "topology" in invitation and not args.auto_peers:
            raise ValueError("this invitation enables signed automatic network updates; accept them with --auto-peers")
        report = install(invitation, args.sha256, args.ssh_cidr, args.ssh_port, args.full, seconds=args.transfer_seconds)
        print("Installed the invitation of generation %d (peer revision %d). Tell the cluster operator: "
              "`owner activate` reads it from this machine's host service." % (report["generation"], report["peer_revision"]))


def entrypoint(argv=None):
    try:
        main(argv)
    except subprocess.CalledProcessError as exc:
        # The command can be a whole program text; name only its first words.
        sys.exit("worker: %s failed with exit status %d" % (" ".join(str(a) for a in exc.cmd[:2]), exc.returncode))
    except (ValueError, KeyError, OSError) as exc:
        sys.exit("worker: " + str(exc))


if __name__ == "__main__":
    entrypoint()
