"""The cluster directory of a deployment repository, and the private secrets directory.

A cluster directory has a fixed layout. The installer reads every input from it
and ignores every other file:

  cluster.json            the inventory: hosts, addresses, host keys and capacity
  policy.json             the typed project policy
  controller.json         the request controller limits
  cache-service.json      the cache service settings
  native-cache-profiles/  one native Lake cache profile directory for each project
  observer.json           the observer settings (optional; `services observer` needs it)
  intake.json             the public host name of the client API tunnel (optional)
  release.json            the release pin: the URL and the SHA-256 of the tools release manifest
  secrets.json            the names of the secrets that the cluster needs, without values

A release directory holds the pinned manifest (manifest.json) and the release record
that the installer reads (release.json): the manifest's `runtime` with its control
artifact as `control`. `release_directory` writes it from the pin.

The installer reads each secret from its environment variable, else from the
secrets directory. The environment variable of a secret is CUENCA_SECRET_ and the
name in upper case, with `_` for each character that is not a letter or a digit;
each variable must name a secret of secrets.json and hold a value. The secrets
directory (--secrets or $CUENCA_SECRETS) holds the secrets with fixed file names;
the directory and each file are private to their owner. The installer reads a
secret only when a command needs it, and never prints a value.
"""
import collections
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile

MAX_FILE = 1024 * 1024
SHA = re.compile(r"[a-f0-9]{64}")
SECRET_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}")
SECRET_VARIABLE = "CUENCA_SECRET_"
PROFILES = "native-cache-profiles"

# The secrets that the installer reads, by their fixed file names.
TUNNEL_CREDENTIALS = "tunnel-credentials.json"
GITHUB_CLIENT_SECRET = "github-client-secret"
OBSERVER_TOKEN = "observer-token"

CONTROLLER_FIELDS = ("reserve_bytes", "request_retention_seconds", "cache_publication_wait_seconds",
                     "max_unpublished_attempts")
# The files that the installer reads, beside the profile directory. apply needs each one in the commit.
INPUTS = ("cluster.json", "policy.json", "controller.json", "cache-service.json", "observer.json", "intake.json",
          "release.json", "toolchains.json", "secrets.json")
MANIFEST = "manifest.json"
MAX_MANIFEST = 1024 * 1024
OBSERVER_FIELDS = ("listen", "projects")
INTAKE_FIELDS = ("hostname",)


def secret_variable(name):
    """The environment variable of a secret: bucket-credentials.json is CUENCA_SECRET_BUCKET_CREDENTIALS_JSON."""
    return SECRET_VARIABLE + re.sub(r"[^A-Za-z0-9]", "_", name).upper()


def take_environment(environ=os.environ):
    """Remove the secret variables from `environ` and give their values by variable name."""
    return {key: os.fsencode(environ.pop(key)) for key in [key for key in environ if key.startswith(SECRET_VARIABLE)]}


# The command takes the secret variables when it imports this module, before it copies its environment
# or starts a process. No child process, for example ssh, gets them.
ENVIRONMENT = take_environment()


def exact(value, fields, where, optional=()):
    """Refuse an object that omits one of `fields` or has a field outside `fields` and `optional`."""
    if not isinstance(value, dict):
        raise ValueError(where + " must be an object")
    missing = sorted(set(fields) - set(value))
    unknown = sorted(set(value) - set(fields) - set(optional))
    if missing or unknown:
        raise ValueError(where + ": " + "; ".join(filter(None, (
            missing and "missing " + ", ".join(missing), unknown and "unknown " + ", ".join(unknown)))))
    return value


def required(value, fields, where):
    """Refuse an object that omits one of `fields`; the reader of the file checks the other fields."""
    if not isinstance(value, dict):
        raise ValueError(where + " must be an object")
    missing = sorted(set(fields) - set(value))
    if missing:
        raise ValueError(where + ": missing " + ", ".join(missing))
    return value


def stated(value, fields, where):
    """Refuse a zero or empty value where the control node would put its own default.

    The control node checks the value ranges; this check only makes sure that the file sets the value that runs.
    """
    for field in fields:
        item = value.get(field)
        if isinstance(item, bool) or item in (0, "") or not isinstance(item, (int, str)):
            raise ValueError(where + ": " + field + " must hold a value; zero or empty takes the default of the control node")
    return value


