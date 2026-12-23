"""Owner-managed workers: registration records, derived views, invitations and activation.

An owner-managed worker is a dedicated machine that its owner installs with the public
Cuenca tools (`cuenca worker`, worker.py). The operator has no SSH access to it and never
holds its private keys. Like every machine of the cluster, the worker has a service identity:
its request gives its certificate, which the operator keeps in the registration record.
The invitation gives the worker the certificates of its callers and holds no secret. The
operator's private state holds one registration record for each such worker in
`owner-workers.json`:

  request                the owner's public request: name, UUID, WireGuard public key,
                         certificate, public IPv4 address, architecture and declared capacity
  overlay_ipv4           the overlay address that the operator assigned
  state                  "approved": recorded; the managed hosts do not have its peer yet
                         "pending": the managed hosts have its peer; not in service
                         "active": the head checked it and an apply admitted it
  installed_revision     the peer revision of the last admitted installation
  invitation             digest, generation, peer revision and compatibility key of the
                         last export
  activation             a checked installation on its way to admission: its revision,
                         its compatibility key, and whether the publisher has the new
                         membership
  compatibility          the key of the admitted installation (compatibility)

Three views derive from the inventory and the records:

  SSH targets   the managed nodes only (managed_names); every operator SSH path refuses
                an owner-managed node (refuse_ssh)
  network       every node: managed hosts get WireGuard peers and firewall rules for
                approved, pending and active owner-managed workers
  service       managed nodes, active owner-managed workers, and workers whose activation
                the publisher already has. The controller schedules each head with
                the workers that know it. The request controller, the heads' peers, the
                cache service and the observer use only this view.

The worker's host service reports the digest, the generation and the peer revision of the
invitation that the owner installed completely (the `info` of `/v1/status`). The activation
probe reads that report from a head over mutual TLS: it proves that the machine with the
recorded key installed the last exported invitation.

Activation order: the head checks the worker; the publisher enrolls the prospective
service view; only then does an additive apply give the controller the new membership.
A failure before the publisher step leaves the worker out of service. A failure after it
leaves a durable activation that the next apply completes. The worker becomes active
only after the apply's status check confirms the controller's membership.

The owner installs only the root part: the host programs of deploy/host that root runs,
the units, the settings, the peers, the trust file and the publisher destination. The worker
installs its software (the runtime and the toolchains) itself, as its build user, from
the update pin that the controller sends (host/software.py); a release needs no owner.
The compatibility key covers the root part only. Before any managed host changes, an
apply compares each worker's key with the key of the current root part. A full apply
takes a worker with another key out of service until its owner installs a new invitation;
an additive apply refuses the change.

The network roster in `owner-network.json` counts peer revisions. Each change of the set
of peers, keys or addresses after a successful installation is a new revision. Each
export has a new invitation generation (`owner-invitations.json`), so an owner's machine
refuses an earlier invitation, for example one with an earlier release.
"""
import ast
import datetime
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import topology_sign

from contracts import NAME, free_space_target, is_head, settings, worker_input_cache
from host_identity import is_instance_id
import servicetls

RECORDS = "owner-workers.json"
NETWORK = "owner-network.json"
GENERATIONS = "owner-invitations.json"
STATES = ("approved", "pending", "active")
REQUEST_KIND = "cuenca-owner-worker-request"
INVITATION_KIND = "cuenca-owner-worker-invitation"
# Bound each exchanged document separately from the operator's aggregate
# records, which include a certificate of about 10 KiB per owner-managed worker.
MAX_DOCUMENT = 1024 * 1024
MAX_RECORDS_BYTES = 4 * 1024 * 1024
WIREGUARD_KEY = re.compile(r"[A-Za-z0-9+/]{43}=")
HEX64 = re.compile(r"[a-f0-9]{64}")
# A handshake older than this does not prove that the worker answers now.
HANDSHAKE_SECONDS = 300

REQUEST_FIELDS = {"version", "kind", "name", "instance_id", "wireguard_public_key", "certificate", "public_ipv4", "architecture",
                  "cpus", "memory_mb", "slots", "data_gib", "dedicated_host", "min_free_bytes", "worker_input_cache"}
REQUEST_OPTIONAL = {"min_free_bytes", "worker_input_cache"}
RECORD_FIELDS = {"request", "overlay_ipv4", "state", "installed_revision", "invitation", "activation", "compatibility"}
RECORD_OPTIONAL = {"installed_revision", "invitation", "activation", "compatibility"}
# The runtime fields that an owner needs. Operator transfer fields (for example
# archive_remote_host and archive_remote_path) never enter an invitation.
RELEASE_FIELDS = {"image", "toolchains", "architecture", "toolchain_set", "archive_url", "archive_sha256",
                  "archive_bytes", "archive_file", "cuenca_revision", "rootfs_url", "rootfs_sha256", "rootfs_bytes"}
RELEASE_REQUIRED = RELEASE_FIELDS - {"archive_file", "cuenca_revision"}
HOST_FIELDS = {"role", "instance_id", "public_ipv4", "overlay_ipv4", "cpus", "memory_mb", "slots", "data_gib",
               "max_workers", "max_running_attempts", "attempt_head_worker_slots", "min_free_bytes",
               "worker_input_cache", "native_lake_cache", "native_cache_outbox", "native_cache_publisher"}
HOST_OPTIONAL = {"worker_input_cache", "native_cache_publisher"}
# No operator profile is copied into an invitation.
INVITATION_FIELDS = {"version", "kind", "name", "instance_id", "wireguard_public_key", "tools", "release", "host",
                     "peers", "peer_revision", "generation", "trust", "publisher", "topology"}
INVITATION_OPTIONAL = {"publisher", "topology"}
PEER_FIELDS = {"name", "public_key", "overlay_ipv4", "endpoint_ipv4"}
# The report of the installed invitation in the info of the worker's /v1/status (hostservice.InstalledInvitation).
REPORT_FIELDS = ("sha256", "generation", "peer_revision")


