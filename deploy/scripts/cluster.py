#!/usr/bin/env python3
"""Install, check and inspect a Cuenca cluster on existing Linux hosts.

A cluster directory of the operator's deployment repository describes the
cluster (deployment.py): the inventory (cluster.json) with node names, roles,
installation UUIDs, addresses, pinned SSH host keys and capacity, and the
service inputs beside it. The operator provisions the hosts. The installer
pins each Ed25519 host key and uses SSH as root or a sudo account.
It requires no provider credentials.

  cluster.py --deployment DIR release [--output RELEASE_DIR]
  cluster.py --deployment DIR check --release RELEASE_DIR [--offline]
  cluster.py --deployment DIR [--secrets DIR] apply RELEASE_DIR
  cluster.py --deployment DIR --secrets DIR services cache|intake-tunnel|observer
  cluster.py --deployment DIR status
  cluster.py --deployment DIR inventory
  cluster.py --deployment DIR drain|undrain NAME
  cluster.py --deployment DIR remove NAME RELEASE_DIR
  cluster.py --deployment DIR owner approve|export|activate|list|remove ...

Roles: exactly one `control` node runs the request controller and the cache
service and runs no build. A `worker` with `max_running_attempts` above
zero and a `preparation` block is a build head: it takes build attempts and coordinates
their compilation. Every other `worker`, managed or donated, compiles only and
has no access to the host services of other machines.

Owner-managed workers are not in the inventory file. `owner approve` records an
owner's public request in the private state; the operator never connects to that
machine. See owner_workers.py and docs/operators/workers.md.

`apply` reads every input from the cluster directory. The directory must be
committed in a Git work tree (or --allow-dirty), and its release.json must pin the
release directory. The first `apply` installs every node. A repeated `apply` with
the same release, service inputs and unchanged nodes installs only new nodes and
gives the existing build machines their new peers; their services keep running. An
existing worker that does not answer stays a member and receives its peers from
the controller when it returns. A changed release, changed service inputs, or
changed nodes need `apply --full`, which reinstalls every node; every node must
be idle. `remove` removes a drained node that left the inventory; `apply --full`
also removes the peers and certificates of nodes that left. deployed.json in the
state directory records the commit.

`release` writes the release directory of the pin in release.json and prints its
path. A state that an earlier release wrote takes only `check` and `apply --full`.
"""
import argparse
import ipaddress
import json
import os
import re
from pathlib import Path
import shlex
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
for _path in (ROOT / "scripts", ROOT / "host"):
    if str(_path) not in sys.path:
        sys.path.insert(0, str(_path))

import cluster_install  # noqa: E402
from cluster_install import CONFIGURED, PENDING, NAME, Operations, load_json, validate_inventory  # noqa: E402
from contracts import settings, worker_input_cache  # noqa: E402
from deployment import Deployment, Secrets, exact  # noqa: E402
import owner_workers  # noqa: E402
from transfers import file_lock  # noqa: E402

INVENTORY_VERSION = 1
CLUSTER_FIELDS = {"version", "name", "operator_cidrs", "execution", "nodes"}
EXECUTION_FIELDS = {"min_free_bytes"}
# Every node states every setting. The optional fields override a cluster value (operator_cidrs,
# min_free_bytes), turn a feature on (a block, the private network), or default to the machine's
# budget (attempt_memory_mb).
CONTROL_REQUIRED_FIELDS = {"role", "instance_id", "public_ipv4", "overlay_ipv4", "ssh_host_key", "ssh_port"}
CONTROL_OPTIONAL_FIELDS = {"ssh_user", "private_ipv4", "private_network", "operator_cidrs"}
REQUIRED_NODE_FIELDS = CONTROL_REQUIRED_FIELDS | {"cpus", "memory_mb", "slots", "data_gib", "max_workers",
                                                  "max_running_attempts", "attempt_head_worker_slots"}
