"""Drain, undrain and remove build machines while the cluster runs.

A drained machine takes no new preparation, attempt or worker; its running work
continues (go/internal/controller SetDrain). The operator records the drained
machines in <state>/drained.json, so that every later apply keeps the marks. A
drain changes the running controller by a configuration reload (SIGHUP); the
command waits until the controller reports a new reload generation.

To remove a machine: drain it, wait until the controller reports it empty, take
it out of the inventory, then run `remove`. The controller removes it by a reload
and refuses a machine that is not draining or not empty. A peers-only update then
drops it on every build machine without a restart. The control node's installer
has no peers-only mode: it restarts the controller and the cache service for a
few seconds. `remove` runs again after a failure that followed the controller's
removal. The operator can then delete the server at the provider.
"""
import json
import sys
import time

import cluster_install
from cluster_install import CONFIGURED, CONTROL_CALLER, DRAINED, controller_document, control_name, drained, load_json, save
import control_install

RELOAD_SECONDS = 300

# The programs run as root on the control node, the machine of the request controller. They call the
# controller's private API with its own identity (role admin, cluster_install.CONTROL_CALLER).

# stdin: {"controller": <configuration>, "url": <private API>}. Only drain marks and removals may change.
RELOAD = CONTROL_CALLER + r'''import json, os, subprocess, tempfile, time
from pathlib import Path
request = json.loads(sys.stdin.read())
root = Path('/etc/cuenca-controller')
path = root / 'controller.json'
current_text = path.read_text()
current, new = json.loads(current_text), request['controller']
def outside(c): return {key: value for key, value in c.items() if key != 'machines'}
def machines(c): return {m['name']: dict(m, drain=None) for m in c['machines']}
if outside(current) != outside(new):
    sys.exit('the controller configuration differs beyond its machines; run apply')
old, after = machines(current), machines(new)
if set(after) - set(old) or any(old[name] != value for name, value in after.items()):
    sys.exit('a reload here only drains, undrains or removes machines; run apply to add or change one')
def status():
    return servicetls.call(request['url'] + '/v1/status', identity=CONTROLLER_IDENTITY, receiver=CONTROLLER_IDENTITY[1].read_text(),
                           service='controller', timeout=10)
before = status().get('reload')
if before is None:
    sys.exit('the running controller cannot report a reload; apply a release with the current controller first')
def put(text):
    fd, temp = tempfile.mkstemp(dir=root)
    with os.fdopen(fd, 'w') as stream:
        stream.write(text)
    os.chmod(temp, 0o640)
    os.chown(temp, 0, 10002)
    os.replace(temp, path)
put(json.dumps(new, indent=2) + '\n')
subprocess.run(['systemctl', 'kill', '--signal=HUP', 'cuenca-controller.service'], check=True, capture_output=True)
deadline = time.monotonic() + request.get('seconds', 300)
while time.monotonic() < deadline:
    time.sleep(1)
    try:
        view = status()
    except OSError:
        continue
    if view['reload']['generation'] <= before['generation']:
        continue
    if view['reload'].get('error'):
        # The controller refused the change: the file goes back, so that a restart keeps the running fleet.
        put(current_text)
        sys.exit('the controller refused the change: ' + view['reload']['error'])
    print(json.dumps(view))
    sys.exit(0)
# No answer: the controller may still apply the change, so the file stays.
sys.exit(3)
'''

# Prints the controller's private status (the machines with draining, work and empty).
STATUS = CONTROL_CALLER + r'''import json
print(json.dumps(servicetls.call(sys.argv[1] + '/v1/status', identity=CONTROLLER_IDENTITY,
                                 receiver=CONTROLLER_IDENTITY[1].read_text(), service='controller', timeout=30)))
'''


# The controller's private API, on the control node's loopback.
CONTROLLER_URL = control_install.PRIVATE_URL


def status(ops):
    inventory = ops.inventory()
    node = inventory[control_name(inventory)]
    return json.loads(ops.ssh(node, ["python3", "-c", STATUS, CONTROLLER_URL], capture_output=True, text=True, timeout=60).stdout)


def machine_view(view, name):
    for machine in view["machines"]:
        if machine["name"] == name:
            return machine
    return None