# Field checks


def worker_name(name):
    if not isinstance(name, str) or not NAME.fullmatch(name):
        raise ValueError("invalid worker name")
    return name


def wireguard_key(value):
    if not isinstance(value, str) or not WIREGUARD_KEY.fullmatch(value):
        raise ValueError("invalid WireGuard public key")
    return value


def unicast_ipv4(value, field):
    if not isinstance(value, str):
        raise ValueError(field + " must be an IPv4 address")
    address = ipaddress.IPv4Address(value)
    if str(address) != value or address.is_unspecified or address.is_loopback or address.is_multicast:
        raise ValueError(field + " must be a reachable unicast IPv4 address in canonical form")
    return value


def positive(document, field):
    if type(document.get(field)) is not int or document[field] < 1:
        raise ValueError("positive integer required: " + field)


def counter(value):
    return type(value) is int and value >= 1


def exact_fields(document, fields, optional, what):
    if not isinstance(document, dict):
        raise ValueError(what + " must be a JSON object")
    unknown, missing = set(document) - fields, (fields - optional) - set(document)
    if unknown or missing:
        raise ValueError(what + ": " + "; ".join(filter(None, (
            unknown and "unknown " + ", ".join(sorted(unknown)),
            missing and "missing " + ", ".join(sorted(missing))))))


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def read_document(path, maximum=MAX_DOCUMENT):
    """Read a bounded JSON document from a regular file."""
    path = Path(path)
    with path.open("rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode):
            raise ValueError(str(path) + " must be a regular file")
        data = stream.read(maximum + 1)
    if len(data) > maximum:
        raise ValueError(str(path) + " is too large")
    return json.loads(data)


# A new request needs a certificate with at least this much time left.
MIN_CERTIFICATE_LIFE = datetime.timedelta(days=365)


def validate_request(document, keys=True, fresh=True):
    """The owner's public enrollment request. It holds no secret.

    Without `keys`, the WireGuard key and the certificate are not checked: the owner's installer
    checks the other fields before it makes the keys. With `fresh` (a new request), the certificate
    must be valid for MIN_CERTIFICATE_LIFE at least. A stored record is checked without `fresh`, so
    that an expired registration can be listed and removed.
    """
    exact_fields(document, REQUEST_FIELDS, REQUEST_OPTIONAL, "owner worker request")
    if type(document["version"]) is not int or document["version"] != 1 or document["kind"] != REQUEST_KIND:
        raise ValueError("owner worker request: unsupported version or kind")
    worker_name(document["name"])
    if not is_instance_id(document["instance_id"]):
        raise ValueError("owner worker request: instance_id must be a lowercase UUID")
    if keys:
        wireguard_key(document["wireguard_public_key"])
        try:
            end = servicetls.not_after(document["certificate"])
        except ValueError as error:
            raise ValueError("owner worker request: the certificate: " + str(error)) from None
        if fresh and end - datetime.datetime.now(datetime.timezone.utc) < MIN_CERTIFICATE_LIFE:
            raise ValueError("owner worker request: the certificate ends on %s; it must be valid for %d more days at least"
                             % (end.date(), MIN_CERTIFICATE_LIFE.days))
    unicast_ipv4(document["public_ipv4"], "public_ipv4")
    if document["architecture"] not in ("amd64", "arm64"):
        raise ValueError("owner worker request: unsupported architecture")
    for field in ("cpus", "memory_mb", "slots", "data_gib"):
        positive(document, field)
    if document["slots"] > document["cpus"]:
        raise ValueError("owner worker request: slots must be within the CPU budget")
    if document["dedicated_host"] is not True:
        raise ValueError("owner worker request: the machine must be a dedicated host")
    if "min_free_bytes" in document:
        positive(document, "min_free_bytes")
        settings(dict(data_gib=document["data_gib"], min_free_bytes=document["min_free_bytes"]))
    if "worker_input_cache" in document:
        worker_input_cache(dict(data_gib=document["data_gib"], worker_input_cache=document["worker_input_cache"]))
    return document


# Registration records


def validate_record(name, record):
    exact_fields(record, RECORD_FIELDS, RECORD_OPTIONAL, "owner worker record " + name)
    validate_request(record["request"], fresh=False)
    if record["request"]["name"] != name:
        raise ValueError("owner worker record name differs from its request: " + name)
    ipaddress.IPv4Address(record["overlay_ipv4"])
    if record["state"] not in STATES:
        raise ValueError("invalid owner worker state: " + name)
    revision = record.get("installed_revision", 0)
    if type(revision) is not int or revision < 0 or (record["state"] == "active" and revision == 0):
        raise ValueError("invalid installed revision: " + name)
    invitation = record.get("invitation")
    if invitation is not None and (not isinstance(invitation, dict)
                                   or set(invitation) != {"sha256", "generation", "peer_revision", "compatibility"}
                                   or not counter(invitation["generation"])):
        raise ValueError("invalid invitation record: " + name)
    activation = record.get("activation")
    if activation is not None and (not isinstance(activation, dict)
                                   or set(activation) != {"revision", "published", "compatibility"}
                                   or not counter(activation["revision"]) or type(activation["published"]) is not bool):
        raise ValueError("invalid activation record: " + name)
    if "compatibility" in record and not (isinstance(record["compatibility"], str) and HEX64.fullmatch(record["compatibility"])):
        raise ValueError("invalid compatibility key: " + name)
    return record


def read_records(state):
    path = Path(state) / RECORDS
    try:
        info = path.lstat()
    except FileNotFoundError:
        return {}
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_size > MAX_RECORDS_BYTES:
        raise ValueError("owner worker records must be a private bounded regular file")
    records = json.loads(path.read_text())
    if not isinstance(records, dict):
        raise ValueError("owner worker records must be an object")
    for name, record in records.items():
        worker_name(name)
        validate_record(name, record)
    return records


def save_records(state, records):
    for name, record in records.items():
        validate_record(name, record)
    data = (json.dumps(records, indent=2, sort_keys=True) + "\n").encode()
    if len(data) > MAX_RECORDS_BYTES:
        raise ValueError("owner worker records exceed their size bound")
    servicetls.atomic_write(Path(state) / RECORDS, data)


def owner_managed(node):
    return isinstance(node, dict) and node.get("owner_managed") is True


def refuse_ssh(node):
    """Every operator SSH path calls this: no administration session reaches an owner-managed worker."""
    if owner_managed(node):
        raise ValueError("operator SSH to an owner-managed worker is not allowed (" + str(node.get("public_ipv4")) + ")")


def managed_names(inventory):
    """The SSH targets of the operator: every node that is not owner-managed."""
    return sorted(name for name, node in inventory.items() if not owner_managed(node))


def control_of(inventory):
    """The control node, which runs the control services."""
    nodes = [node for node in inventory.values() if node.get("role") == "control"]
    if len(nodes) != 1:
        raise ValueError("inventory must have one control node")
    return nodes[0]


def owner_node(record, head):
    """The inventory node of one owner-managed worker.

    `head` is the control node: the cluster's execution settings and the operator
    networks come from it. A request without `min_free_bytes` takes the cluster's,
    which must be smaller than the worker's data filesystem."""
    request = record["request"]
    node = settings(head)
    if "min_free_bytes" not in request and node["min_free_bytes"] >= request["data_gib"] * 1024**3:
        raise ValueError("owner worker %s: the cluster's free-space floor (%d bytes) is not smaller than its %d GiB data filesystem; "
                         "the owner must make a new request with --min-free-bytes"
                         % (request["name"], node["min_free_bytes"], request["data_gib"]))
    node.update(role="worker", owner_managed=True, instance_id=request["instance_id"],
                public_ipv4=request["public_ipv4"], overlay_ipv4=record["overlay_ipv4"],
                cpus=request["cpus"], memory_mb=request["memory_mb"], slots=request["slots"],
                data_gib=request["data_gib"], max_workers=1, max_running_attempts=0,
                attempt_head_worker_slots=0, operator_cidrs=list(head["operator_cidrs"]),
                min_free_bytes=request.get("min_free_bytes", node["min_free_bytes"]))
    if "worker_input_cache" in request:
        node["worker_input_cache"] = request["worker_input_cache"]
        worker_input_cache(node)
    return node


def merge_inventory(managed, state):
    """The managed inventory and one node for each registration record. The caller validates the result."""
    records = read_records(state)
    if not records:
        return managed
    if managed.keys() & records.keys():
        raise ValueError("owner-managed worker name collides with the managed inventory")
    head = control_of(managed)
    return dict(managed, **{name: owner_node(record, head) for name, record in sorted(records.items())})


def recorded_keys(state, inventory):
    return {name: record["request"]["wireguard_public_key"]
            for name, record in read_records(state).items() if name in inventory}


# Network roster and the service view


def load_roster(state):
    path = Path(state) / NETWORK
    if not path.exists():
        return dict(revision=0, members={}, introduced={})
    roster = json.loads(path.read_text())
    if (not isinstance(roster, dict) or set(roster) - {"revision", "members", "introduced", "replaced"}
            or type(roster["revision"]) is not int or roster["revision"] < 0
            or not isinstance(roster["members"], dict) or not isinstance(roster["introduced"], dict)):
        raise ValueError("invalid owner network roster")
    return roster


def caller_certificates(name, node, certificates):
    """The SHA-256 of the certificates with which a node calls an owner-managed worker: the control
    services of the control node, the host service of a head. Empty for any other node."""
    services = ("controller", "cache", "observer") if node["role"] == "control" else ("host",) if is_head(node) else ()
    if not services:
        return []
    return [hashlib.sha256("".join(certificates[name][service] for service in services).encode()).hexdigest()]


def next_roster(state, inventory, public_keys, certificates):
    """The roster after a successful installation of `inventory`; a changed roster is a new revision.

    A member is the WireGuard key, the addresses and the caller certificates (caller_certificates) of
    a node, as for WireGuard peers. A worker must know the current head's certificate
    as well as its WireGuard peer before the controller can pair them."""
    current = topology_sign.load(state, topology_sign.ISSUED).get("roster") or load_roster(state)
    members = {name: [public_keys[name], node["overlay_ipv4"], node["public_ipv4"], node["instance_id"],
                      node.get("private_network"), node.get("private_ipv4")]
               + caller_certificates(name, node, certificates)
               for name, node in sorted(inventory.items())}
    if members == current["members"]:
        return current
    revision = current["revision"] + 1
    introduced = {name: current["introduced"].get(name, revision) if current["members"].get(name) == entry else revision
                  for name, entry in members.items()}
    replaced = any(members.get(name) != old for name, old in current["members"].items())
    return dict(revision=revision, members=members, introduced=introduced,
                replaced=revision if replaced else current.get("replaced", 0))


def save_roster(state, roster):
    servicetls.atomic_write(Path(state) / NETWORK, (json.dumps(roster, indent=2, sort_keys=True) + "\n").encode())


def effective(record):
    """Whether a worker is in service, and the peer revision it installed; a published activation counts."""
    activation = record.get("activation")
    if activation is not None and activation["published"]:
        return True, activation["revision"]
    return record["state"] == "active", record.get("installed_revision", 0)


def service_view(inventory, state, records=None):
    """Admit each worker independently. Placement checks its links to the heads."""
    records = read_records(state) if records is None else records
    return {name: node for name, node in inventory.items()
            if not owner_managed(node) or (name in records and effective(records[name])[0])}


def missing_peers(inventory, records, roster):
    """Peers that the admitted invitations lack, by owner-managed worker."""
    result = {}
    for name, record in sorted(records.items()):
        serving, installed = effective(record)
        if serving and name in inventory:
            missing = sorted(peer for peer, since in roster["introduced"].items()
                             if peer != name and peer in inventory and since > installed)
            if missing:
                result[name] = missing
    return result


def service_inventory(ops):
    return service_view(ops.inventory(), ops.state)


def invitation_host(node, outbox, publisher):
    """The host configuration and publisher policy that an invitation gives a worker: allowlisted fields only."""
    import publisher_config
    host = {key: value for key, value in node.items() if key not in ("operator_cidrs", "owner_managed")}
    host.update(native_lake_cache=False, native_cache_outbox=bool(outbox))
    policy = None
    if publisher:
        host["native_cache_publisher"] = True
        policy = publisher_config.host_policy(publisher, node)
    return host, policy


# Host fields of an attempt head. An invitation always gives them as 0 (validate_invitation), and a
# worker does not use them, so they are not in the compatibility key.
ATTEMPT_FIELDS = ("max_running_attempts", "attempt_head_worker_slots")


# The programs of deploy/host that root runs on a worker: the prerequisites, the installer, the
# check before each build unit, and the programs of the root units.
ROOT_PROGRAMS = ("topology.py", "prerequisites.py", "configure.py", "precheck.py", "attempts.py", "data_balance.py", "profile_sync.py")


def root_files(host=Path(__file__).resolve().parents[1] / "host"):
    """The SHA-256 of each file of a host directory that root runs on a worker, by relative path.

    The files are ROOT_PROGRAMS, the modules of the host directory that they import, also
    indirectly, and the unit files of systemd/. Files that only the build user or the control
    node runs do not count. The compatibility key and the owner's installer
    (worker.peer_update) use this one selection."""
    host = Path(host)
    missing = [name for name in ROOT_PROGRAMS if not (host / name).is_file()]
    if missing:
        raise ValueError(str(host) + " lacks the root programs " + ", ".join(missing))
    names, pending = set(), list(ROOT_PROGRAMS)
    while pending:
        name = pending.pop()
        if name in names or not (host / name).is_file():
            continue
        names.add(name)
        for node in ast.walk(ast.parse((host / name).read_bytes())):
            if isinstance(node, ast.Import):
                pending += [alias.name.partition(".")[0] + ".py" for alias in node.names]
            elif isinstance(node, ast.ImportFrom) and node.module and not node.level:
                pending.append(node.module.partition(".")[0] + ".py")
    names |= {"systemd/" + path.name for path in (host / "systemd").iterdir() if path.is_file()}
    return {name: hashlib.sha256((host / name).read_bytes()).hexdigest() for name in sorted(names)}


def compatibility(host, policy):
    """One key for the root part of a worker's installation: its settings, its publisher destination,
    and the host files that root installs and runs (root_files). It names no runtime or toolchain."""
    host = {key: value for key, value in host.items() if key not in ATTEMPT_FIELDS}
    return hashlib.sha256(canonical(dict(host=host, publisher=policy, files=root_files()))).hexdigest()


def check_compatibility(state, inventory, outbox, publisher, grow):
    """Before managed hosts change: a worker whose installation no longer matches leaves service.

    A full installation demotes it to pending; its owner needs a new invitation, and the
    operator a new activation. An additive installation cannot take a worker out of
    the controller, so it refuses the change.
    """
    records = read_records(state)
    changed = []
    for name, record in sorted(records.items()):
        if name not in inventory:
            continue
        key = compatibility(*invitation_host(inventory[name], outbox, publisher))
        activation = record.get("activation")
        stale_activation = activation is not None and activation["compatibility"] != key
        stale_active = record["state"] == "active" and record.get("compatibility") != key
        if stale_activation:
            del record["activation"]
        if stale_active:
            record["state"] = "pending"
        if stale_activation or stale_active:
            changed.append(name)
    if changed and grow:
        raise ValueError("the configuration of owner-managed workers changed (" + ", ".join(changed)
                         + "); drain the cluster and run apply --full")
    if changed:
        save_records(state, records)
        print("Owner-managed workers leave service until their owners install a new invitation:",
              ", ".join(changed), flush=True)
    return changed


def after_apply(state, inventory):
    """After a successful installation the managed hosts carry the peers of approved workers."""
    records = read_records(state)
    changed = False
    for name, record in records.items():
        if record["state"] == "approved" and name in inventory:
            record["state"] = "pending"
            changed = True
    if changed:
        save_records(state, records)


def promote_activations(state, service):
    """After the controller confirmed the membership: published activations in service are active."""
    records = read_records(state)
    changed = False
    for name, record in records.items():
        activation = record.get("activation")
        if activation is not None and activation["published"] and name in service:
            record.update(state="active", installed_revision=activation["revision"],
                          compatibility=activation["compatibility"])
            del record["activation"]
            changed = True
    if changed:
        save_records(state, records)
    return {name: record["state"] for name, record in sorted(records.items())}


def observed(ops, records):
    """The records with the peer revision that each worker reports now; the operator state does not change."""
    import membership
    if not any(effective(r)[0] for r in records.values()):
        return records
    try:
        machines = membership.status(ops)["machines"]
    except (OSError, subprocess.SubprocessError, ValueError, KeyError):
        machines = []
    live = {m["name"]: m for m in machines}
    result = dict(records)
    for name, record in records.items():
        if not effective(record)[0]:
            continue
        machine = live.get(name, {})
        current = machine.get("installed_topology", {})
        result[name] = dict(record, reachable=machine.get("reachable", False))
        if current.get("complete") and (current["revision"] < machine.get("desired_topology", 0)
                                         or machine.get("topology_current")):
            result[name]["installed_revision"] = current["revision"]
        elif "desired_topology" in machine:
            # The controller confirms no complete update: do not show the revision of the admission.
            result[name]["installed_revision"] = 0
    return result


def report(ops):
    """Registration, confirmed peer revisions and pending updates."""
    from cluster_install import CONFIGURED, load_json
    inventory = ops.inventory()
    records = observed(ops, read_records(ops.state))
    roster = load_roster(ops.state)
    configured = load_json(ops.state / CONFIGURED, {})
    service = service_view(inventory, ops.state, records)
    workers = {}
    for name, record in sorted(records.items()):
        # in_service reports an admission that an apply completed and the controller confirmed,
        # not the desired membership of a staged activation.
        entry = dict(state=record["state"], installed_revision=record.get("installed_revision", 0),
                     invitation_revision=(record.get("invitation") or {}).get("peer_revision"),
                     invitation_generation=(record.get("invitation") or {}).get("generation"),
                     network_prepared=name in configured,
                     in_service=record["state"] == "active" and name in service)
        if "activation" in record:
            entry["activation"] = ("publisher has it; not admitted yet; run apply" if record["activation"]["published"]
                                   else "not admitted; run owner activate again")
        if "reachable" in record:
            entry["reachable"] = record["reachable"]
        if effective(record)[0] and effective(record)[1] < roster["revision"]:
            entry["pending_update"] = "waiting for automatic topology confirmation"
        workers[name] = entry
    return dict(peer_revision=roster["revision"], workers=workers,
                missing_peers=missing_peers(service, records, roster))


# Operator commands


def approve(ops, request_path, overlay=None):
    """Record an approved request, with its certificate. The next `apply` gives the managed hosts the worker's peer."""
    from cluster_install import CONFIGURED, PUBLIC_KEYS, deployed_release, load_certificates, load_json, validate_inventory
    document = validate_request(read_document(request_path))
    name = document["name"]
    records = read_records(ops.state)
    if name in records:
        record = records[name]
        if record["request"] == document and overlay in (None, record["overlay_ipv4"]):
            return dict(name=name, state=record["state"], overlay_ipv4=record["overlay_ipv4"])
        raise ValueError("a registration for " + name + " exists with other values; remove it first")
    inventory = ops.inventory()
    if name in inventory:
        raise ValueError("worker name already exists in the inventory")
    # A removed worker keeps its peer on the hosts until a full apply revokes it.
    # A new registration under that name must not inherit it.
    if name in load_json(ops.state / CONFIGURED, {}):
        raise ValueError("the earlier registration of " + name + " is not revoked yet; run a drained apply --full first")
    deployed = deployed_release(ops.state)
    if deployed is not None and deployed.get("architecture") != document["architecture"]:
        raise ValueError("the worker's architecture differs from the deployed release")
    keys = set(load_json(ops.state / PUBLIC_KEYS, {}).values()) | {
        record["request"]["wireguard_public_key"] for record in records.values()}
    if document["wireguard_public_key"] in keys:
        raise ValueError("the WireGuard public key belongs to another machine")
    # A certificate gives a caller its role, so it must name one machine only.
    recorded = [pem for machine, services in load_certificates(ops.state).items() if machine != name for pem in services.values()]
    if servicetls.certificate_der(document["certificate"]) in {servicetls.certificate_der(pem) for pem in recorded}:
        raise ValueError("the certificate belongs to another machine")
    head = control_of(inventory)
    network = ipaddress.IPv4Network(head["overlay_ipv4"] + "/24", strict=False)
    used = {node["overlay_ipv4"] for node in inventory.values()}
    if overlay is None:
        overlay = next((str(network.network_address + i) for i in range(100, 255)
                        if str(network.network_address + i) not in used), None)
        if overlay is None:
            raise ValueError("no overlay address is free; give --overlay-ipv4")
    overlay = str(ipaddress.IPv4Address(overlay))
    if (ipaddress.IPv4Address(overlay) not in network
            or overlay in (str(network.network_address), str(network.broadcast_address))):
        raise ValueError("the overlay address must be a host address in the control node's overlay /24")
    # The worker's installation needs its floor below the free-space target of its data filesystem
    # (contracts.settings). The request checked its own floor; without one, the worker takes the cluster's.
    if "min_free_bytes" not in document:
        floor, target = settings(head)["min_free_bytes"], free_space_target(document["data_gib"] * 1024**3)
        if floor >= target:
            raise ValueError("owner worker %s: the cluster's free-space floor (%d bytes) is not below the free-space target "
                             "of its %d GiB data filesystem (%d bytes: a quarter, at most 60 GiB); the owner must make a "
                             "new request with a smaller --min-free-bytes" % (name, floor, document["data_gib"], target))
    record = dict(request=document, overlay_ipv4=overlay, state="approved", installed_revision=0)
    # The merged inventory checks names, identities and addresses before anything is recorded.
    validate_inventory(dict(inventory, **{name: owner_node(record, head)}))
    records[name] = record
    save_records(ops.state, records)
    return dict(name=name, state="approved", overlay_ipv4=overlay)


def remove(ops, name):
    """Remove a registration, with its certificate. A drained `apply --full` then revokes it on the managed hosts;
    the owner is not contacted."""
    records = read_records(ops.state)
    if name not in records:
        raise ValueError("no owner-managed worker " + name)
    del records[name]
    save_records(ops.state, records)
    return dict(name=name, removed=True, next="run a drained apply --full to revoke its peer")


def public_release(release):
    """The allowlisted runtime record of an invitation; the owner's host downloads the archive itself."""
    pinned = {key: value for key, value in release.items() if key in RELEASE_FIELDS}
    if RELEASE_REQUIRED - set(pinned):
        raise ValueError("owner-managed workers need a release with public runtime archives: archive_url, archive_sha256, "
                         "archive_bytes, rootfs_url, rootfs_sha256 and rootfs_bytes")
    return pinned


def next_generation(state):
    """A new invitation generation for the whole cluster; it never repeats, also after a removal."""
    path = Path(state) / GENERATIONS
    current = json.loads(path.read_text()).get("generation", 0) if path.exists() else 0
    if type(current) is not int or current < 0:
        raise ValueError("invalid invitation generation record")
    servicetls.atomic_write(path, (json.dumps(dict(generation=current + 1)) + "\n").encode())
    return current + 1


def current_inputs(ops, release):
    """The cluster inputs of a worker's installation: the native outbox flag and the publisher policy.

    They come from the cluster directory, whose service inputs must be the installed ones.
    """
    import cache_service_config
    from cluster_install import native_catalog, require_applied
    require_applied(ops)
    # Every host of a native cache cluster has a cache outbox.
    _, catalog = native_catalog(ops, ops.controller_policy(), release["toolchains"])
    return bool(catalog), cache_service_config.operator_policy(ops.cache_service())


def export(ops, name, output, tools_manifest):
    """Write the invitation of one worker: the pinned release, the public peers and the trust of its host service."""
    from cluster_install import CONFIGURED, PUBLIC_KEYS, deployed_release, host_trust, load_certificates, load_json, published_runtime
    state = ops.state
    records = read_records(state)
    if name not in records:
        raise ValueError("no owner-managed worker " + name)
    record = records[name]
    if record["state"] == "approved":
        raise ValueError("run apply first: the managed hosts do not have the peer of " + name + " yet")
    inventory = ops.inventory()
    configured = load_json(state / CONFIGURED, {})
    keys = load_json(state / PUBLIC_KEYS, {})
    roster = load_roster(state)
    if (set(configured) != set(inventory) or keys.get(name) != record["request"]["wireguard_public_key"]
            or set(roster["members"]) != set(configured)):
        raise ValueError("the inventory changed since the last installation; run apply first")
    release = deployed_release(state)
    if release is None:
        raise ValueError("no deployed release")
    manifest_bytes = Path(tools_manifest).read_bytes()
    if len(manifest_bytes) > 1024 * 1024:
        raise ValueError("tools release manifest is too large")
    manifest = json.loads(manifest_bytes)
    if not isinstance(manifest, dict) or manifest.get("runtime") != published_runtime(release) or not isinstance(manifest.get("version"), str):
        raise ValueError("the operator's tools release does not match the deployed runtime")
    issued = topology_sign.load(state)
    if not issued or issued["roster"] != roster:
        raise ValueError("no deployed topology for this roster; complete the deployment before exporting")
    node = inventory[name]
    outbox, publisher = current_inputs(ops, release)
    host, policy = invitation_host(node, outbox, publisher)
    certificates = load_certificates(state)
    # The callers of the worker's host service: the control services and the heads. The worker's own
    # certificate has the role admin.
    trust = host_trust(name, inventory, certificates)
    peers = [dict(name=peer, public_key=keys[peer], overlay_ipv4=configured[peer]["overlay_ipv4"],
                  endpoint_ipv4=configured[peer]["public_ipv4"]) for peer in sorted(configured) if peer != name]
    invitation = dict(version=1, kind=INVITATION_KIND, name=name, instance_id=node["instance_id"],
                      wireguard_public_key=record["request"]["wireguard_public_key"],
                      tools=dict(version=manifest["version"], manifest_sha256=hashlib.sha256(manifest_bytes).hexdigest()),
                      release=public_release(release), host=host, peers=peers, peer_revision=roster["revision"],
                      generation=1, trust=trust, topology=topology_sign.bootstrap(issued, name, keys[name]))
    if policy is not None:
        invitation["publisher"] = policy
    validate_invitation(invitation)
    invitation["generation"] = next_generation(state)
    data = (json.dumps(invitation, indent=2, sort_keys=True) + "\n").encode()
    if len(data) > MAX_DOCUMENT:
        raise ValueError("invitation exceeds its size bound")
    servicetls.atomic_write(Path(output), data)
    digest = hashlib.sha256(data).hexdigest()
    record["invitation"] = dict(sha256=digest, generation=invitation["generation"], peer_revision=roster["revision"],
                                compatibility=compatibility(host, policy))
    save_records(state, records)
    return dict(name=name, sha256=digest, generation=invitation["generation"], peer_revision=roster["revision"],
                output=str(output))


# Invitation (shared by the operator and the owner's installer)


def validate_invitation(invitation):
    """Check every field of an invitation. Unknown fields are refused, never ignored."""
    import runtime_fetch
    exact_fields(invitation, INVITATION_FIELDS, INVITATION_OPTIONAL, "invitation")
    if type(invitation["version"]) is not int or invitation["version"] != 1 or invitation["kind"] != INVITATION_KIND:
        raise ValueError("invitation: unsupported version or kind")
    name = worker_name(invitation["name"])
    if not is_instance_id(invitation["instance_id"]):
        raise ValueError("invitation: invalid instance_id")
    own_key = wireguard_key(invitation["wireguard_public_key"])
    if "topology" in invitation:
        pin = invitation["topology"]
        exact_fields(pin, {"name", "key", "public", "audience", "revision", "sha256"}, set(), "topology pin")
        if (pin["name"] != name or pin["key"] != own_key or pin["audience"] != "public"
                or pin["revision"] != invitation["peer_revision"] or not HEX64.fullmatch(pin["sha256"])
                or not re.fullmatch(r"-----BEGIN PUBLIC KEY-----\n[A-Za-z0-9+/=\n]+-----END PUBLIC KEY-----\n", pin["public"])):
            raise ValueError("invalid topology pin")
    tools = invitation["tools"]
    exact_fields(tools, {"version", "manifest_sha256"}, set(), "invitation tools")
    if (not isinstance(tools["version"], str) or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}", tools["version"])
            or not isinstance(tools["manifest_sha256"], str) or not HEX64.fullmatch(tools["manifest_sha256"])):
        raise ValueError("invitation: invalid tools release pin")
    release = invitation["release"]
    exact_fields(release, RELEASE_FIELDS, {"archive_file", "cuenca_revision"}, "invitation release")
    if (not isinstance(release["image"], str) or not re.fullmatch(r"sha256:[a-f0-9]{64}", release["image"])
            or release["architecture"] not in ("amd64", "arm64")
            or any(not isinstance(release[field], str) or not HEX64.fullmatch(release[field]) for field in ("archive_sha256", "rootfs_sha256"))
            or any(type(release[field]) is not int or not 0 < release[field] <= runtime_fetch.MAX_ARCHIVE
                   for field in ("archive_bytes", "rootfs_bytes"))
            or release.get("archive_file", "runtime.tar") not in ("runtime.tar", "runtime.tar.gz")):
        raise ValueError("invitation: invalid release pins")
    import toolchain_fetch
    table, _ = toolchain_fetch.select(release["toolchain_set"], release["architecture"])
    if table != release["toolchains"]:
        raise ValueError("invitation toolchain table differs")
    runtime_fetch.check_url(release["archive_url"])
    runtime_fetch.check_url(release["rootfs_url"])
    host = invitation["host"]
    exact_fields(host, HOST_FIELDS, HOST_OPTIONAL, "invitation host")
    if (host["role"] != "worker" or host["instance_id"] != invitation["instance_id"]
            or host["max_running_attempts"] != 0 or host["attempt_head_worker_slots"] != 0):
        raise ValueError("invitation: the host must be a worker that runs no attempts")
    unicast_ipv4(host["public_ipv4"], "public_ipv4")
    overlay = str(ipaddress.IPv4Address(host["overlay_ipv4"]))
    for field in ("cpus", "memory_mb", "slots", "data_gib", "max_workers"):
        positive(host, field)
    if host["slots"] > host["cpus"]:
        raise ValueError("invitation: invalid host capacity")
    settings(host)
    worker_input_cache(host)
    if host["native_lake_cache"] is not False or type(host["native_cache_outbox"]) is not bool:
        raise ValueError("invitation: invalid native cache flags")
    publisher = invitation.get("publisher")
    if host.get("native_cache_publisher", False) != (publisher is not None):
        raise ValueError("invitation: publisher flag and policy differ")
    if publisher is not None:
        from publisher_config import validate_host_config
        validate_host_config(publisher)
        if publisher.get("instance_id") != invitation["instance_id"]:
            raise ValueError("invitation: publisher policy belongs to another host or environment")
    # Even a worker with no other build peers needs the control node.
    peers = invitation["peers"]
    if not isinstance(peers, list) or not peers:
        raise ValueError("invitation: peers must list at least one machine")
    names, overlays = {name}, {overlay}
    for peer in peers:
        exact_fields(peer, PEER_FIELDS, set(), "invitation peer")
        worker_name(peer["name"])
        wireguard_key(peer["public_key"])
        unicast_ipv4(peer["endpoint_ipv4"], "endpoint_ipv4")
        if str(ipaddress.IPv4Address(peer["overlay_ipv4"])) != peer["overlay_ipv4"]:
            raise ValueError("invitation: peer overlay address must be canonical")
        if peer["name"] in names or peer["overlay_ipv4"] in overlays:
            raise ValueError("invitation: duplicate peer")
        names.add(peer["name"])
        overlays.add(peer["overlay_ipv4"])
    if own_key in {peer["public_key"] for peer in peers}:
        raise ValueError("invitation: a peer has this worker's key")
    if not counter(invitation["peer_revision"]) or not counter(invitation["generation"]):
        raise ValueError("invitation: invalid peer revision or generation")
    try:
        trust = servicetls.check_trust(invitation["trust"])
    except ValueError as error:
        raise ValueError("invitation trust: " + str(error)) from None
    if [entry["role"] for entry in trust].count("admin") != 1:
        raise ValueError("invitation trust: the role admin must have exactly one certificate, the worker's own")
    return invitation