def objects(value):
    """The (name, object) pairs of a JSON object of objects; other values are left to the reader."""
    return sorted((name, item) for name, item in value.items()) if isinstance(value, dict) else []


def policy_fields(policy):
    """Refuse a typed project policy that omits a setting or leaves one to a default of the controller.

    The controller (go/internal/policy) checks the values.

    The blocks github_oidc, github_login, its browser, and observer are optional: each turns a
    feature on. A block that is present states every field.
    """
    required(policy, ("version", "projects", "access"), "policy.json")
    for name, project in objects(policy["projects"]):
        where = "policy.json: project " + name
        required(project, ("repository", "package_dir", "prepare", "cache", "build"), where)
        required(project["cache"], ("revision_maps", "platform_independent"), where + " cache")
        required(project["build"], ("deadline_seconds", "remote_workers", "worker_slots", "runtime_logs"), where + " build")
        stated(project["build"], ("runtime_logs",), where + " build")
    access = required(policy["access"], ("principals",), "policy.json: access")
    for name, principal in objects(access["principals"]):
        required(principal, ("projects", "priority", "patches"), "policy.json: principal " + name)
    if access.get("github_oidc") is not None:
        oidc = required(access["github_oidc"], ("audience", "projects"), "policy.json: github_oidc")
        for name, workflow in objects(oidc["projects"]):
            required(workflow, ("principal", "repository", "repository_id", "repository_owner_id", "ref",
                                "workflow_ref", "job_workflow_ref", "revision_mode"), "policy.json: github_oidc " + name)
            stated(workflow, ("revision_mode",), "policy.json: github_oidc " + name)
    if access.get("github_login") is not None:
        login = required(access["github_login"], ("client_id", "principal", "session_seconds", "users"),
                         "policy.json: github_login")
        stated(login, ("session_seconds",), "policy.json: github_login")
        for name, user in objects(login["users"]):
            required(user, ("projects", "dashboard"), "policy.json: github_login user " + name)
        if login.get("browser") is not None:
            required(login["browser"], ("callback_url",), "policy.json: github_login browser")
    if access.get("observer") is not None:
        required(access["observer"], ("projects",), "policy.json: observer")
    return policy


def browser_login(policy):
    """Whether the policy has a GitHub browser login, which needs the GitHub App client secret."""
    login = (policy.get("access") or {}).get("github_login") if isinstance(policy, dict) else None
    return isinstance(login, dict) and isinstance(login.get("browser"), dict)


def tree_digest(directory):
    """A digest of every regular file below `directory`, by its relative path."""
    h = hashlib.sha256()
    for path in sorted(p for p in Path(directory).rglob("*") if p.is_file()):
        h.update(path.relative_to(directory).as_posix().encode() + b"\0")
        h.update(hashlib.sha256(path.read_bytes()).hexdigest().encode() + b"\n")
    return h.hexdigest()


