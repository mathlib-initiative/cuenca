"""Install and reconcile one Cuenca cluster on hosts reachable over SSH.

This is the one host installer for every node: the control node, managed workers
and approved owner-managed workers. It needs no provider account, provider metadata
or cloud-init. An optional provider adapter can supply hosts and inventory
entries to the same installer.

The installer talks to its caller through a small set of explicit hooks, which
`Operations` implements for a provider-free cluster:

  ssh(node, argv, **kwargs)          run a command as root on the node
  inventory()                        the normalized, validated inventory
  wait_ready(node)                   wait for provider first-boot work (no-op)
  prepare_access(inventory)          open operator/peer access at the provider (no-op)
  controller_policy()                the typed project policy (policy.json)
  controller_limits()                the request controller limits (controller.json)
  native_cache_profile()             the native Lake cache profile directory (native-cache-profiles/)
  cache_service()                    the cache service configuration (cache-service.json)
  refresh_observer(), status()       post-installation hooks

The service inputs come from the cluster directory (`deployment`, deployment.py),
and secrets from the secrets directory (`secrets`). The private state directory
(`state`) holds the topology signing key, the tokens of the policy principals, public
keys and certificates, records and receipts.

Node fields are provider-independent. `role` is "control" (the request
controller, the cache service, the observer and the optional Cloudflare
connector; no builds) or "worker" (a compiler host; with max_running_attempts
above zero and a preparation block also a build head). An inventory has exactly one
control node and any number of build machines. `instance_id` is a
UUID for one installation. `public_ipv4` is the SSH and default WireGuard
address. Two nodes that name the same `private_network` reach each other at
their `private_ipv4` addresses instead. Provider adapters may add `provider`
and their own resource identity fields; the installer ignores them.

A node with `owner_managed` comes from a registration record (owner_workers.py).
The installer never runs a command on it: it is a WireGuard and firewall peer of
the managed hosts, and it enters the controller, the heads' peers, the cache
service and the observer only when it is active (the service view). Its owner
installs it locally with the same payload writer and host programs (worker.py).
"""
from concurrent.futures import Future, ThreadPoolExecutor, TimeoutError as FutureTimeout
import datetime
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import queue
import re
import secrets
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import time

ROOT = Path(__file__).resolve().parents[1]
for _path in (ROOT / "scripts", ROOT / "host"):
    if str(_path) not in sys.path:
        sys.path.insert(0, str(_path))

from contracts import NAME, is_head, max_running_attempts, settings  # noqa: E402
import control_install  # noqa: E402
import deployment  # noqa: E402
from deployment import browser_login  # noqa: E402
from host_identity import is_instance_id  # noqa: E402
import native_cache_config  # noqa: E402
import owner_workers  # noqa: E402
from owner_workers import owner_managed  # noqa: E402
import prerequisites  # noqa: E402
import runtime_fetch  # noqa: E402
import servicetls  # noqa: E402
from transfers import Transfers  # noqa: E402

ROLES = ("control", "worker")
# The port of the host service on the overlay address of a build machine (host/launch.py).
from topology import HOST_PORT, private_link, endpoint, firewall, wireguard  # noqa: E402, F401
import topology_sign  # noqa: E402
# A control node runs no host service, so it has none of these fields.
BUILD_FIELDS = ("cpus", "memory_mb", "slots", "max_workers", "data_gib", "preparation", "max_running_attempts",
                "attempt_head_worker_slots", "attempt_memory_mb", "worker_input_cache")
# The token files of the policy principals in credentials/ of the operator state and of the controller.
PRINCIPAL_PREFIX = "principal-"
# The controller's internal principals (controller.CachePublisherName, ObserverName): the roles
# cache and observer of its private API. No policy principal takes their names.
CACHE_PUBLISHER = "cache-publisher"
OBSERVER = "observer"
# The GitHub App client secret of the browser login. apply reads it from the secrets
# and installs it beside the tokens of the policy principals.
GITHUB_CLIENT_SECRET = deployment.GITHUB_CLIENT_SECRET
SSH_HOST_KEY = re.compile(r"ssh-ed25519 [A-Za-z0-9+/]+={0,2}")
# The operator's controller limits (controller.json). Projects, callers, toolchains and the
# login come from the typed project policy (policy.json); machines from the inventory.
CONTROLLER_FIELDS = set(deployment.CONTROLLER_FIELDS)
PROJECT_NAME = re.compile(r"[a-z0-9][a-z0-9-]{0,39}")
# Files in the operator's state directory that the installer owns.
CONFIGURED = "configured-inventory.json"
DEPLOYED = "deployed.json"
PUBLIC_KEYS = "wireguard-public-keys.json"
PREPARED = "prepared-hosts.json"
PENDING = "pending-peers.json"
# The certificates of the services on each managed machine (public): {machine: {service: PEM}}. A build
# machine has the service "host"; the control node has "controller", "cache" and "observer". The
# certificate of an owner-managed worker is in its registration record (load_certificates).
CERTIFICATES = "service-certificates.json"
# The trust file of the controller's private API, beside controller.json (controller_trust).
CONTROLLER_TRUST = "trust.json"
# The identities of the control services are on the state volume of the control node
# (control_install.IDENTITY). The installer makes them only on a mounted state volume, or on a node
# that keeps its state on the root disk on purpose: an identity below the mount point would go.
STATE_VOLUME_CHECK = ("if ! mountpoint -q %s && ! test -e %s; then echo '%s is not a mount point; mount the state volume' >&2; exit 1; fi; "
                      % (control_install.STATE, control_install.STATE_ON_ROOT_DISK, control_install.STATE))
# The input copies that an earlier release kept in the state. The first `apply --full` removes them.
EARLIER_INPUTS = ("policy.json", "request-controller.json", "publisher-service.json", "service-inputs.json",
                  "services/observer/config.json", "services/observer/token")
# The worker input cache limits of an earlier release. They are in cluster.json now.
EARLIER_INPUT_CACHE = "worker-input-cache.json"
EARLIER = "the state is from an earlier release; run apply --full"


def run(args, **kwargs):
    kwargs.setdefault("check", True)
    return subprocess.run([str(a) for a in args], **kwargs)


# The failures that the entry points of the commands report on one line (describe).
FAILURES = (ValueError, KeyError, OSError, subprocess.CalledProcessError, subprocess.TimeoutExpired)


def describe(error):
    """The message of a failure for the operator.

    A failed command is named by its program, or for SSH by its remote host, with the last line of its
    captured stderr: every program that a step runs ends a failure with one line. Its command line is
    not shown, because the command line of a remote step holds the whole program that SSH sends."""
    if not isinstance(error, (subprocess.CalledProcessError, subprocess.TimeoutExpired)):
        return str(error) if isinstance(error, ValueError) else "%s: %s" % (type(error).__name__, error)
    argv = [str(a) for a in error.cmd] if isinstance(error.cmd, (list, tuple)) else [str(error.cmd)]
    hosts = [a.split("@", 1)[1] for a in argv if re.fullmatch(r"[\w.-]+@[0-9.]+", a)]
    name = "the command on " + hosts[0] if Path(argv[0]).name == "ssh" and hosts else Path(argv[0]).name
    if isinstance(error, subprocess.TimeoutExpired):
        return "%s did not end in %g seconds" % (name, error.timeout)
    text = error.stderr.decode(errors="replace") if isinstance(error.stderr, bytes) else error.stderr or ""
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    return "%s exited with status %d%s" % (name, error.returncode, ": " + lines[-1][:500] if lines else "")


def digest(path):
    with Path(path).open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def save(path, value):
    Path(path).write_text(json.dumps(value, indent=2) + "\n")
    Path(path).chmod(0o600)


def load_json(path, default=None):
    path = Path(path)
    return json.loads(path.read_text()) if path.exists() else default


def node_name(value):
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,63}", value):
        raise ValueError("node name must contain 1–64 lowercase letters, digits, or hyphens")
    return value


# Calls that worker threads hand to the main thread: (function, future).
MAIN_CALLS = queue.Queue()
# Set when the main thread leaves `together` with work still in flight: no call is taken any more.
MAIN_LEFT = threading.Event()


def on_main(function):
    """Call function on the main thread and give its result.

    A provider guard can bound its work with a timer that works only in the main thread. A
    worker thread of `together` hands the call over and waits for the result. When the main
    thread leaves `together` before the call ran (an interrupt), the worker gets an error."""
    if threading.current_thread() is threading.main_thread():
        return function()
    done = Future()
    MAIN_CALLS.put((function, done))
    while True:
        try:
            return done.result(timeout=0.2)
        except FutureTimeout:
            if MAIN_LEFT.is_set() and not done.done():
                raise RuntimeError("the main thread ended the work before this call ran") from None