OPTIONAL_NODE_FIELDS = CONTROL_OPTIONAL_FIELDS | {"attempt_memory_mb", "worker_input_cache",
                                                  "min_free_bytes", "preparation"}
PREPARATION_FIELDS = ("max_preparations",)


def positive(node, field, name):
    if type(node.get(field)) is not int or node[field] < 1:
        raise ValueError(f"{name}: {field} must be a positive integer")


def normalize(document):
    """The normalized inventory of a static cluster file: node name to flat host configuration."""
    if not isinstance(document, dict) or set(document) - CLUSTER_FIELDS:
        raise ValueError("cluster inventory: unknown top-level field")
    exact(document, CLUSTER_FIELDS, "cluster inventory")
    if document.get("version") != INVENTORY_VERSION:
        raise ValueError("cluster inventory: version must be %d" % INVENTORY_VERSION)
    if not isinstance(document.get("name"), str) or not NAME.fullmatch(document["name"]):
        raise ValueError("cluster inventory: name must be lowercase letters, digits and hyphens")
    execution = document["execution"]
    if not isinstance(execution, dict) or set(execution) - EXECUTION_FIELDS:
        raise ValueError("cluster inventory: unknown execution field")
    exact(execution, EXECUTION_FIELDS, "cluster inventory: execution")
    operators = document.get("operator_cidrs")
    if not isinstance(operators, list) or not operators:
        raise ValueError("cluster inventory: operator_cidrs must list the operator's SSH source networks")
    nodes = document.get("nodes")
    if not isinstance(nodes, dict) or not nodes:
        raise ValueError("cluster inventory: nodes must be an object of named hosts")
    inventory = {}
    for name, entry in nodes.items():
        if not isinstance(entry, dict):
            raise ValueError(f"{name}: node must be an object")
        control = entry.get("role") == "control"
        required, optional = (CONTROL_REQUIRED_FIELDS, CONTROL_OPTIONAL_FIELDS) if control else (REQUIRED_NODE_FIELDS, OPTIONAL_NODE_FIELDS)
        missing = required - set(entry)
        unknown = set(entry) - required - optional
        if missing or unknown:
            raise ValueError(f"{name}: " + "; ".join(filter(None, (
                missing and "missing " + ", ".join(sorted(missing)),
                unknown and "unknown " + ", ".join(sorted(unknown))))))
        user = entry.get("ssh_user", "root")
        if not isinstance(user, str) or not re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_.-]*", user):
            raise ValueError(f"{name}: invalid ssh_user")
        if control:
            node = dict(execution, operator_cidrs=operators)
            node.update(entry)
            node.update(settings(node))
        else:
            for field in ("cpus", "memory_mb", "slots", "data_gib"):
                positive(entry, field, name)
            if entry["slots"] > entry["cpus"]:
                raise ValueError(f"{name}: slots must be within the CPU budget")
            if "preparation" in entry:
                exact(entry["preparation"], PREPARATION_FIELDS, f"{name}: preparation")
            node = dict(execution, operator_cidrs=operators)
            node.update(entry)
            positive(node, "max_workers", name)
            try:
                node.update(settings(node))
            except ValueError as error:
                raise ValueError(f"{name}: {error}") from None
            worker_input_cache(node)
        address = ipaddress.IPv4Address(node["public_ipv4"])
        if address.is_unspecified or address.is_loopback or address.is_multicast:
            raise ValueError(f"{name}: public_ipv4 must be a reachable unicast address")
        inventory[name] = node
    return validate_inventory(inventory)


def known_hosts(inventory):
    lines = []
    for name, node in sorted(inventory.items()):
        if owner_workers.owner_managed(node):
            continue
        port = node.get("ssh_port", 22)
        host = node["public_ipv4"] if port == 22 else "[%s]:%d" % (node["public_ipv4"], port)
        lines.append(host + " " + node["ssh_host_key"])
    return "\n".join(lines) + "\n"