def reload(ops, names, removed=()):
    """Send the controller its configuration for the current service view and the drain marks `names`.

    `removed` names configured machines that left the inventory (remove).
    """
    from owner_workers import service_inventory
    release = cluster_install.deployed_release(ops.state)
    if release is None:
        raise ValueError("no deployed release; run apply first")
    # The configuration outside the machines must equal the running one.
    cluster_install.require_applied(ops, removed)
    service = service_inventory(ops)
    controller = controller_document(ops, ops.controller_policy(), service, release)
    for machine in controller["machines"]:
        machine.pop("drain", None)
    cluster_install.mark_drained(controller, names)
    node = service[control_name(service)]
    request = json.dumps(dict(controller=controller, url=CONTROLLER_URL, seconds=RELOAD_SECONDS))
    result = ops.ssh(node, ["python3", "-c", RELOAD], input=request, capture_output=True, text=True,
                     timeout=RELOAD_SECONDS + 60, check=False)
    if result.returncode == 3:
        raise ValueError("the controller did not confirm the reload in %d seconds; it may still apply it. "
                         "Check `cluster status`, then run the command again" % RELOAD_SECONDS)
    if result.returncode != 0:
        raise ValueError((result.stderr or "").strip() or "the reload failed")
    return json.loads(result.stdout)


def build_machines(ops):
    inventory = ops.inventory()
    return {name for name, node in inventory.items() if node["role"] != "control"}


def drain(ops, name):
    """Mark a machine as draining."""
    if name not in build_machines(ops):
        raise ValueError("drain names a build machine of the inventory: " + name)
    if machine_view(status(ops), name) is None:
        raise ValueError("the controller does not know %s; apply the inventory first" % name)
    names = sorted(set(drained(ops.state)) | {name})
    machine = machine_view(reload(ops, names), name)
    save(ops.state / DRAINED, names)
    return dict(machine=name, draining=True, empty=machine["empty"], work=machine["work"])


def wait_empty(ops, name, seconds=7200, interval=15):
    """Return when the controller reports the draining machine `name` empty."""
    deadline = time.monotonic() + seconds
    while True:
        machine = machine_view(status(ops), name)
        if machine is None or not machine["draining"]:
            raise ValueError("the controller does not report %s as draining" % name)
        if machine["empty"]:
            return dict(machine=name, draining=True, empty=True, work=machine["work"])
        if time.monotonic() >= deadline:
            raise ValueError("machine %s still has work: %s" % (name, json.dumps(machine["work"], sort_keys=True)))
        print("Waiting for", name, json.dumps(machine["work"], sort_keys=True), file=sys.stderr, flush=True)
        time.sleep(interval)


def undrain(ops, name):
    names = drained(ops.state)
    if name not in names:
        raise ValueError("machine %s does not drain" % name)
    names.remove(name)
    reload(ops, names)
    save(ops.state / DRAINED, names)
    return dict(machine=name, draining=False)


def remove(ops, name, release_dir, transfer_seconds=1800):
    """Remove a drained, empty machine that left the inventory: from the controller, then from every peer."""
    configured = load_json(ops.state / CONFIGURED, {})
    if name not in configured or name in ops.inventory():
        raise ValueError("take %s out of the inventory first; remove names a configured machine that left it" % name)
    if name not in drained(ops.state):
        raise ValueError("drain %s and wait until it is empty before its removal" % name)
    # The peer update ends with an observer refresh.
    cluster_install.check_observer_secret(ops)
    names = [other for other in drained(ops.state) if other != name]
    machine = machine_view(status(ops), name)
    # A machine that the controller no longer has left it in an earlier run; only the peers remain.
    if machine is not None:
        if not machine["draining"] or not machine["empty"]:
            raise ValueError("the controller does not report %s as draining and empty" % name)
        # The controller removes it first and checks again under its step lock.
        if machine_view(reload(ops, names, [name]), name) is not None:
            raise ValueError("the controller kept " + name)
    result = cluster_install.reconcile(ops, release_dir, transfer_seconds, grow=True, allow_unavailable=True, removed=[name])
    save(ops.state / DRAINED, names)
    return dict(result, removed=[name])