def together(function, names, limit=16):
    """Call function(name) for every name at the same time, and give the results by name.

    Every call runs to its end. When calls fail, the failure of the first name is raised. The
    caller's thread runs the calls that the workers hand over with `on_main`, one at a time."""
    if threading.current_thread() is not threading.main_thread():
        raise RuntimeError("together runs from the main thread")
    MAIN_LEFT.clear()
    with ThreadPoolExecutor(max_workers=limit) as pool:
        calls = {name: pool.submit(function, name) for name in names}
        try:
            # A worker that waits for a call on the main thread is not done, so the queue is empty when every worker is done.
            while not all(call.done() for call in calls.values()) or not MAIN_CALLS.empty():
                try:
                    handed, done = MAIN_CALLS.get(timeout=0.05)
                except queue.Empty:
                    continue
                try:
                    done.set_result(handed())
                except Exception as exc:
                    done.set_exception(exc)
                except BaseException:
                    done.set_exception(RuntimeError("the main thread ended the work during this call"))
                    raise
        except BaseException:
            # An interrupt ends the main thread's part. The workers that wait for a call, now or
            # later, get an error, so that the pool can end and the interrupt can go on.
            MAIN_LEFT.set()
            while True:
                try:
                    MAIN_CALLS.get_nowait()[1].set_exception(RuntimeError("the main thread ended the work before this call ran"))
                except queue.Empty:
                    break
            raise
    failures = [(name, call.exception()) for name, call in calls.items() if call.exception()]
    for name, failure in failures[1:]:
        print("Also failed:", name, describe(failure), file=sys.stderr, flush=True)
    if failures:
        raise failures[0][1]
    return {name: call.result() for name, call in calls.items()}


# Inventory


def role_defaults(node):
    """Fill the per-role execution defaults; a worker never runs attempts."""
    node = dict(node)
    if node.get("role") == "worker":
        node.setdefault("max_running_attempts", 0)
        node.setdefault("attempt_head_worker_slots", 0)
    return node


def control_name(inventory):
    """The control node, which runs the control services."""
    nodes = [name for name, node in inventory.items() if node.get("role") == "control"]
    if len(nodes) != 1:
        raise ValueError("inventory must have one control node")
    return nodes[0]


def head_names(inventory):
    """The build heads: the workers that run attempts (contracts.is_head)."""
    return sorted(name for name, node in inventory.items() if is_head(node))


def head_name(inventory):
    """The one build head, for an operation that needs exactly one."""
    heads = head_names(inventory)
    if len(heads) != 1:
        raise ValueError("this operation needs exactly one build head; the inventory has " + str(len(heads)))
    return heads[0]


def validate_inventory(inventory):
    control_name(inventory)
    for name, node in inventory.items():
        node_name(name)
        if node.get("role") not in ROLES:
            raise ValueError("node role must be control or worker: " + name)
        if not is_instance_id(node.get("instance_id")):
            raise ValueError("node needs an installation identity (a lowercase UUID in instance_id): " + name)
        if node["role"] == "control" and any(field in node for field in BUILD_FIELDS):
            raise ValueError("a control node runs no builds; remove " + ", ".join(f for f in BUILD_FIELDS if f in node) + ": " + name)
        if node["role"] == "worker" and max_running_attempts(node) > 0:
            # A head-capable worker calls the control API of its peers (role head) and decides
            # what a project publishes, so only an operator-managed machine may be one.
            if node.get("owner_managed"):
                raise ValueError("an owner-managed worker runs no attempts: " + name)
            if "preparation" not in node:
                raise ValueError("a head-capable worker needs a preparation block: " + name)
        elif node["role"] == "worker" and node.get("attempt_head_worker_slots") != 0:
            raise ValueError("a worker that runs no attempts has attempt_head_worker_slots 0: " + name)
        for field in ("public_ipv4", "overlay_ipv4"):
            ipaddress.IPv4Address(node[field])
        if ("private_ipv4" in node) != ("private_network" in node):
            raise ValueError("private_ipv4 and private_network go together: " + name)
        if "private_ipv4" in node:
            ipaddress.IPv4Address(node["private_ipv4"])
            if not isinstance(node["private_network"], str) or not NAME.fullmatch(node["private_network"]):
                raise ValueError("invalid private_network name: " + name)
        if "ssh_host_key" in node and not (isinstance(node["ssh_host_key"], str) and SSH_HOST_KEY.fullmatch(node["ssh_host_key"])):
            raise ValueError("ssh_host_key must be an ssh-ed25519 public key without a comment: " + name)
        port = node.get("ssh_port", 22)
        if type(port) is not int or not 1 <= port <= 65535:
            raise ValueError("invalid ssh_port: " + name)
        if not isinstance(node["operator_cidrs"], list) or not node["operator_cidrs"]:
            raise ValueError("operator_cidrs must list the operator's SSH source networks: " + name)
        for cidr in node["operator_cidrs"]:
            network = ipaddress.IPv4Network(cidr)
            if network.prefixlen < 24:
                raise ValueError("operator network must be /24 or narrower")
    if len({n["instance_id"] for n in inventory.values()}) != len(inventory):
        raise ValueError("duplicate installation identity")
    for field in ("public_ipv4", "overlay_ipv4"):
        if len({n[field] for n in inventory.values()}) != len(inventory):
            raise ValueError("duplicate address")
    private = [(n["private_network"], n["private_ipv4"]) for n in inventory.values() if "private_ipv4" in n]
    if len(set(private)) != len(private):
        raise ValueError("duplicate address")
    if {address for _, address in private} & {n["overlay_ipv4"] for n in inventory.values()}:
        raise ValueError("private and overlay addresses overlap")
    if {n["public_ipv4"] for n in inventory.values()} & {n["overlay_ipv4"] for n in inventory.values()}:
        raise ValueError("public_ipv4 and overlay addresses overlap")
    return inventory


def host_config(node, native_cache=False, native_outbox=False, publisher=False):
    """The host configuration (config.json) of one machine. It names no release: the update pin does (update_pin)."""
    config = dict(node, native_lake_cache=native_cache, native_cache_outbox=native_outbox)
    config.pop("ssh_user", None)
    if publisher:
        config["native_cache_publisher"] = True
    return config


def update_pin(release):
    """The update pin of a release (host/software.py): its root filesystem archive and the toolchain set."""
    import software
    return software.make_pin(dict(url=release["rootfs_url"], sha256=release["rootfs_sha256"], bytes=release["rootfs_bytes"]),
                             release["toolchain_set"])


def write_host_payload(payload, name, network, public_keys, release, config, trust, access=None,
                       publisher_policy=None, host_projects=None):
    """Write the files that host/configure.py reads for one machine.

    Managed hosts (reconcile) and owner-managed workers (worker.py) use this one function.
    `network` holds every machine that this one has as a WireGuard peer. `trust` is the trust
    file of the machine's host service (host_trust). `access` is the machine's peers.json (peer_access).
    `host_projects` is the host view of the project policy
    (policy.HostViewFile, from the controller's policy views); a host with a
    `preparation` block needs it, and configure installs it root-owned.
    The payload holds no secret.
    """
    payload = Path(payload)
    shutil.copytree(ROOT / "host", payload / "host", ignore=shutil.ignore_patterns("__pycache__"))
    # The control artifact is not the host's: its fields stay out, so that a release that only adds it
    # leaves the host's release.json unchanged.
    save(payload / "release.json", runtime_record(release))
    save(payload / "update-pin.json", update_pin(release))
    if publisher_policy is not None:
        save(payload / "cache-publisher.json", publisher_policy)
    save(payload / "config.json", config)
    (payload / "wireguard.conf").write_text(wireguard(name, network, public_keys))
    (payload / "firewall.nft").write_text(firewall(network[name], network))
    save(payload / "trust.json", trust)
    save(payload / "peers.json", access or {})
    if host_projects is not None:
        (payload / "host-projects.json").write_bytes(policy_bytes(host_projects))


def load_certificates(state):
    """The recorded certificates of the services on each machine: those of the managed machines (CERTIFICATES)
    and the host certificate of each owner-managed worker from its registration record."""
    record = load_json(Path(state) / CERTIFICATES, {})
    if not isinstance(record, dict) or any(not isinstance(services, dict) for services in record.values()):
        raise ValueError(CERTIFICATES + " must map each machine to its services' certificates")
    owners = owner_workers.read_records(state)
    return dict(record, **{name: {"host": owner["request"]["certificate"]} for name, owner in owners.items()})


def certificate(certificates, machine, service):
    """The recorded certificate of a service on a machine."""
    pem = certificates.get(machine, {}).get(service)
    if pem is None:
        raise ValueError("no recorded certificate of the service %s on %s: apply records the certificates of a managed "
                         "machine, and owner approve that of an owner-managed worker" % (service, machine))
    return pem


def identity_subject(cluster, machine, service):
    """The common name of a service certificate: the cluster, the machine and the service."""
    return "%s %s %s" % (cluster, machine, service)


def read_certificate(output):
    """The certificate that servicetls.identity_script printed: exactly one PEM certificate."""
    pem = output.strip() + "\n"
    servicetls.certificate_der(pem)
    return pem


def peers(name, inventory, certificates):
    """The host services of the other machines, as the machine `name` reaches them: name to URL and certificate."""
    return {peer: {"url": "https://" + node["overlay_ipv4"] + ":%d" % HOST_PORT, "certificate": certificate(certificates, peer, "host")}
            for peer, node in sorted(inventory.items()) if peer != name and node["role"] != "control"}


def peer_access(name, inventory, certificates):
    """The peers whose host services this node may administer. Only a build head coordinates builds."""
    return peers(name, inventory, certificates) if is_head(inventory[name]) else {}