class StaticCluster(Operations):
    """A cluster of existing hosts from a cluster directory. It has no provider hooks."""

    def __init__(self, deployment, state_root=None, identity=None, secrets=None, allow_dirty=False):
        self.deployment = Deployment(deployment, allow_dirty)
        self.secrets = Secrets(secrets)
        document = self.read()
        if not isinstance(document, dict) or not isinstance(document.get("name"), str) or not NAME.fullmatch(document["name"]):
            raise ValueError("cluster inventory: name must be lowercase letters, digits and hyphens")
        root = Path(state_root or os.environ.get("CUENCA_STATE_ROOT", "~/.local/state/cuenca")).expanduser().resolve()
        self.state = root / document["name"]
        self.state.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.state.chmod(0o700)
        self.env = dict(os.environ)
        self.identity = identity or self.env.get("CUENCA_SSH_IDENTITY")

    def read(self):
        return self.deployment.cluster()

    def inventory(self):
        # Owner-managed workers come from their registration records in the private state.
        inventory = validate_inventory(owner_workers.merge_inventory(normalize(self.read()), self.state))
        # The pins come only from the inventory: a host key that changes needs an inventory change.
        path = self.state / "known_hosts"
        fd, name = tempfile.mkstemp(prefix=".known_hosts-", dir=self.state)
        temporary = Path(name)
        try:
            with os.fdopen(fd, "w") as stream:
                stream.write(known_hosts(inventory))
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)
        return inventory

    def ssh(self, node, args, **kwargs):
        owner_workers.refuse_ssh(node)
        options = ["-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15",
                   "-o", "ServerAliveCountMax=3", "-o", "StrictHostKeyChecking=yes",
                   "-o", "GlobalKnownHostsFile=/dev/null", "-o", "HostKeyAlgorithms=ssh-ed25519",
                   "-o", "UserKnownHostsFile=" + str(self.state / "known_hosts"),
                   "-p", str(node["ssh_port"])]
        if self.identity:
            options = ["-i", self.identity, "-o", "IdentitiesOnly=yes"] + options
        user = node.get("ssh_user", "root")
        command = shlex.join([str(a) for a in args])
        if user != "root":
            # Expand the session tuple in the login shell before sudo filters the environment.
            command = 'sudo -n -- env SSH_CONNECTION="$SSH_CONNECTION" ' + command
        return cluster_install.run(["ssh", "-T", *options, user + "@" + node["public_ipv4"], command], **kwargs)


def apply_mode(cluster, release_dir, full=False):
    """Choose a complete installation or peer growth; refuse an implicit reinstallation of live nodes."""
    configured = load_json(cluster.state / CONFIGURED)
    if full or not configured:
        return False
    release = cluster_install.load_release(release_dir, cluster.deployment)[0]
    inventory = cluster.inventory()
    changed = sorted(name for name, node in configured.items()
                     if cluster_install.unchanged(inventory.get(name)) != cluster_install.unchanged(node))
    if cluster_install.deployed_release(cluster.state) != cluster_install.runtime_record(release):
        raise ValueError("the release differs from the deployed release; drain the cluster and run apply --full")
    if cluster_install.applied_inputs(cluster.state) != cluster.deployment.inputs_identity():
        raise ValueError("service inputs changed since the last installation; drain the cluster and run apply --full")
    if changed:
        raise ValueError("configured nodes changed or left the inventory (" + ", ".join(changed)
                         + "); drain the cluster and run apply --full")
    return True


def apply(cluster, release_dir, full=False, transfer_seconds=1800, strict=False):
    # Refuse an uncommitted directory, another release and invalid inputs before any host is contacted.
    cluster.deployment.revision()
    cluster.deployment.check_release(release_dir)
    release = cluster_install.load_release(release_dir, cluster.deployment)[0]
    cluster_install.service_inputs(cluster, cluster.inventory(), release)
    grow = apply_mode(cluster, release_dir, full)
    print("Mode:", "add nodes and update peers" if grow else "install every node", flush=True)
    return cluster_install.reconcile(cluster, release_dir, transfer_seconds, grow=grow,
                                     allow_unavailable=grow and not strict)


