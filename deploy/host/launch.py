#!/usr/bin/env python3
"""Start a native supervisor of the runtime in use, as the build user.

The units run this file from the runtime in use (native_executor.unit):

  host           the host service of the machine. It first installs a new
                 update pin (software.update); when the runtime moves, it
                 runs launch.py of the new runtime.
  attempt NAME   the build of one attempt that the host service accepted

The executors run by their paths below the runtime in use, which this
program resolves once as the build user.

The root steps of the units are in precheck.py, a root file of the deployment.
"""
import json
import os
from pathlib import Path
import shutil
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import publisher_config  # noqa: E402
import native_executor  # noqa: E402
import preparations  # noqa: E402
import servicetls  # noqa: E402
import software  # noqa: E402
from native_cache_config import arguments as cache_arguments, host_arguments as cache_host_arguments, outbox_arguments  # noqa: E402
from contracts import NAME, SOFTWARE, attempt_head_worker_slots, max_running_attempts, settings, worker_input_cache  # noqa: E402

# Bind source of the supervisors' /state (native_executor.unit).
STATE_SOURCE = "/var/lib/cuenca"
# The machine's identity and the trust file of its host service, as the units see /etc/cuenca
# (servicetls.UNIT_IDENTITY). The attempt calls the host services of its workers with the same identity.
IDENTITY = ["--identity-key", str(servicetls.identity(servicetls.UNIT_IDENTITY)[0]),
            "--identity-certificate", str(servicetls.identity(servicetls.UNIT_IDENTITY)[1])]
TRUST = str(servicetls.UNIT_TRUST)
# The report of the installed invitation of an owner-managed worker (scripts/worker.py). The host service
# reports it in /v1/info; on a managed machine the file does not exist.
INVITATION = "/config/invitation.json"


def source_arguments(config, root=SOFTWARE):
    """The toolchain table of the installed software."""
    return ['--toolchains', str(software.selection(root) / 'toolchains.json')]


def runtime_command(config, mode, name=None, root=SOFTWARE):
    """The command of a native supervisor unit.

    host        the host service of the machine
    attempt     the build of one attempt that the host service accepted
    """
    # The runtime of the installed selection, as a path without links.
    runtime = Path(os.path.realpath(software.selection(root) / "runtime"))
    programs = runtime / "opt/cuenca"
    if mode == "host":
        options = settings(config)
        args = [str(programs / "cuenca-host"), "--state", "/state/host", "--maintenance-lock", "/state/maintenance.lock", "--listen", config["overlay_ipv4"] + ":8090",
                "--advertise-host", config["overlay_ipv4"], *IDENTITY, "--trust", TRUST, "--invitation", INVITATION,
                "--worker", str(programs / "worker"),
                "--max-workers", str(config["max_workers"]), "--max-slots", str(config["slots"]),
                "--head-worker-slots", str(attempt_head_worker_slots(config)),
                # The reserve that ensure_free_space checks before an attempt or a preparation. The host service
                # reports it and takes no attempt below it, so the controller places elsewhere.
                "--min-free-bytes", str(options["min_free_bytes"])]
        limits = worker_input_cache(config)
        if limits is not None:
            args += ['--input-cache-max-bytes', str(limits['max_bytes']),
                     '--input-cache-max-entries', str(limits['max_entries']),
                     '--input-cache-min-free-bytes', str(limits['min_free_bytes'])]
        # The host service writes a new update pin and reports the installed one.
        installed = software.installed_id(root)
        if installed is not None:
            # Only the controller (role controller) can send a new update pin (PUT /v1/update).
            args += ["--update-pin", str(Path(root) / "pin.json"), "--update-pin-id", installed]
        attempts = max_running_attempts(config)
        if not attempts and Path("/config/topology-pin.json").exists():
            args += ["--topology"]
        if attempts:
            args += ["--max-running-attempts", str(attempts), "--peers", "/config/peers.json"]
        # The head admits a native-cache attempt only for a project with an installed profile.
        return (args + source_arguments(config, root) + outbox_arguments(config) + cache_host_arguments(config)
                + publisher_config.arguments(config) + native_executor.arguments(runtime) + preparations.host_arguments(config))
    if mode == "attempt":
        # The attempt's record gives the build its name, source, arguments,
        # output, worker hosts and deadline. The machine gives the rest. The
        # build uses the state of the host service: one workspace manager
        # for both roles of the machine.
        # The build finds the worker and the stub beside its own program.
        return [str(programs / "cuenca-build"), "--attempt", name, "--host-state", "/state/host", "--peers", "/config/peers.json", *IDENTITY,
                "--workers", "0", "--slots", str(config["slots"]),
                # All attempts on this machine share its compiler capacity.
                "--head-worker-slots", str(attempt_head_worker_slots(config)), "--host-slots", str(config["slots"]),
                "--ready-timeout", "120s", "--coordinator-listen", config["overlay_ipv4"] + ":0", "--coordinator-host", config["overlay_ipv4"]
                ] + source_arguments(config, root) + cache_arguments(config) + native_executor.arguments(runtime)
    raise ValueError("unknown mode")


def command(config, mode, name=None, root=SOFTWARE):
    # Every mode refuses invalid execution settings.
    settings(config)
    if mode not in ("host", "attempt"):
        raise ValueError("unknown mode")
    if mode != "host" and not NAME.fullmatch(name or ""):
        raise ValueError("invalid attempt name")
    # The native supervisor units (native_executor.unit) give the limits,
    # the mounts and the environment; compilers run in the offline sandbox.
    return runtime_command(config, mode, name, root)


if __name__ == "__main__":
    if os.geteuid() != 10001:
        sys.exit("native supervisors require the build UID")
    config = json.loads(Path("/etc/cuenca/config.json").read_text())
    if sys.argv[1:] == ["host"]:
        try:
            if software.update():
                # The new runtime starts its own host service.
                launch = os.path.realpath(SOFTWARE / "current/runtime/opt/cuenca/host/launch.py")
                os.execv(sys.executable, [sys.executable, "-I", launch, "host"])
        except Exception as error:
            # The installed software stays, and the host service reports it.
            print("the update pin was not installed:", error, file=sys.stderr)
    elif sys.argv[1:2] == ["attempt"]:
        # The privileged ExecStartPre checked Btrfs, which UID 10001 cannot do. Check
        # only the free space again, immediately before exec.
        if shutil.disk_usage(STATE_SOURCE).free < settings(config)["min_free_bytes"]:
            sys.exit("Insufficient reserved free space before launch")
    argv = command(config, *sys.argv[1:])
    os.execvp(argv[0], argv)