def control_identities(ops, node, name):
    """Make the identity of each control service on the control node once; give their certificates by service.

    The identities are on the state volume (control_install.IDENTITY), so a replaced server with the
    same volume keeps them. A new key is root's only; the control installation gives the user of its
    service read access (control_install.IDENTITIES).
    """
    found = {}
    for service in sorted(control_install.IDENTITIES):
        directory = control_install.IDENTITY / service
        script = STATE_VOLUME_CHECK + servicetls.identity_script(directory, identity_subject(ops.state.name, name, service), service)
        made = ops.ssh(node, ["sh", "-c", script], capture_output=True, text=True).stdout
        try:
            found[service] = read_certificate(made)
        except ValueError as error:
            raise ValueError("the identity of %s in %s: %s" % (service, directory, error)) from None
    return found


def controller_trust(control, certificates):
    """The trust file of the controller's private API on the control node `control`.

    The cache service has the role cache, the observer the role observer, and the controller's own
    certificate the role admin (the status and membership programs of the control node).
    """
    return [dict(name=control + "/" + service, role=role, certificate=certificate(certificates, control, service))
            for service, role in (("cache", "cache"), ("observer", "observer"), ("controller", "admin"))]


def host_trust(name, inventory, certificates):
    """The trust file of the host service of the build machine `name`.

    Its own certificate has the role admin, the host certificate of every other build head the role
    head, and the control node's services their own roles (controller, cache, observer). Each role
    comes from the machine and the service that the certificate was read from. An entry is named
    "<machine>/<service>".
    """
    entries = [dict(name=name + "/host", role="admin", certificate=certificate(certificates, name, "host"))]
    for peer in head_names(inventory):
        if peer != name:
            entries.append(dict(name=peer + "/host", role="head", certificate=certificate(certificates, peer, "host")))
    control = control_name(inventory)
    for service in ("controller", "cache", "observer"):
        entries.append(dict(name=control + "/" + service, role=service, certificate=certificate(certificates, control, service)))
    return entries


def policy_bytes(policy):
    """Keep the installed policy and host view within the controller's file budget."""
    data = json.dumps(policy, separators=(",", ":"), ensure_ascii=False).encode()
    if len(data) > 1 << 20:
        raise ValueError("policy.json is too large")
    return data


def policy_shape(policy):
    """The checked outline of a typed project policy (go/internal/policy); the controller checks the rest.

    Returns the project names and the principal names.
    """
    if (not isinstance(policy, dict) or policy.get("version") != 1 or not isinstance(policy.get("projects"), dict)
            or not isinstance(policy.get("access"), dict)):
        raise ValueError("policy.json: a typed project policy needs version 1, projects and access")
    policy_bytes(policy)
    projects = policy["projects"]
    if not projects or any(not PROJECT_NAME.fullmatch(str(name)) or not isinstance(project, dict)
                           or "toolchain" in project
                           or project.get("prepare") not in ("locked", "post_update")
                           or not isinstance(project.get("package_dir"), str)
                           or not isinstance(project.get("repository"), str)
                           for name, project in projects.items()):
        raise ValueError("policy.json: expected one or more projects, each with a repository and no toolchain")
    principals = policy["access"].get("principals") or {}
    if not isinstance(principals, dict) or any(not PROJECT_NAME.fullmatch(str(name)) for name in principals):
        raise ValueError("policy.json: principal names are lowercase letters, digits and hyphens")
    reserved = sorted({CACHE_PUBLISHER, OBSERVER} & set(principals))
    if reserved:
        raise ValueError("policy.json: the principal names " + ", ".join(reserved) + " are the controller's internal ones")
    return sorted(projects), sorted(principals)


def native_projects(policy):
    """The controller projects; every one has a native cache and needs an installed profile."""
    projects = policy.get("projects") if isinstance(policy, dict) else None
    return sorted(projects) if isinstance(projects, dict) else []


def check_native_head(policy, head):
    """The host serializes attempts per cache key; its total capacity is independent."""
    if head is not None:
        max_running_attempts(head)


def native_catalog(ops, policy, table):
    """The operator's profile directory and its profiles by project, checked against the policy and the release."""
    source = ops.native_cache_profile()
    catalog = None
    for entry in table.values():
        catalog = native_cache_config.load_operator_catalog(source, entry["cache_key"], native_projects(policy))
    return source, catalog


def service_inputs(ops, inventory, release):
    """Read and check the service inputs against each other, the inventory and the release; change nothing.

    Gives the policy, the profile directory, the profiles by project and the hosts' upload policy.
    """
    import cache_service_config
    policy = ops.controller_policy()
    controller_inputs(policy, ops.controller_limits())
    update_pin(release)
    source, catalog = native_catalog(ops, policy, release["toolchains"])
    for name in head_names(inventory):
        check_native_head(policy, inventory[name])
    service = ops.cache_service()
    cache_service_config.check_projects(service, sorted(catalog))
    roots = set()
    for name, (_, profile) in catalog.items():
        project = policy["projects"][name]
        scope = project["repository"].removeprefix("https://github.com/").removesuffix(".git")
        root = (scope, project["package_dir"])
        if root in roots:
            raise ValueError(f"{name}: duplicate package_dir in {scope}")
        roots.add(root)
        publication = service["projects"][name]
        if profile["scope"] != scope or publication["scope"] != scope:
            raise ValueError(f"{name}: cache service and profile must use repository scope {scope}")
        for flag in ("revision_maps", "platform_independent"):
            if publication[flag] != project["cache"][flag]:
                raise ValueError(f"{name}: cache service and policy disagree on {flag}")
    return policy, source, catalog, cache_service_config.operator_policy(service)


def host_projects(policy):
    """The host view of the typed policy (policy.HostView): what a preparation host may capture."""
    return dict(version=1, projects={name: dict(repository=project["repository"], package_dir=project["package_dir"],
                                               prepare=project["prepare"])
                                     for name, project in sorted(policy["projects"].items())})


def controller_inputs(policy, limits):
    """Check the typed project policy and the operator's controller limits; give the principal names."""
    projects, principals = policy_shape(policy)
    if not isinstance(limits, dict) or set(limits) - CONTROLLER_FIELDS:
        raise ValueError("request-controller.json: unknown field; projects and callers come from policy.json, "
                         "machines from the inventory")
    return principals


def controller_config(policy, limits, inventory, release, certificates):
    """The configuration file of the request controller on the control node.

    The typed project policy (installed beside it as /config/policy.json) says
    which projects exist, who may build them, and how callers log in. The
    operator's limits set the free space of the controller's store, the request
    retention and the limits of cache publication.
    This function adds what the inventory, the certificates and the release decide: the
    controller's identity and trust file, every machine with the URL, certificate and
    installation identity of its host service, the cluster's toolchain table, and the
    token file of each policy principal. The result holds no secret.
    """
    principals = controller_inputs(policy, limits)
    credentials = dict(principals={name: "/config/credentials/" + PRINCIPAL_PREFIX + name for name in principals})
    if browser_login(policy):
        credentials["github_client_secret"] = "/config/credentials/" + GITHUB_CLIENT_SECRET
    # The control node runs no host service and is no machine of the controller. The controller
    # calls each host service with its own identity (role controller) and trusts exactly its certificate.
    # Only a head (is_head, as for the trust files) prepares sources and runs attempts.
    machines = [dict(name=name, url="https://" + node["overlay_ipv4"] + ":%d" % HOST_PORT,
                     certificate=certificate(certificates, name, "host"), instance_id=node["instance_id"],
                     head=is_head(node))
                for name, node in sorted(inventory.items()) if node["role"] != "control"]
    # The identity directory of the controller is mounted at /config/identity (cuenca-controller.service).
    return dict(limits, policy_file="/config/policy.json", toolchains=release["toolchains"],
                identity=dict(key="/config/identity/" + servicetls.KEY_FILE, certificate="/config/identity/" + servicetls.CERTIFICATE_FILE),
                trust="/config/" + CONTROLLER_TRUST, machines=machines, credentials=credentials, update_pin=update_pin(release))


def controller_credentials(controller):
    """The token files of the controller's policy principals, by file name in credentials/."""
    return sorted(PRINCIPAL_PREFIX + name for name in controller["credentials"]["principals"])


def idle_check():
    """The maintenance check as one program for a node that may hold no deployment yet.

    `host/maintenance.py` imports `host/hostapi.py`, which imports `host/servicetls.py`. The program
    defines these modules from their sources (servicetls.embedded) and then runs the check.
    """
    return servicetls.embedded("servicetls", "hostapi") + (ROOT / "host/maintenance.py").read_text()


def runtime_record(release):
    """The runtime part of a release record: without the control artifact (`control`, `control_*`).

    Hosts, deployed.json and owner invitations keep deployment toolchains here.
    The tools manifest's runtime has only the published fields (published_runtime).
    """
    return {key: value for key, value in release.items() if key != "control" and not key.startswith("control_")}


def published_runtime(release):
    """The published runtime fields, without deployment toolchains or the control artifact."""
    return {key: value for key, value in runtime_record(release).items()
            if key not in ("toolchains", "toolchain_set")}