class Deployment:
    """One cluster directory. Each method reads its file again and checks that every setting is present."""

    def __init__(self, path, allow_dirty=False):
        # The resolved path: the native profile catalog refuses a redirected path.
        self.path = Path(path).expanduser().resolve()
        if not self.path.is_dir():
            raise ValueError("the deployment directory does not exist: " + str(self.path))
        self.allow_dirty = allow_dirty
        if ENVIRONMENT:
            known = {secret_variable(name) for name in self.secret_names()}
            for variable, value in sorted(ENVIRONMENT.items()):
                if variable not in known or not value.strip():
                    raise ValueError(variable + " names no secret of secrets.json, or it is empty")

    def read(self, name, optional=False):
        path = self.path / name
        if optional and not os.path.lexists(path):
            return None
        if path.is_symlink() or not path.is_file():
            raise ValueError("the deployment directory has no file " + name)
        if path.stat().st_size > MAX_FILE:
            raise ValueError(name + " is too large")
        try:
            return json.loads(path.read_bytes())
        except ValueError as exc:
            raise ValueError(name + ": " + str(exc)) from None

    def cluster(self):
        return self.read("cluster.json")

    def policy(self):
        return policy_fields(self.read("policy.json"))

    def controller(self):
        return stated(exact(self.read("controller.json"), CONTROLLER_FIELDS, "controller.json"), CONTROLLER_FIELDS,
                      "controller.json")

    def cache_service(self):
        import cache_service_config
        try:
            service = cache_service_config.validate_service(self.read("cache-service.json"))
            projects = self.policy()['projects']
            cache_service_config.check_projects(service, projects)
            return service
        except ValueError as exc:
            raise ValueError("cache-service.json: " + str(exc)) from None

    def profiles(self):
        path = self.path / PROFILES
        if path.is_symlink() or not path.is_dir():
            raise ValueError("the deployment directory has no directory " + PROFILES)
        return path

    def observer(self):
        value = self.read("observer.json", optional=True)
        return None if value is None else exact(value, OBSERVER_FIELDS, "observer.json")

    def intake(self):
        value = self.read("intake.json", optional=True)
        if value is None:
            return None
        import intake_tunnel_install
        exact(value, INTAKE_FIELDS, "intake.json")
        intake_tunnel_install.check_hostname(value["hostname"])
        return value

    def toolchain_set(self):
        import toolchain_fetch
        return toolchain_fetch.validate(self.read('toolchains.json'))

    def toolchains(self, architecture, host=False):
        import toolchain_fetch
        return toolchain_fetch.select(self.toolchain_set(), architecture, host=host)[0]

    def release_pin(self):
        import runtime_fetch
        pin = exact(self.read("release.json"), ("version", "manifest_url", "manifest_sha256"), "release.json")
        if pin["version"] != 1 or not isinstance(pin["manifest_sha256"], str) or not SHA.fullmatch(pin["manifest_sha256"]):
            raise ValueError("release.json: version 1, the manifest URL and the SHA-256 of the manifest")
        try:
            runtime_fetch.check_url(pin["manifest_url"])
        except ValueError:
            raise ValueError("release.json: manifest_url must be an HTTPS URL") from None
        return pin

    def check_release(self, release_dir):
        """Refuse a release directory that is not the pinned release."""
        pin = self.release_pin()
        directory = Path(release_dir)
        try:
            data = (directory / MANIFEST).read_bytes()
            record = json.loads((directory / "release.json").read_bytes())
        except FileNotFoundError as exc:
            raise ValueError("the release directory has no " + Path(exc.filename).name + "; write it with "
                             "`cuenca cluster --deployment DIR release`") from None
        found = hashlib.sha256(data).hexdigest()
        if found != pin["manifest_sha256"]:
            raise ValueError("the release directory differs from the pinned release: its " + MANIFEST + " has the SHA-256 "
                             + found + ", release.json of the deployment pins " + pin["manifest_sha256"])
        if record != release_record(json.loads(data)):
            raise ValueError("the release.json of the release directory differs from its manifest; write the release "
                             "directory again with `cuenca cluster --deployment DIR release`")

    def release_directory(self, target=None):
        """Write the release directory of the pin and give its path.

        The default directory is ~/.cache/cuenca/releases/SHA256. A directory that holds the pinned
        release already is used as it is; otherwise the manifest is downloaded from the pin's URL.
        """
        pin = self.release_pin()
        target = Path(target or Path("~/.cache/cuenca/releases") / pin["manifest_sha256"]).expanduser().absolute()
        try:
            self.check_release(target)
            return target
        except (ValueError, OSError):
            pass
        import urllib.request
        request = urllib.request.Request(pin["manifest_url"], headers={"User-Agent": "cuenca-installer/1",
                                                                      "Accept-Encoding": "identity"})
        with urllib.request.urlopen(request, timeout=120) as response:
            data = response.read(MAX_MANIFEST + 1)
        if hashlib.sha256(data).hexdigest() != pin["manifest_sha256"]:
            raise ValueError("the manifest at " + pin["manifest_url"] + " differs from the pinned SHA-256")
        record = release_record(json.loads(data))
        target.mkdir(mode=0o700, parents=True, exist_ok=True)
        for name, content in ((MANIFEST, data), ("release.json", (json.dumps(record, indent=2, sort_keys=True) + "\n").encode())):
            fd, temporary = tempfile.mkstemp(prefix="." + name + "-", dir=target)
            with os.fdopen(fd, "wb") as stream:
                stream.write(content)
            os.replace(temporary, target / name)
        self.check_release(target)
        return target

    def secret_names(self):
        value = exact(self.read("secrets.json"), ("version", "secrets"), "secrets.json")
        names = value["secrets"]
        if (value["version"] != 1 or not isinstance(names, list) or len(set(map(str, names))) != len(names)
                or any(not isinstance(name, str) or not SECRET_NAME.fullmatch(name) for name in names)):
            raise ValueError("secrets.json: version 1 and a list of distinct secret file names")
        counts = collections.Counter(secret_variable(name) for name in names)
        shared = sorted(variable for variable, count in counts.items() if count > 1)
        if shared:
            raise ValueError("secrets.json: two secret names have the same variable " + ", ".join(shared))
        return sorted(names)

    def needed_secrets(self):
        """The secrets that the inputs need."""
        import publisher_config
        names = set(publisher_config.credential_files(self.cache_service()).values())
        if browser_login(self.policy()):
            names.add(GITHUB_CLIENT_SECRET)
        if self.intake() is not None:
            names.add(TUNNEL_CREDENTIALS)
        if self.observer() is not None:
            names.add(OBSERVER_TOKEN)
        return sorted(names)

    def check_secret_names(self):
        missing = sorted(set(self.needed_secrets()) - set(self.secret_names()))
        if missing:
            raise ValueError("secrets.json does not list the secrets that the inputs need: " + ", ".join(missing))

    def inputs_identity(self):
        """A digest of the service inputs: limits, policy, cache service, observer, intake and profiles.

        A peer update cannot change them, and the services commands need the installed ones.
        """
        h = hashlib.sha256()
        for label, name in (("controller", "controller.json"), ("policy", "policy.json"),
                            ("cache-service", "cache-service.json"), ("observer", "observer.json"),
                            ("intake", "intake.json")):
            path = self.path / name
            value = hashlib.sha256(path.read_bytes()).hexdigest() if os.path.lexists(path) else "absent"
            h.update(label.encode() + b"=" + value.encode() + b";")
        h.update(b"profiles=" + tree_digest(self.profiles()).encode() + b";")
        return h.hexdigest()

    def input_files(self):
        """The files that the installer reads, relative to the directory."""
        names = [name for name in INPUTS if os.path.lexists(self.path / name)]
        profiles = self.path / PROFILES
        if profiles.is_dir() and not profiles.is_symlink():
            names += sorted(path.relative_to(self.path).as_posix() for path in profiles.rglob("*")
                            if path.is_symlink() or not path.is_dir())
        return names

    def revision(self):
        """The commit of the deployment directory: {"commit", "path", "dirty"}.

        The directory must be inside a Git work tree without changes, unless `allow_dirty`.
        Each file that the installer reads must be in the commit with the same bytes: `git status`
        does not show an ignored file or a file with the skip-worktree or assume-unchanged bit.
        `path` is the directory relative to the repository root. Outside a work tree,
        `commit` and `path` are null.
        """
        def git(*args):
            return subprocess.run(["git", "-C", str(self.path), *args], capture_output=True, text=True)
        inside = git("rev-parse", "--is-inside-work-tree")
        if inside.returncode != 0 or inside.stdout.strip() != "true":
            if not self.allow_dirty:
                raise ValueError(str(self.path) + " is not inside a Git work tree; commit it to a deployment "
                                 "repository, or give --allow-dirty")
            return dict(commit=None, path=None, dirty=True)
        head = git("rev-parse", "--verify", "HEAD")
        changes = git("status", "--porcelain", "--untracked-files=all", "--", ".")
        if changes.returncode != 0:
            raise ValueError("git status failed in " + str(self.path) + ": " + changes.stderr.strip())
        dirty = head.returncode != 0 or bool(changes.stdout.strip())
        if dirty and not self.allow_dirty:
            raise ValueError(str(self.path) + " has uncommitted changes; commit them, or give --allow-dirty")
        if not dirty:
            outside = self.uncommitted_inputs(git)
            if outside and not self.allow_dirty:
                raise ValueError(str(self.path) + ": these inputs are not in the commit with the same content "
                                 "(ignored, untracked or changed): " + ", ".join(outside)
                                 + "; commit them, or give --allow-dirty")
            dirty = bool(outside)
        prefix = git("rev-parse", "--show-prefix").stdout.strip().rstrip("/")
        return dict(commit=head.stdout.strip() if head.returncode == 0 else None, path=prefix or ".", dirty=dirty)

    def uncommitted_inputs(self, git):
        """The input files that differ from HEAD, and the files of HEAD that are inputs and are missing."""
        files = self.input_files()
        listed = git("ls-tree", "-r", "-z", "HEAD", "--", *INPUTS, PROFILES)
        if listed.returncode != 0:
            raise ValueError("git ls-tree failed in " + str(self.path) + ": " + listed.stderr.strip())
        committed = {}
        for entry in filter(None, listed.stdout.split("\0")):
            info, _, name = entry.partition("\t")
            mode, _, rest = info.partition(" ")
            committed[name] = (mode, rest.rpartition(" ")[2])
        hashed = git("hash-object", "--no-filters", "--", *files) if files else None
        if hashed is not None and hashed.returncode != 0:
            raise ValueError("git hash-object failed in " + str(self.path) + ": " + hashed.stderr.strip())
        found = dict(zip(files, hashed.stdout.split() if hashed else []))
        return sorted(name for name in set(files) | set(committed)
                      if name not in committed or committed[name][0] not in ("100644", "100755")
                      or (self.path / name).is_symlink() or found.get(name) != committed[name][1])


