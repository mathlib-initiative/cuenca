"""Validate the deployment's host settings."""
from pathlib import Path
import re

NAME = re.compile(r"[a-z0-9][a-z0-9-]{0,63}")
# The software folder of the build user: the runtimes and the toolchains (software.py).
SOFTWARE = Path("/opt/cuenca/software")
# A toolchain cache key: a file name of the software folder and of the native cache stores.
CACHE_KEY = re.compile(r"[A-Za-z0-9_.-]{1,300}\Z")
# The only source format. It equals the Go prep.RecipeFormat, which a host reports in its info.
SOURCE_FORMAT = "git-recipe-v2"
# The jobs in flight on a head are the compiler slots of the whole fleet, and each holds about
# 24 tasks and three pipes there: a build with 348 slots ran with 8,100 tasks. For example,
# 31 machines of 48 slots are 1,488 jobs,
# so about 35,700 tasks and 4,500 files. The limits hold for a build unit and for the slice
# of all build units. The usual default of 1,024 open files ends a build of a few hundred
# slots with "too many open files".
BUILD_TASK_LIMIT = 65536
BUILD_FILE_LIMIT = 65536
# rc1 leantar packs on the main thread and unpacks through Rayon (leangz#21).
# Remove these workarounds when every supported toolchain includes the fix.
BUILD_STACK_LIMIT = "1G"
LEANTAR_THREAD_STACK = 268435456
# The longest deadline of an attempt that a host takes. It equals the Go attempt.MaxDeadline.
ATTEMPT_MAX_DEADLINE_SECONDS = 86400
# The controller APIs, the dashboard default and the cache export API use loopback.
EXPORT_PORT = 8101
CONTROL_PORTS = frozenset({8095, 8097, 8098, EXPORT_PORT})


def valid_key(value):
    return isinstance(value, str) and value not in (".", "..") and bool(CACHE_KEY.fullmatch(value))


def listener_port(text, service):
    """Check a configurable listener against the control node's fixed ports."""
    if not text.isascii() or not text.isdigit():
        return False
    port = int(text)
    if port in CONTROL_PORTS:
        raise ValueError(f"the {service}: port {port} is reserved for a loopback listener")
    return 1024 <= port <= 65535


# The free space that the host service keeps on the data filesystem: 60 GiB,
# at most a quarter of the filesystem. It equals the Go diskspace.Target.
MAX_FREE_SPACE_TARGET = 60 * 1024**3


def free_space_target(total_bytes):
    """The free-space target of a filesystem of total_bytes (Go diskspace.Target)."""
    return min(MAX_FREE_SPACE_TARGET, total_bytes // 4)


def settings(config):
    """The execution settings of a host: its free-space floor `min_free_bytes` (default 10 GiB).

    With a data filesystem, the floor must be below its free-space target:
    the host service removes cache data only below the target, and takes no
    attempt below the floor.
    """
    if config.get("attempt_head_worker_slots") is not None:
        attempt_head_worker_slots(config)
    result = dict(min_free_bytes=config.get("min_free_bytes", 10 * 1024**3))
    if type(result["min_free_bytes"]) is not int or result["min_free_bytes"] < 1:
        raise ValueError("invalid min_free_bytes")
    data_gib = config.get("data_gib")
    target = free_space_target(data_gib * 1024**3) if type(data_gib) is int and data_gib > 0 else None
    if target is not None and result["min_free_bytes"] >= target:
        raise ValueError("min_free_bytes (%d) must be below the free-space target of the data filesystem (%d: 60 GiB, "
                         "at most a quarter of data_gib)" % (result["min_free_bytes"], target))
    return result


def worker_input_cache(config):
    """Validate the optional host policy for retaining verified worker inputs."""
    limits = config.get('worker_input_cache')
    if limits is None:
        return None
    if not isinstance(limits, dict) or set(limits) != {'max_bytes', 'max_entries', 'min_free_bytes'}:
        raise ValueError('worker input cache requires max_bytes, max_entries and min_free_bytes')
    if any(type(value) is not int or not 0 < value < 2**63 for value in limits.values()):
        raise ValueError('worker input cache limits must be positive integers')
    data_gib = config.get('data_gib')
    if data_gib and limits['max_bytes'] + limits['min_free_bytes'] > data_gib * 1024**3:
        raise ValueError('worker input cache budget and reserve exceed the data filesystem')
    return limits


def max_running_attempts(config):
    """How many attempts this machine runs at once as the head of a build that a controller places."""
    value = config.get("max_running_attempts", 1)
    if type(value) is not int or not 0 <= value <= 64:
        raise ValueError("invalid max_running_attempts")
    return value


def is_head(config):
    """Whether a machine prepares sources and runs attempts as a build head.

    A head is an operator-managed "worker" with max_running_attempts above zero.
    A "control" node is never a head.
    """
    # A worker's configuration always names its limit (cluster_install.role_defaults); a
    # worker without it runs no attempts.
    return (config.get("role") == "worker" and not config.get("owner_managed")
            and max_running_attempts(dict(config, max_running_attempts=config.get("max_running_attempts", 0))) > 0)


def attempt_memory_mb(config):
    """The memory limit of one attempt's unit.

    Without `attempt_memory_mb` an attempt has the machine's whole budget, like
    every build unit, and the slice bounds their sum: when the machine's
    budget is passed, the kernel chooses a process among all of them. A value
    below the budget makes the kernel end processes of the attempt that passes
    its own limit, before the machine's budget is reached.
    """
    value = config.get("attempt_memory_mb")
    if value is None:
        value = config["memory_mb"]
    if type(value) is not int or not 1 <= value <= config["memory_mb"]:
        raise ValueError("invalid attempt_memory_mb")
    return value


def attempt_head_worker_slots(config):
    """Compiler slots on the head of a controller attempt; zero keeps it central."""
    value = config.get('attempt_head_worker_slots')
    if value is None:
        value = config['slots']
    if type(value) is not int or not 0 <= value <= config['slots']:
        raise ValueError('invalid attempt_head_worker_slots')
    return value