def deployed(state):
    """The record of the last complete installation (deployed.json), or None.

    The record holds the commit, the release and the digest of the service inputs. An earlier
    release wrote only the runtime record there; such a state needs `apply --full`.
    """
    record = load_json(Path(state) / DEPLOYED)
    if record is not None and (not isinstance(record, dict) or not {"release", "inputs_sha256"} <= set(record)):
        raise ValueError(EARLIER)
    return record


def deployed_release(state):
    """The runtime record of the deployed release, or None."""
    record = deployed(state)
    return None if record is None else runtime_record(record["release"])


def applied_inputs(state):
    """The digest of the service inputs of the last complete installation (deployment.inputs_identity), or None."""
    record = deployed(state)
    return None if record is None else record["inputs_sha256"]


def require_applied(ops, removed=()):
    """Refuse to change a running service with inputs that differ from the installed ones.

    The cluster directory must be committed (deployment.Deployment.revision), its service inputs
    must be the installed ones, and the inventory must be the configured one, without the
    machines `removed` (membership.remove).
    """
    ops.deployment.revision()
    if applied_inputs(ops.state) != ops.deployment.inputs_identity():
        raise ValueError("the service inputs of " + str(ops.deployment.path) + " differ from the installed ones; run apply first")
    configured = load_json(ops.state / CONFIGURED, {})
    if ({name: unchanged(node) for name, node in ops.inventory().items()}
            != {name: unchanged(node) for name, node in configured.items() if name not in removed}):
        raise ValueError("the inventory of " + str(ops.deployment.path) + " differs from the installed one; run apply first")


def check_observer_secret(ops):
    """Refuse to start a change that ends in an observer refresh without the observer's token.

    A cluster with observer.json or an installed observer needs the secret observer-token.
    """
    if ops.deployment.observer() is not None or (ops.state / "services" / "observer.json").is_file():
        ops.secrets.read(deployment.OBSERVER_TOKEN, 4096)


def load_release(release_dir, deployment):
    """Read and check a release, add deployment toolchains, and give its archive name and path.

    Published releases contain no toolchains. Every installation path loads the
    combined record here; persisted installation records retain these toolchains.

    A release with `archive_url` names a public HTTPS runtime archive with its
    `archive_sha256` and `archive_bytes`; every host downloads and verifies it
    itself, and the operator needs no local copy. Without a URL, the operator
    uploads the verified local archive beside release.json.
    """
    release_dir = Path(release_dir).resolve()
    release = json.loads((release_dir / "release.json").read_text())
    if not isinstance(release, dict) or not re.fullmatch(r"sha256:[a-f0-9]{64}", str(release.get("image", ""))):
        raise ValueError("release needs a pinned Docker image ID")
    if release.get("architecture") not in prerequisites.MACHINES.values():
        raise ValueError("release needs a supported architecture")
    archive_file = release.get("archive_file", "runtime.tar")
    if archive_file not in ("runtime.tar", "runtime.tar.gz"):
        raise ValueError("unsupported runtime archive filename")
    archive_path = release_dir / archive_file
    if "archive_url" in release:
        runtime_fetch.check_url(release["archive_url"])
        if (not isinstance(release.get("archive_sha256"), str) or not runtime_fetch.SHA.fullmatch(release["archive_sha256"])
                or type(release.get("archive_bytes")) is not int or not 0 < release["archive_bytes"] <= runtime_fetch.MAX_ARCHIVE):
            raise ValueError("a release archive URL needs archive_sha256 and a positive archive_bytes")
    elif archive_path.exists() and digest(archive_path) != release.get("archive_sha256"):
        raise ValueError("release archive checksum mismatch")
    # Every host downloads the root filesystem archive of the runtime itself (host/software.py).
    runtime_fetch.check_url(release.get("rootfs_url"))
    if (not isinstance(release.get("rootfs_sha256"), str) or not runtime_fetch.SHA.fullmatch(release["rootfs_sha256"])
            or type(release.get("rootfs_bytes")) is not int or not 0 < release["rootfs_bytes"] <= runtime_fetch.MAX_ARCHIVE):
        raise ValueError("a release needs the public root filesystem archive: rootfs_url, rootfs_sha256 and rootfs_bytes")
    release = dict(release, toolchain_set=deployment.toolchain_set(),
                   toolchains=deployment.toolchains(release["architecture"]))
    return release, archive_file, archive_path


CONTROL_ARTIFACT = "cuenca-control.tar.gz"
MAX_CONTROL_ARTIFACT = 512 * 1024**2


def control_artifact(release_dir, release, cache_dir):
    """The verified control artifact of the release, as a local path.

    The release record names it in `control` ({url, sha256, bytes}, the manifest's
    artifacts.control). A copy beside release.json with that digest is used as it is;
    otherwise the operator machine downloads it once into `cache_dir`.
    """
    control = release.get("control")
    if (not isinstance(control, dict) or set(control) != {"url", "sha256", "bytes"} or not runtime_fetch.SHA.fullmatch(str(control["sha256"]))
            or type(control["bytes"]) is not int or not 0 < control["bytes"] <= MAX_CONTROL_ARTIFACT):
        raise ValueError("a control node needs the release's control artifact: add the manifest's artifacts.control to release.json as \"control\"")
    for path in (Path(release_dir) / CONTROL_ARTIFACT, Path(cache_dir) / (control["sha256"] + ".tar.gz")):
        if path.is_file() and path.stat().st_size == control["bytes"] and digest(path) == control["sha256"]:
            return path
    runtime_fetch.check_url(control["url"])
    import urllib.request
    target = Path(cache_dir) / (control["sha256"] + ".tar.gz")
    target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    temporary = target.with_name("." + target.name + ".part")
    request = urllib.request.Request(control["url"], headers={"User-Agent": "cuenca-installer/1", "Accept-Encoding": "identity"})
    with urllib.request.urlopen(request, timeout=120) as response, temporary.open("wb") as out:
        data = response.read(control["bytes"] + 1)
        out.write(data)
    if len(data) != control["bytes"] or digest(temporary) != control["sha256"]:
        temporary.unlink()
        raise ValueError("the downloaded control artifact differs from the release")
    os.replace(temporary, target)
    return target


def runtime_source(release, archive_path):
    """Where a host without the image gets the runtime: "url", "local" or None."""
    if "archive_url" in release:
        return "url"
    return "local" if archive_path.exists() else None


def fetch_runtime(ops, node, release, seconds):
    """Let a host download, verify and load the release's runtime archive itself."""
    request = dict(version=1, image=release["image"], architecture=release["architecture"], url=release["archive_url"],
                   sha256=release["archive_sha256"], bytes=release["archive_bytes"], seconds=max(60, min(14400, int(seconds))))
    result = ops.ssh(node, ["python3", "-c", (ROOT / "host/runtime_fetch.py").read_text()],
                     input=json.dumps(request), capture_output=True, text=True, timeout=request["seconds"] + 60)
    receipt = json.loads(result.stdout)
    expected = dict(version=1, verified=True, image=release["image"], architecture=release["architecture"],
                    sha256=release["archive_sha256"], bytes=release["archive_bytes"])
    if {key: receipt.get(key) for key in expected} != expected:
        raise ValueError("runtime fetch receipt differs from the release")
    return receipt


# Provider hooks


class Operations:
    """Hooks for a cluster without a provider. A provider adapter overrides some of them.

    `deployment` is the cluster directory (deployment.Deployment) and `secrets` the operator's
    secrets (deployment.Secrets).
    """

    state = None
    env = {}
    deployment = None
    secrets = None

    def inventory(self):
        raise NotImplementedError

    def ssh(self, node, args, **kwargs):
        raise NotImplementedError

    def wait_ready(self, node):
        """Wait for the provider's first-boot work on a node it created."""

    def prepare_access(self, inventory):
        """Open provider-level access (cloud firewalls) for operators and peers."""

    def controller_policy(self):
        """The operator's typed project policy."""
        return self.deployment.policy()

    def controller_limits(self):
        """The operator's request controller limits."""
        return self.deployment.controller()

    def native_cache_profile(self):
        """The operator's native Lake cache profile directory."""
        return self.deployment.profiles()

    def cache_service(self):
        """The operator's cache service configuration."""
        return self.deployment.cache_service()

    def refresh_observer(self):
        """Refresh an installed observer's machine list after membership changes (services.observer)."""
        import services
        return services.refresh_observer(self)

    def status(self, skip=()):
        return status(self, skip)


# Host preparation and reconciliation


def prerequisite_arguments(node, release, check_only=False):
    """The prerequisite program's arguments for a node and a release, with the execution defaults of its settings."""
    return prerequisites.arguments(dict(node, min_free_bytes=settings(node)["min_free_bytes"]), release["architecture"], check_only,
                                   len(release["toolchains"]))


def unprepared_hosts(ops, inventory, names):
    """Managed hosts whose preparation record does not match their installation identity."""
    prepared = load_json(ops.state / PREPARED, {})
    # An owner-managed worker runs the same program itself (worker.py); the operator never reaches it.
    return [name for name in sorted(names)
            if not owner_managed(inventory[name]) and prepared.get(name) != inventory[name]["instance_id"]]