class Secrets:
    """The operator's secrets: the secret variables of the environment (ENVIRONMENT), and the private secrets
    directory if the command has one. A command that needs a missing secret fails with the secret's name."""

    def __init__(self, path=None):
        path = path or os.environ.get("CUENCA_SECRETS")
        # The resolved path: the readers of a secret file refuse a redirected path.
        self.path = Path(path).expanduser().resolve() if path else None

    def has(self, name):
        """Whether a source has the secret."""
        return secret_variable(name) in ENVIRONMENT or (self.path is not None and os.path.lexists(self.path / name))

    def file(self, name):
        """The path of one secret, after a check of the directory and the file modes."""
        if self.path is None:
            raise ValueError("this command needs the secret " + name + ": give --secrets DIR, set CUENCA_SECRETS or set "
                             + secret_variable(name))
        try:
            info = self.path.stat()
        except FileNotFoundError:
            raise ValueError("the secrets directory does not exist: " + str(self.path)) from None
        if not stat.S_ISDIR(info.st_mode) or info.st_mode & 0o077:
            raise ValueError("the secrets directory must be private (mode 0700): " + str(self.path))
        path = self.path / name
        try:
            info = path.lstat()
        except FileNotFoundError:
            raise ValueError("the environment has no " + secret_variable(name) + " and the secrets directory has no " + name) from None
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
            raise ValueError("the secret " + name + " must be a private (mode 0600) regular file")
        return path

    def read(self, name, maximum=65536):
        """The value of one secret: its environment variable if it is set, else its file."""
        value = ENVIRONMENT.get(secret_variable(name))
        if value is None:
            value = self.file(name).read_bytes()
        if len(value) > maximum:
            raise ValueError("the secret " + name + " is too large")
        return value

    def check(self, names):
        """Check that each secret is in exactly one source, when the command has a secret variable or a secrets
        directory.

        It reads no value."""
        if self.path is None and not ENVIRONMENT:
            return
        for name in names:
            if secret_variable(name) not in ENVIRONMENT:
                self.file(name)
            elif self.path is not None and os.path.lexists(self.path / name):
                raise ValueError("the secret " + name + " is in the environment and in the secrets directory; "
                                 "give it in one source")


def release_record(manifest):
    """The release record of a release directory: the manifest's runtime with its control artifact as `control`."""
    if not isinstance(manifest, dict) or not isinstance(manifest.get("runtime"), dict):
        raise ValueError("the release manifest has no runtime")
    record = dict(manifest["runtime"])
    control = (manifest.get("artifacts") or {}).get("control")
    if control is not None:
        record["control"] = control
    return record