def own_certificate(invitation):
    """The worker's own certificate in a valid invitation: the one with the role admin."""
    return next(entry["certificate"] for entry in invitation["trust"] if entry["role"] == "admin")


# Activation


# Runs on the head as root. It reads the worker's address and certificate from standard input. It
# calls the worker's host service with the head's own identity, which has the role head there. The
# program defines servicetls from its source (servicetls.embedded), as cluster_install.idle_check does.
ACTIVATION_PROBE = servicetls.embedded("servicetls") + r'''import errno, json, subprocess, sys, time
request = json.loads(sys.stdin.read())
wireguard = None
lines = subprocess.run(['wg', 'show', 'cuenca', 'dump'], capture_output=True, text=True, check=True).stdout.splitlines()
for line in lines[1:]:
    fields = line.split('\t')
    if len(fields) >= 5 and fields[0] == request['public_key']:
        stamp = int(fields[4]) if fields[4].isdigit() else 0
        wireguard = dict(allowed_ips=fields[3], handshake_age=int(time.time()) - stamp if stamp else None)
receipt = dict(wireguard=wireguard)
if wireguard is not None:
    try:
        status = servicetls.call('https://%s:8090/v1/status' % request['overlay_ipv4'], identity=servicetls.identity(servicetls.HOST_IDENTITY),
                                 receiver=request['certificate'], service='host', timeout=20)
    except OSError as error:
        if isinstance(error, (TimeoutError, ConnectionError)) or error.errno in (errno.ENETUNREACH, errno.EHOSTUNREACH):
            sys.exit(75)
        raise
    receipt['status'] = {key: status.get(key) for key in ('info', 'max_running_attempts', 'head_worker_slots', 'max_slots', 'max_workers', 'min_free_bytes')}
print(json.dumps(receipt))
'''