def prepare_hosts(ops, inventory, names, release, seconds=1800):
    """Run the common host prerequisites on nodes that have not passed them with this identity.

    The same self-contained program runs on managed and owner-managed hosts. It checks the
    OS, architecture, capacity, disk and installation identity before it installs
    packages, so a wrong host changes nothing.
    """
    pending = unprepared_hosts(ops, inventory, names)

    def prepare(name):
        node = inventory[name]
        ops.wait_ready(node)
        print("Prepare host:", name, flush=True)
        ops.ssh(node, ["python3", "-c", (ROOT / "host/prerequisites.py").read_text(),
                       *prerequisite_arguments(node, release)], timeout=seconds)
        return node["instance_id"]

    done = together(prepare, pending)
    prepared = load_json(ops.state / PREPARED, {})
    prepared.update(done)
    save(ops.state / PREPARED, prepared)
    return pending


# A control node keeps its WireGuard key on its state volume (host/control_install.py). A replaced server
# with the old volume links that key first, so that its peers do not change. A server with a new empty
# volume removes its dangling link and makes a new key; control_install then moves it to the volume.
CONTROL_KEY_SCRIPT = ("set -eu; umask 077; mkdir -p /etc/wireguard; "
                      "if test -s /var/lib/cuenca-control/wireguard/cuenca.key && ! test -e /etc/wireguard/cuenca.key; then "
                      "ln -s /var/lib/cuenca-control/wireguard/cuenca.key /etc/wireguard/cuenca.key; fi; "
                      "test -e /etc/wireguard/cuenca.key || rm -f /etc/wireguard/cuenca.key; "
                      "test -s /etc/wireguard/cuenca.key || wg genkey > /etc/wireguard/cuenca.key; wg pubkey < /etc/wireguard/cuenca.key")

# A first installation has no controller unit yet.
STOP_CONTROLLER = "if systemctl cat cuenca-controller.service >/dev/null 2>&1; then systemctl stop cuenca-controller.service; fi"
START_CONTROLLER = "if systemctl cat cuenca-controller.service >/dev/null 2>&1; then systemctl start cuenca-controller.service; fi"
# The exit status of host/configure.py when it refused before it stopped a unit (configure.REFUSED).
CONFIGURE_REFUSED = 3


def restart_controller(ops, node, changed):
    """After a failed complete installation: start the earlier controller when no machine changed.

    The earlier controller sends the earlier update pin. A machine that stopped its units may already
    run the new software and would take that pin, so the controller stays stopped when any machine
    changed; the next apply starts the new one.
    """
    if changed:
        print("The request controller stays stopped: %s changed. Fix the cause and run apply --full again."
              % ", ".join(changed), file=sys.stderr, flush=True)
        return
    try:
        ops.ssh(node, ["sh", "-c", START_CONTROLLER])
        print("The earlier request controller runs again: every machine refused before it changed.", file=sys.stderr, flush=True)
    except (subprocess.CalledProcessError, OSError):
        print("The request controller is stopped and did not start again; run apply --full again.", file=sys.stderr, flush=True)

IDENTITY_PROBE = '''import json, sys
from pathlib import Path
try: installed = json.loads(Path("/etc/cuenca/config.json").read_text()).get("instance_id")
except FileNotFoundError: installed = None
if installed not in (None, sys.argv[1]): sys.exit("this host holds another Cuenca installation")
'''


def unchanged(node):
    """The part of a node that peer growth cannot change."""
    # Heads and the control node get new SSH rules directly. The topology updater
    # (host/topology.py) keeps the installed SSH policy of a worker-only machine.
    result = dict(node or {})
    result.pop("ssh_user", None)
    if node and (node["role"] == "control" or is_head(node) or owner_managed(node)):
        result.pop("operator_cidrs", None)
    return result


def forget_departed(state, inventory):
    """Remove the drain marks of nodes that left the inventory."""
    if (state / DRAINED).exists():
        save(state / DRAINED, [name for name in drained(state) if name in inventory])


# The machines that the operator drains (membership.drain): the controller gives them no new work.
DRAINED = "drained.json"


def drained(state):
    names = load_json(Path(state) / DRAINED, [])
    if not isinstance(names, list) or any(not isinstance(name, str) for name in names):
        raise ValueError(DRAINED + " must list machine names")
    return sorted(set(names))


def mark_drained(controller, names):
    """Mark the controller's drained machines; a mark for a machine that is not in it is dropped."""
    for machine in controller["machines"]:
        if machine["name"] in names:
            machine["drain"] = True
    return controller


def controller_document(ops, policy, service, release, issued=None):
    """The request controller's configuration for the service view, with the cache export and the drain marks.

    The certificates are the recorded ones (CERTIFICATES).
    """
    certificates = load_certificates(ops.state)
    controller = controller_config(policy, ops.controller_limits(), service, release, certificates)
    issued = topology_sign.load(ops.state) if issued is None else issued
    # A state without signed views comes from an earlier release: drain and undrain must
    # reproduce its controller file. An apply always supplies the signed views.
    if issued:
        controller["topologies"] = issued["views"]
        records = owner_workers.read_records(ops.state)
        for machine in controller["machines"]:
            name = machine["name"]
            if machine["head"]:
                machine["peer_since"] = issued["roster"]["introduced"][name]
            else:
                machine["topology"] = issued["targets"][name]
            if owner_managed(service[name]):
                machine["peer_through"] = owner_workers.effective(records[name])[1]
    # Client cache exports: the controller authorizes the request, the cache service answers on its
    # loopback export listener, where the controller has the role controller.
    controller["cache_service"] = dict(url="https://" + control_install.EXPORT_LISTEN,
                                       certificate=certificate(certificates, control_name(service), "cache"))
    return mark_drained(controller, drained(ops.state))


