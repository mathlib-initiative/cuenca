"""Pinned source preparation: root's side of the host preparation store.

The host service (go/internal/preparation) accepts a preparation, writes its
record and leaves a start file in STATE/host/preparations/start. The
dispatcher (attempts.py) starts cuenca-preparation@NAME.service for it, and
that unit runs `precheck.py preparation NAME` as root. This module builds that
container. It trusts nothing in the build user's state directory:

- From the record it takes only the project name and the commit. The
  repository and the toolchain come from the root-owned host project view
  (HOST_PROJECTS), which the operator installs with the deployment payload.
- The command is fixed: `cuenca-prep pinned` in the bounded capture
  container. The record names no command, path, image or environment.
- The container is given only the record's control/ directory (read-only),
  its out/ directory and the capture Git mirror directory, never the
  materializer's mirrors (git-mirrors), credentials, /etc/cuenca or the
  Docker socket. Git does not check an object's hash when it reads it, so a
  sandbox-written mirror must never feed a workspace.

The privilege boundary is the container itself: the fixed command, the
non-root user 10001, no capabilities, no new privileges and a read-only root.
The no-follow checks in read_request are not atomic with Docker's bind
mounts: Docker resolves the paths later and follows links, and the build
user owns their parents. A swapped link gives the fixed command access only
to what user 10001 can already reach. Never give this container root, a
capability or another command.

The host service verifies the complete pinned source outside the sandbox
before it publishes anything.
"""
import json
import os
from pathlib import Path
import re
import stat

STATE = Path("/var/lib/cuenca")
RECORDS = ("host", "preparations", "records")
START = ("host", "preparations", "start")
CAPTURE_MIRRORS = ("host", "capture-mirrors")
# The installed host view of the project policy (policy.HostViewFile).
HOST_PROJECTS = Path("/etc/cuenca/host-projects.json")
HOST_PROJECTS_FILE = "host-projects.json"
# The host service reads the view here (/etc/cuenca is its read-only /config).
CONTAINER_HOST_PROJECTS = "/config/host-projects.json"

NAME = re.compile(r"[a-z0-9][a-z0-9-]{0,63}\Z")
PROJECT = re.compile(r"[a-z0-9][a-z0-9-]{0,53}\Z")
COMMIT = re.compile(r"[a-f0-9]{40}\Z")
REPOSITORY = re.compile(r"https://github\.com/[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}\Z")
TOOLCHAIN = re.compile(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+\Z")
MAX_RECORD = 64 * 1024
MAX_VIEW = 1024 * 1024
# The deadline of every preparation; the host takes no longer one. It equals
# the Go preparation.Deadline, which the controller sends.
DEADLINE_SECONDS = 1800
# The time a preparation unit has after the preparation deadline: its start
# window (preparation.DefaultStartLimit) and the stop of the container.
UNIT_MARGIN_SECONDS = 300
UNIT_RUNTIME_SECONDS = DEADLINE_SECONDS + UNIT_MARGIN_SECONDS
# The capture container's memory and CPUs, within the machine's own. Its
# private tmpfs counts toward its memory, so the tmpfs has the same size.
CAPTURE_MEMORY_MB = 8192
CAPTURE_CPUS = 4


def settings(config):
    """The validated `preparation` block of a host configuration, or None when the host prepares no sources.

    max_preparations   captures at once (1-8)

    The result also holds the capture container's limits: `memory_mb`, `cpus`
    and `scratch_mb` (the private tmpfs).
    """
    block = config.get("preparation")
    if block is None:
        return None
    if not isinstance(block, dict) or set(block) != {"max_preparations"}:
        raise ValueError("preparation needs only max_preparations")
    if type(block["max_preparations"]) is not int or not 1 <= block["max_preparations"] <= 8:
        raise ValueError("invalid preparation max_preparations: 1-8")
    memory = min(CAPTURE_MEMORY_MB, config["memory_mb"])
    return dict(block, memory_mb=memory, scratch_mb=memory, cpus=min(CAPTURE_CPUS, int(config["cpus"])))


def host_arguments(config):
    """The host service's preparation flags; none for a host that prepares no sources."""
    options = settings(config)
    if options is None:
        return []
    return ["--max-preparations", str(options["max_preparations"]), "--host-projects", CONTAINER_HOST_PROJECTS]


def unique(pairs):
    value = {}
    for key, item in pairs:
        if key in value:
            raise ValueError("duplicate key in the host project view")
        value[key] = item
    return value


def package_dir(value):
    return (isinstance(value, str) and value.isprintable() and ":" not in value and "\\" not in value
            and (value == "." or all(p not in ("", ".", "..", ".git", ".lake", ".lake-cuenca-attempt")
                                     for p in value.split("/"))))


def parse_view(data):
    """The projects of a host project view (policy.HostView), checked as strictly as the Go reader."""
    view = json.loads(data, object_pairs_hook=unique)
    if not isinstance(view, dict) or set(view) != {"version", "projects"} or view["version"] != 1 or type(view["version"]) is not int:
        raise ValueError("invalid host project view")
    projects = view["projects"]
    if not isinstance(projects, dict) or not projects:
        raise ValueError("the host project view needs at least one project")
    for name, project in projects.items():
        if (not PROJECT.fullmatch(name) or not isinstance(project, dict) or set(project) != {"repository", "package_dir", "prepare"}
                or not package_dir(project["package_dir"]) or project["prepare"] not in ("locked", "post_update")
                or not isinstance(project["repository"], str) or not REPOSITORY.fullmatch(project["repository"])
                ):
            raise ValueError("invalid host project view entry %r" % name)
    return projects


def load_view(path=HOST_PROJECTS):
    """Read the installed view as root: a root-owned regular file, not a link, not writable by others."""
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022 or info.st_size > MAX_VIEW:
            raise ValueError("the host project view must be a bounded root-owned file")
        with os.fdopen(os.dup(fd), "rb") as stream:
            return parse_view(stream.read(MAX_VIEW + 1))
    finally:
        os.close(fd)


def install_view(payload, target=HOST_PROJECTS):
    """Install the payload's host project view, or remove a stale one. Returns whether a view is installed.

    The view comes from the typed policy (`policy.WriteViews`, written by the
    controller's policy command); the payload carries it as host-projects.json.
    """
    source = Path(payload) / HOST_PROJECTS_FILE
    if not source.exists():
        Path(target).unlink(missing_ok=True)
        return False
    data = source.read_bytes()
    parse_view(data)
    temporary = Path(target).with_name("." + Path(target).name + ".new")
    temporary.write_bytes(data)
    os.chown(temporary, 0, 0)
    os.chmod(temporary, 0o644)
    os.replace(temporary, target)
    return True


def open_directory(fd, parts):
    """Open parts below the directory fd, following no link. Closes nothing it was given."""
    current = os.dup(fd)
    try:
        for part in parts:
            below = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=current)
            os.close(current)
            current = below
        return current
    except BaseException:
        os.close(current)
        raise


