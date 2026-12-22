"""Install the control services of a cluster on its control node, from the cluster directory.

Every function takes the cluster operations (cluster.StaticCluster, or a provider
adapter of cluster_install.Operations). The settings come from the cluster directory
(observer.json, intake.json, cache-service.json) and the secrets from the secrets
directory. Secrets travel only on SSH stdin; receipts hold no secret.

  cache           the cache service (go/cmd/cuenca-cache): publication, the private
                  read gateway and client exports; it holds the bucket credential
  intake_tunnel   optional pinned Cloudflare connector for the controller's public API
  observer        read-only observer API for an independent dashboard

Each command refuses a cluster directory that is not committed or whose service inputs or
inventory differ from the installed ones (cluster_install.require_applied): run apply first.
Each installer program runs on the control node as root and validates its payload there
before it changes the active service. Receipts go to <state>/services/<name>.json.
"""
import base64
import hashlib
import json
from pathlib import Path
import stat
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
for _path in (ROOT / "scripts", ROOT / "host"):
    if str(_path) not in sys.path:
        sys.path.insert(0, str(_path))

from cluster_install import (HOST_PORT, certificate, control_name, deployed_release, describe, load_certificates,  # noqa: E402
                             load_json, require_applied, save)
from contracts import is_head, listener_port  # noqa: E402
import control_install  # noqa: E402
from deployment import OBSERVER_TOKEN, TUNNEL_CREDENTIALS  # noqa: E402


def control(ops):
    """The control node, and the machines in service: an owner-managed worker that is not active is not listed."""
    from owner_workers import service_inventory
    inventory = service_inventory(ops)
    name = control_name(inventory)
    return name, inventory[name], inventory


def receipt_path(ops, service):
    directory = ops.state / "services"
    directory.mkdir(mode=0o700, exist_ok=True)
    return directory / (service + ".json")


def run_installer(ops, node, program, data, seconds, check=None):
    """Send one installer program and its stdin payload to a node; give its JSON receipt."""
    source = (ROOT / "host" / program).read_text()
    io = dict(input=data) if isinstance(data, (bytes, bytearray)) else dict(stdin=data)
    result = ops.ssh(node, ["python3", "-c", source], capture_output=True, timeout=seconds, **io)
    if result.stderr:
        sys.stderr.buffer.write(result.stderr)
    receipt = json.loads(result.stdout)
    if check is not None:
        check(receipt)
    return receipt


def record(ops, service, receipt, output=None):
    save(receipt_path(ops, service), receipt)
    if output is not None:
        Path(output).write_text(json.dumps(receipt, indent=2, sort_keys=True) + "\n")
        Path(output).chmod(0o600)
    return receipt


# Cache service


def cache(ops, output=None):
    """Install or reconcile the cache service with the current membership and cache-service.json.

    With the store secrets, the configured store credentials travel on stdin. Without
    them, the control node keeps the installed credentials; the first installation needs them.
    """
    import publisher_fleet
    require_applied(ops)
    receipt = publisher_fleet.reconcile_configured(ops, require=True, credentials=publisher_fleet.store_credentials(ops))
    return record(ops, "cache", receipt, output)


# Observation


def observer_projects(policy, projects):
    """Refuse observer projects that the policy's observer does not cover.

    The operator adds "observer": {"projects": [...]} to the access of policy.json and
    runs apply; the installer never widens its projects.
    """
    observer = (policy.get("access") or {}).get("observer")
    if not isinstance(observer, dict):
        raise ValueError("observation needs \"observer\": {\"projects\": [...]} in the access of policy.json; "
                         "add it with the projects to observe and run apply")
    missing = sorted(set(projects) - set(observer.get("projects") or []))
    if missing:
        raise ValueError("the controller's observer does not cover the projects " + ", ".join(missing)
                         + "; add them to the observer projects in policy.json and run apply")


# Optional Cloudflare connector for the controller's public API (127.0.0.1:8097)


def intake_tunnel(ops, binary_path, output=None):
    """Install the pinned Cloudflare connector for an existing named tunnel; creates no tunnel or DNS record.

    The host name comes from intake.json, the tunnel credentials from the secrets directory
    (tunnel-credentials.json), and the architecture from the deployed release.
    """
    from intake_tunnel_install import ASSETS, VERSION, canonical, validate
    require_applied(ops)
    intake = ops.deployment.intake()
    if intake is None:
        raise ValueError("the intake tunnel needs intake.json in " + str(ops.deployment.path))
    hostname = intake["hostname"]
    release = deployed_release(ops.state)
    if release is None:
        raise ValueError("no deployed release; run apply first")
    architecture = release["architecture"]
    credentials = json.loads(ops.secrets.read(TUNNEL_CREDENTIALS, 8192))
    config = dict(hostname=hostname, tunnel_id=credentials.get("TunnelID"),
                  account_id=credentials.get("AccountTag"), architecture=architecture)
    validate(config, credentials)
    size, expected = ASSETS[architecture]
    binary = Path(binary_path)
    info = binary.lstat()
    if binary.resolve() != binary.absolute() or not stat.S_ISREG(info.st_mode) or info.st_size != size:
        raise ValueError("tunnel binary must be the pinned regular release asset")
    header = canonical(dict(version=1, config=config, credentials=credentials))

    def check(receipt):
        if (receipt.get("hostname") != hostname or receipt.get("binary_sha256") != expected
                or receipt.get("tunnel_id") != config["tunnel_id"] or receipt.get("connector_ready") is not True):
            raise ValueError("tunnel installation receipt differs")
    # One private stream; no credential values enter argv, shell text, or receipts.
    with tempfile.TemporaryFile() as payload:
        payload.write(header)
        digest = hashlib.sha256()
        with binary.open("rb") as stream:
            while chunk := stream.read(1024 * 1024):
                payload.write(chunk)
                digest.update(chunk)
        if digest.hexdigest() != expected:
            raise ValueError("tunnel binary checksum differs")
        payload.seek(0)
        _, node, _ = control(ops)
        receipt = run_installer(ops, node, "intake_tunnel_install.py", payload, 240, check)
    receipt["cloudflared_version"] = VERSION
    return record(ops, "intake-tunnel", receipt, output)