def reconcile(ops, release_dir, transfer_seconds=1800, grow=False, allow_unavailable=False, removed=(), *,
              before_install=None):
    """Install or update every node of the inventory with the pinned release and the cluster directory's inputs.

    The cluster directory must be committed (deployment.Deployment.revision) and pin the
    release. A complete installation records the commit, the release and the digest of
    the service inputs in deployed.json.

    Without `grow`, every node receives a complete installation. Every node must be idle
    and reachable. The workers install first, then the heads, and the control node last.

    With `grow`, the service inputs must be the installed ones. New nodes receive a complete
    installation. The previously configured build machines keep their services and receive only
    new peers. `removed` names previously configured nodes that left the inventory after a drain
    (membership.remove); the others drop them as peers, also without a restart.

    With `allow_unavailable`, an existing worker that does not answer keeps its membership and
    is recorded in pending-peers.json. The controller delivers its peers when it returns. A new
    node, a head and the control node must always answer.
    """
    revision = ops.deployment.revision()
    ops.deployment.check_release(release_dir)
    release, archive_file, archive_path = load_release(release_dir, ops.deployment)
    release_dir = Path(release_dir).resolve()
    state = ops.state
    # A crash can leave the staging directory of a payload, with the controller's credentials.
    for stale in state.glob("configure-*"):
        shutil.rmtree(stale, ignore_errors=True)
    identity = ops.deployment.inputs_identity()
    if grow and applied_inputs(state) != identity:
        raise ValueError("service inputs changed since the last installation; drain the cluster and run apply --full")
    if (state / EARLIER_INPUT_CACHE).exists():
        raise ValueError(str(state / EARLIER_INPUT_CACHE) + " holds worker input cache limits of an earlier release; "
                         "write them as worker_input_cache in the nodes of cluster.json, then delete the file")
    inventory = ops.inventory()
    # Every input is checked before any host changes.
    policy, native_source, native_profiles, publisher_policy = service_inputs(ops, inventory, release)
    github_secret = ops.secrets.read(GITHUB_CLIENT_SECRET, 4096) if browser_login(policy) else None
    check_observer_secret(ops)
    topology_sign.check_support()
    ops.prepare_access(inventory)
    inventory = ops.inventory()

    configured = state / CONFIGURED
    previous = load_json(configured, {}) if grow else {}
    if grow and previous and not topology_sign.load(state):
        raise ValueError("the existing machines need the topology updater; drain the cluster and run apply --full")
    removed = set(removed)
    if removed and (not grow or removed - set(previous) or removed & set(inventory)):
        raise ValueError("a removal names previously configured machines that left the inventory")
    if grow and (not previous or any(unchanged(inventory.get(name)) != unchanged(node)
                                     for name, node in previous.items() if name not in removed)):
        raise ValueError("growth requires the unchanged previously configured machines")
    existing = set(previous) - removed
    control = control_name(inventory)
    # The control node installs the control artifact; it has no runtime.
    control_file = control_artifact(release_dir, release, state / "control-artifacts")
    # Owner-managed workers are never SSH targets. They are WireGuard peers of the managed hosts
    # with the key from their registration, and they install their own payload (worker.py).
    managed = set(owner_workers.managed_names(inventory))
    owner_keys = owner_workers.recorded_keys(state, inventory)
    import publisher_config
    import publisher_fleet
    store_credentials = publisher_fleet.store_credentials(ops)
    # Every host of a native cache cluster has a cache outbox: workers pack native artifacts remotely.
    native_outbox = bool(native_profiles)
    # Check every host whose firewall we install before changing any machine.
    # Existing worker-only machines receive signed peer updates independently.
    targets = (managed - existing) | set(head_names(inventory)) | {control}
    check_hosts(ops, inventory, targets, release, transfer_seconds, peers_only=existing)
    # Before any host changes: an owner-managed worker whose root part no longer matches the root
    # host files, settings or publisher policy leaves service (full) or stops the growth (additive).
    # A new runtime or toolchain set reaches it through the controller's update pin.
    owner_workers.check_compatibility(state, inventory, native_outbox, publisher_policy, grow)
    recorded_keys = load_json(state / PUBLIC_KEYS, {})
    recorded_certificates = load_certificates(state)
    unavailable = set()

    # Membership removal must follow readiness checks and precede peer changes.
    if before_install is not None:
        before_install()
    prepare_hosts(ops, inventory, sorted(managed - existing), release, transfer_seconds)

    def inspect(name):
        node = inventory[name]
        print("Inspect:", name, flush=True)
        ops.wait_ready(node)
        try:
            ops.ssh(node, ["python3", "-c", IDENTITY_PROBE, node["instance_id"]], timeout=120)
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
            reachable = isinstance(exc, subprocess.CalledProcessError) and exc.returncode != 255
            if (allow_unavailable and not reachable and name in existing and node["role"] == "worker" and not is_head(node)
                    and name in recorded_keys and "host" in recorded_certificates.get(name, {})):
                print("Unavailable; peers stay pending:", name, file=sys.stderr, flush=True)
                unavailable.add(name)
                return None, recorded_keys[name], recorded_certificates[name]
            raise
        if node["role"] == "control":
            # No Docker and no runtime. A replaced server with the old state volume keeps the volume's key.
            ops.ssh(node, ["sh", "-c", "command -v wg >/dev/null"])
            key = ops.ssh(node, ["sh", "-c", CONTROL_KEY_SCRIPT], capture_output=True, text=True).stdout.strip()
            return None, key, control_identities(ops, node, name)
        deadline = time.monotonic() + 240
        while True:
            try:
                ops.ssh(node, ["sh", "-c", "command -v wg >/dev/null && docker info >/dev/null"], capture_output=True)
                break
            except subprocess.CalledProcessError:
                if time.monotonic() >= deadline:
                    raise
                time.sleep(10)
        # Only a host that prepares sources runs the runtime image in Docker.
        preloaded = "preparation" not in node
        if not preloaded:
            try:
                installed = json.loads(ops.ssh(node, ["docker", "image", "inspect", release["image"]], capture_output=True, text=True).stdout)[0]
                preloaded = installed["Id"] == release["image"] and installed["Architecture"] == release["architecture"]
            except subprocess.CalledProcessError:
                preloaded = False
        if not preloaded:
            source = runtime_source(release, archive_path)
            if source is None:
                raise ValueError("runtime is not preloaded and no verified archive is available: " + name)
            if source == "url":
                # The host verified the archive and the loaded image; configure.py need not hash it again.
                print("Download the runtime:", name, flush=True)
                fetch_runtime(ops, node, release, transfer_seconds)
                preloaded = True
        # The host generates its WireGuard key and its service identity. The private keys stay on the host,
        # out of the state and the logs; the installer reads the public key and the certificate.
        key_script = 'set -eu; umask 077; mkdir -p /etc/wireguard; test -s /etc/wireguard/cuenca.key || wg genkey > /etc/wireguard/cuenca.key; wg pubkey < /etc/wireguard/cuenca.key'
        key = ops.ssh(node, ["sh", "-c", key_script], capture_output=True, text=True).stdout.strip()
        script = servicetls.identity_script(servicetls.HOST_IDENTITY, identity_subject(state.name, name, "host"), "host")
        made = ops.ssh(node, ["sh", "-c", script], capture_output=True, text=True).stdout
        try:
            host = read_certificate(made)
        except ValueError as error:
            raise ValueError("the identity of %s in %s: %s" % (name, servicetls.HOST_IDENTITY, error)) from None
        return preloaded, key, {"host": host}

    found = together(inspect, sorted(managed))
    if control in unavailable:
        raise ValueError("the control node must be reachable")
    preloaded_hosts = {name: preloaded for name, (preloaded, key, services) in found.items()}
    public_keys = dict(owner_keys, **{name: key for name, (preloaded, key, services) in found.items()})
    # The record keeps the certificates of the machines that left until the end of a complete installation.
    certificates = dict(recorded_certificates, **{name: services for name, (preloaded, key, services) in found.items() if services})
    save(state / CERTIFICATES, {name: services for name, services in certificates.items() if name not in owner_keys})
    for line in expiring_certificates(state):
        print(line, file=sys.stderr, flush=True)
    reachable = sorted(managed - unavailable)
    # Check every new node before changing any running service.
    together(lambda name: ops.ssh(inventory[name], ["python3", "-c", idle_check()]),
             sorted(name for name in managed - existing if inventory[name]["role"] != "control"))
    # The network view (WireGuard, firewall) is the whole inventory. The service view (controller,
    # the heads' peers, cache service, observer) leaves out owner-managed workers that are not
    # active. A missing link between two machines does not exclude either machine.
    roster = owner_workers.next_roster(state, inventory, public_keys, certificates)
    issued = topology_sign.issue(state, roster, inventory, public_keys, certificates)
    service = owner_workers.service_view(inventory, state)
    credentials = state / "credentials"
    credentials.mkdir(mode=0o700, exist_ok=True)
    controller = controller_document(ops, policy, service, release, issued)
    trust = controller_trust(control, certificates)
    # What a machine holds for its installation: the directory, the payload and the runtime archive.
    staged = {}
    control_receipts = {}

    def controller_files(payload):
        """The request controller's own files: its configuration, its trust file, and the tokens of the policy
        principals. A principal's token is made once and stays in the operator's state while the
        configuration names the principal."""
        (payload / "controller" / "credentials").mkdir(parents=True, mode=0o700)
        save(payload / "controller" / "controller.json", controller)
        (payload / "controller" / "policy.json").write_bytes(policy_bytes(policy))
        save(payload / "controller" / CONTROLLER_TRUST, trust)
        if github_secret is not None:
            path = payload / "controller" / "credentials" / GITHUB_CLIENT_SECRET
            path.write_bytes(github_secret)
            path.chmod(0o600)
        named = set(controller_credentials(controller))
        for stale in credentials.glob(PRINCIPAL_PREFIX + "*"):
            if stale.name not in named:
                stale.unlink()
        for file in sorted(named):
            token = credentials / file
            if not token.exists():
                token.write_text(secrets.token_hex(32) + "\n")
                token.chmod(0o600)
            shutil.copyfile(token, payload / "controller" / "credentials" / file)

    def send(name, payload, transfer):
        archive = payload / "install.tar"
        with tarfile.open(archive, "w") as tar:
            for child in sorted(payload.iterdir()):
                if child != archive:
                    tar.add(child, arcname=child.name)
        node = inventory[name]
        remote = ops.ssh(node, ["mktemp", "-d", "/var/tmp/cuenca-install.XXXXXXXX"], capture_output=True, text=True).stdout.strip()
        remote_payload = "/var/tmp/cuenca-config-" + digest(archive)
        transfer.upload(archive, remote_payload)
        ops.ssh(node, ["tar", "-xf", remote_payload, "-C", remote])
        return remote, remote_payload

    def stage_control(name):
        """The control node's payload: the control artifact, the controller's files and its network."""
        node = inventory[name]
        print("Send the control installation:", name, flush=True)
        transfer = Transfers(ops, node, transfer_seconds)
        with tempfile.TemporaryDirectory(prefix="configure-", dir=state) as temp:
            payload = Path(temp)
            shutil.copytree(ROOT / "host", payload / "host", ignore=shutil.ignore_patterns("__pycache__"))
            shutil.copyfile(control_file, payload / CONTROL_ARTIFACT)
            control_json = dict(version=1, instance_id=node["instance_id"], artifact_sha256=digest(control_file))
            # The cache service's authoritative catalog: the operator's static part; accepted maps stay.
            native_cache_config.stage_catalog(native_source, payload / "native-lake-cache", release["toolchains"],
                                              sorted(native_profiles))
            control_json["toolchains"] = release["toolchains"]
            save(payload / "control.json", control_json)
            (payload / "wireguard.conf").write_text(wireguard(name, inventory, public_keys))
            # The cache service's read gateway is the one overlay service of the control node.
            ports = [int(ops.cache_service()["listen"].rpartition(":")[2])]
            (payload / "firewall.nft").write_text(firewall(node, inventory, ports))
            controller_files(payload)
            remote, remote_payload = send(name, payload, transfer)
        staged[name] = dict(directory=remote, payload=remote_payload, runtime=None)

    def stage(name):
        node = inventory[name]
        if node["role"] == "control":
            return stage_control(name)
        print("Send the installation:", name, flush=True)
        preloaded = preloaded_hosts[name]
        transfer = Transfers(ops, node, transfer_seconds)
        remote_runtime = "/var/tmp/cuenca-runtime-" + release.get("archive_sha256", release['image'][7:])
        if not preloaded:
            transfer.upload(release_dir / archive_file, remote_runtime)
        with tempfile.TemporaryDirectory(prefix="configure-", dir=state) as temp:
            payload = Path(temp)
            native_cache = is_head(node)
            if native_cache:
                native_cache_config.stage_catalog(native_source, payload / "native-lake-cache", release["toolchains"],
                                                  sorted(native_profiles))
            config = host_config(node, native_cache, native_outbox, True)
            # Only the head coordinates builds and has the endpoints of its peers' host services.
            # The head's peers are the service view: an owner-managed worker in waiting is not among them.
            access = peer_access(name, service, certificates) if name in service else {}
            # A build head prepares the sources of the controller's requests: it captures only the policy's projects.
            view = host_projects(policy) if is_head(node) else None
            if view is not None and "preparation" not in node:
                raise ValueError("the head " + name + " needs a preparation block: the controller prepares sources on it")
            # These fields stay the same across additive updates. The build reads the installed topology
            # from each worker-only host when it prepares that participant.
            for peer, endpoint in access.items():
                endpoint["peer_since"] = roster["introduced"][peer]
                if not is_head(service[peer]):
                    endpoint["tracks_topology"] = True
            write_host_payload(payload, name, inventory, public_keys, release, config, host_trust(name, inventory, certificates),
                               access, publisher_config.host_policy(publisher_policy, node), view)
            if not is_head(node):
                topology_sign.stage(payload, topology_sign.bootstrap(issued, name, public_keys[name]))
            remote, remote_payload = send(name, payload, transfer)
            staged[name] = dict(directory=remote, payload=remote_payload, runtime=remote_runtime)
            if not preloaded:
                ops.ssh(node, ["ln", remote_runtime, remote + "/" + archive_file])

    # The machines that may have changed: a failed apply restarts the earlier controller only when none did.
    # Only a host that refused in its checks (CONFIGURE_REFUSED) stays out.
    changed = set()

    def install(name):
        print("Configure:", name, flush=True)
        if inventory[name]["role"] == "control":
            # The control installer has no peers-only mode: it checks everything before it restarts the
            # two control services, which takes seconds; builds on the heads go on.
            changed.add(name)
            # A failure shows the installer's own last line (control_install.main), which leaves command output out.
            checked = ops.ssh(inventory[name], ["python3", staged[name]["directory"] + "/host/control_install.py", staged[name]["directory"]],
                              capture_output=True, text=True)
            receipt = json.loads(checked.stdout)
            control_receipts[name] = receipt
            if receipt.get("cache") == "configuration refused; run services cache":
                print(name + ": " + receipt["cache"] + ": " + receipt["cache_message"], flush=True)
            return
        peers_only = (["--peers-only"] + (["--remove", ",".join(sorted(removed))] if removed else [])) if name in existing else []
        try:
            ops.ssh(inventory[name], ["python3", staged[name]["directory"] + "/host/configure.py", staged[name]["directory"]] + peers_only)
        except BaseException as error:
            # An interrupted or failed installation may have stopped its units; only a refusal changed nothing.
            if not (isinstance(error, subprocess.CalledProcessError) and error.returncode == CONFIGURE_REFUSED):
                changed.add(name)
            raise
        changed.add(name)

    def clear(name):
        ops.ssh(inventory[name], ["rm", "-rf", "--", staged[name]["directory"]])
        ops.ssh(inventory[name], ["rm", "-f", "--", staged[name]["payload"]])

    # No step before the installation changes a running service, so every machine receives its
    # installation at the same time. The workers then install at the same time, the heads after
    # them, and the control node last.
    # In a peer update, the controller delivers the peers to existing worker-only hosts, also after missed applies.
    automatic = {name for name in existing & managed if name != control and not is_head(inventory[name])} if grow else set()
    workers = sorted(name for name in reachable if name != control and not is_head(inventory[name]) and name not in automatic)
    heads = sorted(name for name in reachable if is_head(inventory[name]))
    last = sorted(name for name in reachable if inventory[name]["role"] == "control")
    stopped = False
    try:
        together(stage, workers + heads + last)
        # Every machine checks its catalog against its installed one before any machine changes: an
        # installed profile that the installation would refuse stops the apply here.
        together(lambda name: ops.ssh(inventory[name], ["python3", staged[name]["directory"] + "/host/native_cache_config.py",
                                                        "check-staged", staged[name]["directory"]]), workers + heads + last)
        if grow:
            # The new machines first, then the peers, and the request controller's machine last.
            peers = sorted((existing & managed) - unavailable - automatic)
            groups = ([n for n in workers + heads + last if n not in existing],
                      [n for n in peers if n not in last], [n for n in peers if n in last])
        else:
            groups = (workers, heads, last)
        try:
            if not grow:
                # The running controller still holds the old update pin and would send it to the hosts that
                # have the new one. It stays stopped until the control installation starts the new controller.
                stopped = True
                ops.ssh(inventory[control], ["sh", "-c", STOP_CONTROLLER])
            for group in groups:
                if group:
                    together(install, group)
        except BaseException:
            if stopped:
                restart_controller(ops, inventory[control], sorted(changed))
            raise
        # The publisher and the observer read the service view from the recorded roster.
        owner_workers.save_roster(state, roster)
        topology_sign.store(state, topology_sign.APPLIED, issued)
        if not any(receipt.get("cache") == "configuration refused; run services cache"
                   for receipt in control_receipts.values()):
            publisher_fleet.reconcile_configured(ops, unavailable=unavailable, release=runtime_record(release),
                                                credentials=store_credentials)
        save(configured, inventory)
        save(state / PUBLIC_KEYS, {name: public_keys[name] for name in sorted(inventory)})
        save(state / CERTIFICATES, {name: services for name, services in sorted(certificates.items()) if name in managed})
        prepared = load_json(state / PREPARED, {})
        save(state / PREPARED, {name: value for name, value in prepared.items() if name in inventory})
        if not grow or removed:
            forget_departed(state, inventory)
        save(state / PENDING, sorted(unavailable))
        owner_workers.after_apply(state, inventory)
    finally:
        together(clear, sorted(staged))
    # A runtime archive that did not arrive whole stays for the next try.
    together(lambda name: ops.ssh(inventory[name], ["rm", "-f", "--", staged[name]["runtime"]]),
             sorted(name for name in staged if staged[name]["runtime"]))
    if ops.deployment.revision() != revision or ops.deployment.inputs_identity() != identity:
        raise ValueError("the deployment directory changed during apply; run apply again")
    save(state / DEPLOYED, dict(revision, release=runtime_record(release), inputs_sha256=identity))
    if not grow:
        # The inputs come from the cluster directory; the copies of an earlier release go.
        for name in EARLIER_INPUTS:
            (state / name).unlink(missing_ok=True)
        if (state / "services" / "observer").is_dir() and not any((state / "services" / "observer").iterdir()):
            (state / "services" / "observer").rmdir()
    # The status check confirms the controller's membership; only then are staged
    # owner-managed activations admitted. A failure keeps them for the next apply.
    ops.status(skip=unavailable)
    owner_states = owner_workers.promote_activations(state, service)
    ops.refresh_observer()
    result = dict(installed=sorted(reachable if not grow else set(reachable) - existing),
                  peers_updated=sorted((existing & managed) - unavailable) if grow else [], pending=sorted(unavailable))
    if automatic:
        result["peers_updated"] = sorted(set(result["peers_updated"]) - automatic)
        result["controller_managed"] = sorted(automatic)
    if owner_states:
        result["owner_managed"] = owner_states
        records = owner_workers.read_records(state)
        records = owner_workers.observed(ops, records)
        behind = sorted(name for name, record in records.items() if owner_workers.effective(record)[0]
                        and owner_workers.effective(record)[1] < roster["revision"])
        if behind:
            result["owner_updates_pending"] = behind
        missing = owner_workers.missing_peers(service, records, roster)
        if missing:
            result["missing_peers"] = missing
    return result