def read_request(name, state=STATE):
    """The project and the commit of one preparation record, and nothing else from it.

    Every step from the state directory to the record is opened without
    following a link; the record is a bounded regular file. The record's
    control/ and out/ entries and the capture mirrors must be plain directories
    now. That check refuses a broken record; it does not bind the later Docker
    mounts (see the module comment).
    """
    if not NAME.fullmatch(name or ""):
        raise ValueError("invalid preparation name")
    root = os.open(state, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        directory = open_directory(root, RECORDS + (name,))
        try:
            fd = os.open("record.json", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC, dir_fd=directory)
            try:
                info = os.fstat(fd)
                if not stat.S_ISREG(info.st_mode) or info.st_size > MAX_RECORD:
                    raise ValueError("the preparation record must be a bounded regular file")
                data = os.read(fd, MAX_RECORD + 1)
            finally:
                os.close(fd)
            for entry in ("control", "out"):
                if not stat.S_ISDIR(os.stat(entry, dir_fd=directory, follow_symlinks=False).st_mode):
                    raise ValueError("the preparation %s entry must be a directory" % entry)
        finally:
            os.close(directory)
        os.close(open_directory(root, CAPTURE_MIRRORS))
    finally:
        os.close(root)
    record = json.loads(data)
    spec = record.get("spec") if isinstance(record, dict) else None
    if not isinstance(spec, dict):
        raise ValueError("the preparation record names no valid project and commit")
    project, commit = spec.get("project"), spec.get("commit")
    if spec.get("name") != name or not isinstance(project, str) or not PROJECT.fullmatch(project) or not isinstance(commit, str) or not COMMIT.fullmatch(commit):
        raise ValueError("the preparation record names no valid project and commit")
    return project, commit


def command(config, image, name, project, commit, projects, state=STATE):
    """The fixed capture container of one preparation, in the runtime image of the installed release."""
    options = settings(config)
    if options is None:
        raise ValueError("this host prepares no sources")
    if not NAME.fullmatch(name) or not COMMIT.fullmatch(commit):
        raise ValueError("invalid preparation")
    entry = projects.get(project)
    if entry is None:
        raise ValueError("the project is not in the host project view")
    if not re.fullmatch(r"sha256:[a-f0-9]{64}", image):
        raise ValueError("runtime image must be an immutable image ID")
    record = Path(state).joinpath(*RECORDS, name)
    mirrors = Path(state).joinpath(*CAPTURE_MIRRORS)
    memory = options["memory_mb"]
    return ["docker", "run", "--rm", "--name", "cuenca-preparation-" + name, "--init",
            "--user", "10001:10001", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
            "--pids-limit", "512", "--cgroup-parent", "cuenca.slice", "--cpus", str(options["cpus"]),
            "--memory", "%dm" % memory, "--memory-swap", "%dm" % memory,
            "--stop-timeout", "20", "--log-driver", "none",
            "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m,mode=1777",
            "--tmpfs", "/work:rw,exec,nosuid,nodev,size=%dm,uid=10001,gid=10001,mode=700" % options["scratch_mb"],
            "--mount", "type=bind,src=%s,dst=/control,readonly" % (record / "control"),
            "--mount", "type=bind,src=%s,dst=/out" % (record / "out"),
            "--mount", "type=bind,src=%s,dst=/git-mirrors" % mirrors,
            "--workdir", "/work", "--env", "HOME=/work", "--env", "GIT_TERMINAL_PROMPT=0", "--env", "GIT_CONFIG_NOSYSTEM=1",
            "--env", "LAKE_NO_CACHE=true", "--env", "MATHLIB_NO_CACHE_ON_UPDATE=1", "--env", "LEAN_ABORT_ON_PANIC=1",
            image, "/opt/cuenca/cuenca-prep", "pinned", "--repository", entry["repository"], "--commit", commit,
            "--package-dir", entry["package_dir"], "--mirrors", "/git-mirrors", "--work", "/work", "--output", "/out",
            "--control", "/control"]


def launch_command(config, image, name, state=STATE, view=HOST_PROJECTS):
    """The container of `precheck.py preparation NAME`."""
    project, commit = read_request(name, state)
    return command(config, image, name, project, commit, load_view(view), state)