def check_probe(receipt, node, invitation):
    """The head's evidence: WireGuard peer and handshake, worker-only capacity, installed invitation.

    The host service of the worker answered over mutual TLS with the recorded certificate: the
    machine has the registered key. Its status reports the invitation that its owner installed
    completely; that must be the last exported invitation (`invitation`, the record). The worker's
    host API, software, revision and toolchains are the controller's check: it takes a worker only
    with the pinned software, and a head only with its own revision and the toolchain.
    """
    wireguard = receipt.get("wireguard")
    if not isinstance(wireguard, dict) or wireguard.get("allowed_ips") != node["overlay_ipv4"] + "/32":
        raise ValueError("the head has no WireGuard peer with the registered key and overlay address")
    age = wireguard.get("handshake_age")
    if type(age) is not int or not 0 <= age <= HANDSHAKE_SECONDS:
        raise ValueError("the head has no recent WireGuard handshake with the worker")
    status = receipt.get("status") or {}
    if status.get("max_running_attempts") != 0 or status.get("head_worker_slots") not in (None, 0):
        raise ValueError("the worker is not worker-only")
    if (status.get("max_slots"), status.get("max_workers"), status.get("min_free_bytes")) != (
            node["slots"], node["max_workers"], node["min_free_bytes"]):
        raise ValueError("the worker's capacity differs from the registration")
    reported = (status.get("info") or {}).get("invitation")
    if reported is None:
        raise ValueError("the worker reports no complete installation of an invitation; the owner must install the last exported invitation")
    expected = {field: invitation[field] for field in REPORT_FIELDS}
    if reported != expected:
        found = reported if isinstance(reported, dict) else {}
        raise ValueError("the worker installed another invitation (generation %s, peer revision %s) than the last exported one "
                         "(generation %d, peer revision %d); the owner must install the last exported invitation"
                         % (found.get("generation"), found.get("peer_revision"), expected["generation"], expected["peer_revision"]))
    return reported["peer_revision"]