# The programs that run as root on the control node define servicetls from its source (servicetls.embedded)
# and call with the controller's identity.
CONTROL_CALLER = servicetls.embedded("servicetls") + '''CONTROLLER_IDENTITY = servicetls.identity(%r)
''' % str(control_install.IDENTITY / "controller")

# The arguments name the URLs that may be unavailable during a peer update, and those of owner-managed workers.
# The host probe runs on the control node with the controller's machine list and identity (role controller).
CONTROL_HOST_PROBE = CONTROL_CALLER + '''import json
from pathlib import Path
controller=json.loads(Path('/etc/cuenca-controller/controller.json').read_text())
for machine in controller['machines']:
 try:
  info=servicetls.call(machine['url']+'/v1/info', identity=CONTROLLER_IDENTITY, receiver=machine['certificate'], service='host', timeout=10)
 except OSError as exc:
  if machine['url'] not in sys.argv[1:]: raise
  print(machine['url'], 'NOT REACHED:', type(exc).__name__); continue
 # An owner-managed worker installs the software of the update pin itself, after the apply.
 if machine['url'] not in sys.argv[1:]:
  assert {pin:{k:v for k,v in entry.items() if k!='directory'} for pin,entry in info['toolchains'].items()} == controller['toolchains'], info
  assert info.get('update_pin') == controller['update_pin']['id'], info
 print(machine['url'], 'ready', 'toolchains', sorted(info['toolchains']), 'cuenca revision', info['cuenca_revision'], 'update pin', info.get('update_pin'))
'''