# Observer


def observer_settings(service):
    """Check the operator's observer settings (observer.json): a private listener and the projects."""
    import ipaddress
    from build_observer import NAME
    if not isinstance(service, dict) or set(service) != {"listen", "projects"}:
        raise ValueError("observer configuration takes exactly a private listen address and projects")
    address, _, port = str(service["listen"]).rpartition(":")
    try:
        ip = ipaddress.IPv4Address(address)
    except ValueError:
        ip = None
    if ip is None or not ip.is_private or ip.is_unspecified or not listener_port(port, "observer"):
        raise ValueError("the observer listens on an explicit private IPv4 address and port")
    projects = service["projects"]
    if (not isinstance(projects, list) or not projects
            or any(not isinstance(item, str) or not NAME.fullmatch(item) for item in projects)):
        raise ValueError("observer projects must list at least one project name")
    return service


def observer_config(service, inventory, certificates):
    """The observer's configuration: the operator's listener and projects, the inventory's machines and
    the recorded certificates (cluster_install.CERTIFICATES).

    The observer reads no state: it calls the controller and each host service with its own identity,
    which systemd gives it (observer_install.CREDENTIALS).
    """
    from observer_install import CREDENTIALS
    observer_settings(service)
    control = control_name(inventory)
    config = dict(listen=service["listen"], projects=service["projects"], token_file=CREDENTIALS + "token",
                  identity=dict(key=CREDENTIALS + "identity-key", certificate=CREDENTIALS + "identity-certificate"),
                  # The observer runs on the control node, where the controller's private API listens on loopback.
                  controller=dict(url=control_install.PRIVATE_URL, certificate=certificate(certificates, control, "controller")),
                  # The build machines; a control node runs no host service. Every build head shows as "head".
                  machines=[dict(name=name, role="head" if is_head(node) else "worker",
                                 url="https://" + node["overlay_ipv4"] + ":%d" % HOST_PORT, certificate=certificate(certificates, name, "host"))
                            for name, node in sorted(inventory.items()) if node["role"] != "control"])
    # The control node validates the complete configuration before activation.
    return config


def observer(ops, output=None):
    """Install the observer, or install it again after membership changes.

    The settings come from observer.json and the bearer token from the secrets directory
    (observer-token). The observer calls the controller and each machine in service with its
    own identity (role observer), which the installation made on the control node.
    """
    from observer_install import FILES
    require_applied(ops)
    service = ops.deployment.observer()
    if service is None:
        raise ValueError("the observer needs observer.json in " + str(ops.deployment.path))
    name, node, inventory = control(ops)
    config = observer_config(service, inventory, load_certificates(ops.state))
    # The controller gives the role observer the policy's observer projects; they must cover these.
    observer_projects(ops.controller_policy(), config["projects"])
    token = ops.secrets.read(OBSERVER_TOKEN, 4096).decode().strip()
    payload = dict(files={file: base64.b64encode((ROOT / "host" / file).read_bytes()).decode() for file in sorted(FILES)},
                   config=config, token=token)
    receipt = run_installer(ops, node, "observer_install.py", json.dumps(payload).encode(), 180)
    receipt["node"] = name
    return record(ops, "observer", receipt, output)


def refresh_observer(ops):
    """Install an installed observer again after membership changes; a failure does not undo membership."""
    if not receipt_path(ops, "observer").is_file():
        return False
    try:
        observer(ops)
        print("Observer machine list refreshed", flush=True)
        return True
    except Exception as exc:  # The cluster membership stays; the operator reruns the observer command.
        print("Warning: the cluster is configured, but the observer refresh failed: %s; rerun the observer service command."
              % describe(exc), file=sys.stderr, flush=True)
        return False


def check_inputs(ops, policy, inventory):
    """Check observer.json and intake.json against the policy and the inventory; contact no host."""
    service = ops.deployment.observer()
    if service is not None:
        observer_projects(policy, observer_settings(service)["projects"])
    ops.deployment.intake()


def installed(ops):
    """The recorded receipts of the installed services."""
    directory = ops.state / "services"
    return {path.stem: load_json(path) for path in sorted(directory.glob("*.json"))} if directory.is_dir() else {}