def activate(ops, name, release_dir, apply):
    """Check the worker's installation from a head, enroll the publisher, then admit with an additive apply.

    The head reads the installed invitation from the worker's host service (ACTIVATION_PROBE). The
    same command admits a new worker and records the installation of a new invitation after a change
    of peers. The order makes publication ready before scheduling. A failure before the publisher
    enrollment leaves the worker out of service; run this command again. A failure after it
    keeps a published activation that the next `apply` admits. The head has no role for the cache
    outbox: the cache service's outbox polls show the publisher's readiness after the admission.
    """
    from cluster_install import PENDING, check_observer_secret, deployed_release, load_json, load_release, runtime_record
    state = ops.state
    records = read_records(state)
    if name not in records:
        raise ValueError("no owner-managed worker " + name)
    record = records[name]
    if record["state"] == "approved" or "invitation" not in record:
        raise ValueError("run apply and export an invitation first")
    # The invitation holds the runtime record; the control artifact is not the worker's.
    ops.deployment.check_release(release_dir)
    release = runtime_record(load_release(release_dir, ops.deployment)[0])
    if deployed_release(state) != release:
        raise ValueError("the release differs from the deployed release")
    inventory = ops.inventory()
    node = inventory[name]
    outbox, policy = current_inputs(ops, release)
    # The admission ends with an observer refresh.
    check_observer_secret(ops)
    key = compatibility(*invitation_host(node, outbox, policy))
    if record["invitation"]["compatibility"] != key:
        raise ValueError("the cluster configuration changed after this invitation; export a new invitation for the owner")
    publisher = policy is not None
    request = dict(public_key=record["request"]["wireguard_public_key"], overlay_ipv4=node["overlay_ipv4"],
                   certificate=record["request"]["certificate"])
    # The probe uses a build head's WireGuard peer and identity; the worker's host service gives a head
    # the role head. A control node has no host service.
    roster = load_roster(state)
    invited = record["invitation"]["peer_revision"]
    heads = sorted(other for other, entry in inventory.items() if is_head(entry)
                   and other in roster["introduced"] and roster["introduced"][other] <= invited)
    if not heads:
        raise ValueError("no build head can check " + name + "; export a new invitation for the owner")
    for head in heads:
        print("Check from the build head", head, name, flush=True)
        try:
            result = ops.ssh(inventory[head], ["python3", "-c", ACTIVATION_PROBE], input=json.dumps(request),
                             capture_output=True, text=True, timeout=180)
            break
        except (subprocess.TimeoutExpired, subprocess.CalledProcessError) as exc:
            if head == heads[-1] or getattr(exc, "returncode", 255) not in (75, 255):
                raise
    revision = check_probe(json.loads(result.stdout), node, record["invitation"])
    serving, installed = effective(record)
    if not serving:
        if revision < roster.get("replaced", 0) or revision > roster["revision"]:
            raise ValueError("the peers changed after this invitation; export a new invitation for the owner")
    elif revision < installed:
        raise ValueError("the installed invitation is older than the admitted one")
    target = dict(revision=revision, published=True, compatibility=key)
    previous = record.get("activation")
    if previous != target:
        # A failed apply may already have admitted the published activation.
        # Preserve it while a new publisher enrollment is attempted.
        if not previous or not previous["published"]:
            record["activation"] = dict(target, published=not publisher)
            save_records(state, records)
        if publisher:
            import publisher_fleet
            prospective = dict(records, **{name: dict(record, activation=target)})
            print("Enroll the publisher before admission:", name, flush=True)
            enrolled = publisher_fleet.reconcile_configured(ops, nodes=service_view(inventory, state, prospective),
                                                            unavailable=load_json(state / PENDING, []))
            if not enrolled.get("configured"):
                raise ValueError("the cache service is not initialized; run services cache first")
        record["activation"] = target
        save_records(state, records)
    print("Admit:", name, "peer revision", revision, flush=True)
    try:
        applied = apply()
    except Exception:
        print("The publisher has the worker, but the admission is not confirmed; run apply again.", flush=True)
        raise
    record = read_records(state)[name]
    return dict(name=name, state=record["state"], installed_revision=record.get("installed_revision", 0),
                apply=applied)