# CONTROLLER_URL is the controller's private API on the control node's loopback. The controller's own
# identity has the role admin there, which reads GET /v1/status only.
CONTROLLER_PROBE = CONTROL_CALLER + '''import json, subprocess, time
from pathlib import Path
path=Path('/etc/cuenca-controller/controller.json')
if not path.exists(): sys.exit('this machine has no request controller configuration; run the installation')
controller=json.loads(path.read_text())
print('cuenca-controller', subprocess.run(['systemctl','is-active','cuenca-controller'],capture_output=True,text=True).stdout.strip())
status=error=None
for turn in range(30):
 try:
  status=servicetls.call(CONTROLLER_URL+'/v1/status', identity=CONTROLLER_IDENTITY, receiver=CONTROLLER_IDENTITY[1].read_text(),
                         service='controller', timeout=30)
  if all(machine['reachable'] or machine['name'] in TOLERATED for machine in status['machines']) and {m['name'] for m in status['machines']} == {m['name'] for m in controller['machines']}: break
 except OSError as exc: error=exc
 time.sleep(2)
if status is None: sys.exit('the request controller does not answer: %s' % error)
if {m['name'] for m in status['machines']} != {m['name'] for m in controller['machines']}:
 sys.exit('the controller has not accepted the configured membership')
gib=lambda n: '%.1f GiB' % (n / 2**30)
print('request controller: queued', status['queued'], 'running', status['running'])
for machine in status['machines']:
 receipt=machine.get('installed_topology', {})
 topology=''
 if 'desired_topology' in machine:
  installed=receipt['revision'] if receipt.get('complete') else 'unconfirmed'
  topology='topology %s/%s %s' % (installed, machine['desired_topology'], 'current' if machine.get('topology_current') else 'pending')
 print(' ', machine['name'], 'reachable' if machine['reachable'] else 'NOT REACHED', 'attempts', machine['attempts'], 'of', machine['max_running_attempts'], 'free', gib(machine['free_bytes']), topology)
# The control node's own disk: the state volume with its cleanup, and the root filesystem.
control=status['control']; disk=control['disk']
print('control state volume: free', gib(disk['free_bytes']), 'of', gib(disk['total_bytes']), 'target', gib(disk['target_bytes']),
      'refuses requests below', gib(control['reserve_bytes']), 'last complete cleanup', disk.get('last_complete', 'never'))
for task in disk['tasks'] or []:
 if task.get('skip'): print('  cleanup', task['name'], 'skipped:', task['skip'], '(%d in a row)' % task.get('consecutive_skips', 0))
if disk.get('error'): print('  cleanup error:', disk['error'])
print('control root: free', gib(control['system_free_bytes']), 'of', gib(control['system_total_bytes']))
print('cache service report:', control['cache']['reported_at'] if control.get('cache') else 'none')
unreached=sorted(m['name'] for m in status['machines'] if not m['reachable'])
if set(unreached) - TOLERATED: sys.exit('the request controller does not reach every machine')
'''


# cluster status warns about a recorded certificate with less time left than this.
CERTIFICATE_WARNING = datetime.timedelta(days=365)


def expiring_certificates(state, now=None):
    """One warning line for each recorded certificate (CERTIFICATES) that has less than a year left.

    An expired certificate stays in the service configuration: the Go services log a warning and
    refuse only the handshakes with that service, so its machine is unavailable."""
    now = now or datetime.datetime.now(datetime.timezone.utc)
    lines = []
    for machine, services in sorted(load_certificates(state).items()):
        for service, pem in sorted(services.items()):
            end = servicetls.not_after(pem)
            if end < now:
                lines.append("Warning: the certificate of the service %s on %s expired on %s; "
                             "%s is unavailable until it has a new identity" % (service, machine, end.date(), machine))
            elif end - now < CERTIFICATE_WARNING:
                lines.append("Warning: the certificate of the service %s on %s expires on %s" % (service, machine, end.date()))
    return lines


def status(ops, skip=()):
    """Print the deployed commit, the certificates that end within a year, the services of every node, then
    probe the host services and the request controller."""
    record = deployed(ops.state)
    if record is not None:
        print("Deployed commit", record.get("commit") or "(none)", "of", record.get("path") or str(ops.deployment.path),
              "(with uncommitted changes)" if record.get("dirty") else "", flush=True)
        if record["inputs_sha256"] != ops.deployment.inputs_identity():
            print("The service inputs of", ops.deployment.path, "differ from the installed ones", flush=True)
    for line in expiring_certificates(ops.state):
        print(line, flush=True)
    inventory = ops.inventory()
    optional = set(skip) & inventory.keys()
    for name, node in sorted(inventory.items()):
        if name in optional:
            print("\n" + name, "(SSH skipped after earlier outage, see live controller status below)", flush=True)
            continue
        if owner_managed(node):
            # The control node's host probe below reaches an active owner-managed worker over WireGuard.
            print("\n" + name, "(owner-managed; no operator SSH)", flush=True)
            continue
        print("\n" + name, flush=True)
        if node["role"] == "control":
            ops.ssh(node, ["sh", "-c", "systemctl is-active wg-quick@cuenca cuenca-firewall cuenca-controller.service cuenca-cache.service; df -h /var/lib/cuenca-control; wg show cuenca latest-handshakes"])
        else:
            ops.ssh(node, ["sh", "-c", "systemctl is-active wg-quick@cuenca cuenca-firewall cuenca-host.service; docker ps --format '{{.Names}} {{.Status}}'; df -h /var/lib/cuenca; wg show cuenca latest-handshakes"])
    control = inventory[control_name(inventory)]
    optional.update(name for name, node in inventory.items() if owner_managed(node))
    tolerated = ["https://" + inventory[name]["overlay_ipv4"] + ":%d" % HOST_PORT for name in sorted(optional)]
    ops.ssh(control, ["python3", "-c", CONTROL_HOST_PROBE, *tolerated])
    # The request controller answers, and it reaches every managed machine. It needs a moment after a
    # start: to listen, and to ask every machine once.
    url = control_install.PRIVATE_URL
    ops.ssh(control, ["python3", "-c", "TOLERATED=set(%r)\nCONTROLLER_URL=%r\n" % (sorted(optional), url) + CONTROLLER_PROBE])


def check_hosts(ops, inventory, names, release, seconds, *, peers_only=()):
    """Readiness checks also cover previously prepared machines on a full upgrade."""
    pending = set(unprepared_hosts(ops, inventory, names))

    def host(name):
        node = inventory[name]
        ops.wait_ready(node)
        args = prerequisite_arguments(node, release, check_only=True)
        # Only the first control bootstrap needs the system disk floor. A peer
        # update installs no runtime or toolchains on an existing head.
        if name in peers_only or (node["role"] == "control" and name not in pending):
            args.append("--existing")
        result = ops.ssh(node, ["python3", "-c", (ROOT / "host/prerequisites.py").read_text(), *args],
                         capture_output=True, text=True, timeout=seconds)
        report = json.loads(result.stdout)
        if node["role"] == "control":
            reserve = ops.controller_limits()["reserve_bytes"]
            control_install.validate_reserve(reserve, report["disk"]["total_bytes"])
            # A low reserve pauses intake. The operator can still retire a peer.
            if name not in peers_only and report["disk"]["free_bytes"] < reserve:
                raise ValueError("the control state volume has less free space than controller.json reserve_bytes")
        if "docker_driver_status" in report:
            runtime_fetch.check_store(report.pop("docker_driver_status"))
        return dict(report, prepared=name not in pending)

    return together(host, sorted(names))


def check(ops, release_dir, remote=True, seconds=300):
    """Check the cluster directory against the release, then every host, without changing anything.

    The offline part contacts no host and needs no secret. It checks that each file states every
    setting and no zero or empty value where the control node has a default, the references
    between the files, the inventory and the release, and the secret names. The control node
    checks the value ranges when it installs the files. With a secrets directory or a secret in
    the environment, it also checks that every secret of secrets.json is in one source, and that
    each secret file is private.
    """
    import services
    deployment = ops.deployment
    deployment.check_release(release_dir)
    release, _, archive_path = load_release(release_dir, ops.deployment)
    inventory = ops.inventory()
    report = dict(nodes=sorted(inventory), control=control_name(inventory), heads=head_names(inventory),
                  image=release["image"], toolchains=release["toolchains"],
                  runtime_archive=runtime_source(release, archive_path))
    policy = service_inputs(ops, inventory, release)[0]
    services.check_inputs(ops, policy, inventory)
    deployment.check_secret_names()
    report["secrets"] = deployment.needed_secrets()
    ops.secrets.check(deployment.secret_names())
    owner = sorted(set(inventory) - set(owner_workers.managed_names(inventory)))
    if owner:
        # Their owners check them with `cuenca worker`; the operator does not reach them.
        report["owner_managed"] = owner
    if remote:
        topology_sign.check_support()
        report["hosts"] = check_hosts(ops, inventory, owner_workers.managed_names(inventory), release, seconds)
    return report