def services_command(cluster, args):
    import services
    if args.service == "list":
        return services.installed(cluster)
    if args.service == "cache":
        return services.cache(cluster, args.receipt)
    if args.service == "intake-tunnel":
        return services.intake_tunnel(cluster, args.binary, args.receipt)
    if args.service == "observer":
        return services.observer(cluster, args.receipt)
    raise ValueError("unknown service")


def parser():
    parser = argparse.ArgumentParser(prog="cuenca cluster", description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--deployment", required=True, help="the cluster directory of the deployment repository")
    parser.add_argument("--secrets", help="private secrets directory (default $CUENCA_SECRETS)")
    parser.add_argument("--state-root", help="private operator state root (default $CUENCA_STATE_ROOT or ~/.local/state/cuenca)")
    parser.add_argument("--identity", help="SSH private key file (default $CUENCA_SSH_IDENTITY or the SSH configuration)")
    parser.add_argument("--allow-dirty", action="store_true",
                        help="install from a cluster directory with uncommitted changes or outside a Git work tree")
    sub = parser.add_subparsers(dest="action", required=True)
    p = sub.add_parser("release", help="write the release directory that release.json pins and print its path")
    p.add_argument("--output", help="the release directory (default ~/.cache/cuenca/releases/MANIFEST_SHA256)")
    p = sub.add_parser("check", help="validate the cluster directory and the release, then check every host without changes")
    p.add_argument("--release", required=True, help="the pinned release directory (the release command writes it)")
    p.add_argument("--offline", action="store_true", help="validate local files only; contact no host")
    p = sub.add_parser("apply", help="prepare, install and reconcile every node")
    p.add_argument("release", help="the pinned release directory (the release command writes it; "
                   "add the runtime archive when the release has no archive_url)")
    p.add_argument("--full", action="store_true", help="reinstall every node; every node must be idle")
    p.add_argument("--strict", action="store_true", help="fail when an existing worker does not answer")
    p.add_argument("--transfer-seconds", type=int, default=1800)
    sub.add_parser("status", help="show services, host readiness, controller membership and certificates that expire within a year")
    sub.add_parser("inventory", help="print the normalized inventory")
    p = sub.add_parser("drain", help="give a build machine no new work; its running work continues")
    p.add_argument("name")
    p.add_argument("--wait", action="store_true", help="return when the controller reports the machine empty")
    p.add_argument("--seconds", type=int, default=7200, help="the longest wait")
    p = sub.add_parser("undrain", help="give a drained machine new work again")
    p.add_argument("name")
    p = sub.add_parser("remove", help="remove a drained, empty machine that left the inventory; "
                       "build machines restart nothing, the control node restarts its services")
    p.add_argument("name")
    p.add_argument("release", help="the deployed release directory")
    p.add_argument("--transfer-seconds", type=int, default=1800)
    owner = sub.add_parser("owner", help="owner-managed workers that their owners install; no operator SSH")
    actions = owner.add_subparsers(dest="owner_action", required=True)
    p = actions.add_parser("approve", help="record an owner's public request; the next apply prepares the network")
    p.add_argument("request", help="the owner's public request (JSON from `cuenca worker request`)")
    p.add_argument("--overlay-ipv4", help="overlay address (default: the first free address from .100 in the control node's /24)")
    p = actions.add_parser("export", help="write the invitation of a pending or active worker")
    p.add_argument("name")
    p.add_argument("--output", required=True, help="invitation file for the owner (mode 0600); it holds no secret")
    p.add_argument("--tools-manifest", default=str(ROOT.parent / "release.json"),
                   help="the verified tools release manifest (default: the release.json of these tools)")
    p = actions.add_parser("activate", help="check the worker's installed invitation from a build head, then admit it with an additive apply")
    p.add_argument("name")
    p.add_argument("release", help="the pinned release directory")
    actions.add_parser("list", help="show registrations, peer revisions and pending owner updates")
    p = actions.add_parser("remove", help="remove a registration; then run a drained apply --full")
    p.add_argument("name")
    services = sub.add_parser("services", help="install control services on the control node from the cluster directory")
    kinds = services.add_subparsers(dest="service", required=True)
    kinds.add_parser("list", help="print the recorded service receipts")
    kinds.add_parser("cache", help="cache service: publication, private read gateway and client exports; "
                     "sends the store credentials when a secrets directory is given")
    p = kinds.add_parser("intake-tunnel", help="optional pinned Cloudflare connector for the controller's public API "
                         "(intake.json, tunnel-credentials.json)")
    p.add_argument("--binary", required=True, help="pinned cloudflared Linux binary of the release's architecture")
    kinds.add_parser("observer", help="read-only observer API for an independent dashboard (observer.json, observer-token)")
    for name, kind in kinds.choices.items():
        if name != "list":
            kind.add_argument("--receipt", help="also write the receipt to this file")
    return parser


def main(argv=None):
    args = parser().parse_args(argv)
    os.umask(0o077)
    if args.action == "release":
        print(Deployment(args.deployment).release_directory(args.output))
        return
    cluster = StaticCluster(args.deployment, args.state_root, args.identity, args.secrets, args.allow_dirty)
    if args.action != "check" and not (args.action == "apply" and args.full):
        # Refuse a state that an earlier release wrote (cluster_install.EARLIER).
        cluster_install.deployed(cluster.state)
    if args.action == "inventory":
        print(json.dumps(cluster.inventory(), indent=2, sort_keys=True))
    elif args.action == "check":
        print(json.dumps(cluster_install.check(cluster, args.release, remote=not args.offline), indent=2, sort_keys=True))
    elif args.action == "status":
        cluster.status(skip=set(load_json(cluster.state / PENDING, [])))
    elif args.action == "apply":
        with file_lock(cluster.state / "operator.lock"):
            result = apply(cluster, args.release, args.full, args.transfer_seconds, args.strict)
        print(json.dumps(result, indent=2, sort_keys=True))
    elif args.action == "services":
        with file_lock(cluster.state / "operator.lock"):
            print(json.dumps(services_command(cluster, args), indent=2, sort_keys=True))
    elif args.action in ("drain", "undrain", "remove"):
        import membership
        with file_lock(cluster.state / "operator.lock"):
            if args.action == "drain":
                result = membership.drain(cluster, args.name)
            elif args.action == "undrain":
                result = membership.undrain(cluster, args.name)
            else:
                result = membership.remove(cluster, args.name, args.release, args.transfer_seconds)
        if args.action == "drain" and args.wait:
            # The wait only reads the controller's status, so other operator commands may run meanwhile.
            result = membership.wait_empty(cluster, args.name, args.seconds)
        print(json.dumps(result, indent=2, sort_keys=True))
    elif args.action == "owner":
        if args.owner_action == "list":
            print(json.dumps(owner_workers.report(cluster), indent=2, sort_keys=True))
            return
        with file_lock(cluster.state / "operator.lock"):
            print(json.dumps(owner_command(cluster, args), indent=2, sort_keys=True))


def owner_command(cluster, args):
    if args.owner_action == "approve":
        return owner_workers.approve(cluster, args.request, args.overlay_ipv4)
    if args.owner_action == "export":
        return owner_workers.export(cluster, args.name, args.output, args.tools_manifest)
    if args.owner_action == "activate":
        return owner_workers.activate(cluster, args.name, args.release, lambda: apply(cluster, args.release))
    if args.owner_action == "remove":
        return owner_workers.remove(cluster, args.name)
    raise ValueError("unknown owner action")


def entrypoint(argv=None):
    try:
        main(argv)
    except cluster_install.FAILURES as exc:
        sys.exit("cluster: " + cluster_install.describe(exc))


if __name__ == "__main__":
    entrypoint()
