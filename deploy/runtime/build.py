#!/usr/bin/env python3
"""Build a complete runtime from one Cuenca commit for the shared Linux runtime.

The commit decides everything that the builder takes from the repository: the
Go programs under go/, the host programs of deploy/host/, the Dockerfiles and
the pins in deploy/runtime/. Name it with --revision, or build the current
commit of a clean checkout.

The output has the Docker image archive (runtime.tar.gz), which a host that
prepares sources loads into Docker, and the root filesystem archive of the
same image (rootfs.tar.zst), which the build user of every host unpacks into
its software folder (deploy/host/software.py).
"""
import argparse
import hashlib
import gzip
import io
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
# The Go module of the cuenca programs. The linker sets the build revision under it.
MODULE = "github.com/mathlib-initiative/cuenca/go"
REVISION_SYMBOL = MODULE + "/internal/buildinfo.revision"
# The programs that use the revision: the host reports it, and a build
# compares it with its hosts. The linker drops it from the other programs.
REPORTING = ("cuenca-host", "cuenca-build")
CLIENT_PROGRAMS = ("cuenca-client",)
# The runtime rejects stale executor programs from an unexpected base layer.
RETIRED = frozenset({"kiln", "dist-controller", "dist-host", "dist-prep", "dist-session", "dist-workspace", "cuenca-session"})
EXECUTOR_NAMES = RETIRED | {"cuenca-cache", "cuenca-controller", "cuenca-host", "cuenca-prep", "cuenca-build", "cuenca-workspace",
                            "manifest-capture", "stub", "worker"}
# Executor locations and the runtime search path.
EXECUTOR_DIRS = ("/opt/distbuild", "/opt/cuenca")
RUNTIME_PATH = ("/opt/lean/bin", "/opt/cuenca", "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")
# Runs with python3 inside an image, or on a directory tree in tests. It reads
# and reports; the builder decides. Arguments: the root of the tree, then JSON
# of the executor names, the allowed executor paths, and the search path.
PROBE = r'''
import hashlib, json, os, stat, subprocess, sys
root = sys.argv[1]
names, allowed, search = set(json.loads(sys.argv[2])), set(json.loads(sys.argv[3])), json.loads(sys.argv[4])
search += [d for d in os.environ.get("PATH", "").split(":") if d.startswith("/")]
def at(path): return os.path.join(root, path.lstrip("/"))
def shown(path): return "/" + os.path.relpath(path, root)
def digest(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""): h.update(block)
    return h.hexdigest()
def executable(path):
    try: s = os.stat(path)
    except OSError: return False
    return stat.S_ISREG(s.st_mode) and bool(s.st_mode & 0o111)
found = set()
# Executor directories may exist and hold data, but no programs and no executor names.
for top in EXECUTOR_DIRS:
    for d, dirs, files in os.walk(at(top)):
        for n in files + [x for x in dirs if os.path.islink(os.path.join(d, x))]:
            p = os.path.join(d, n)
            if n in names or executable(p): found.add(shown(p))
for d in search:
    for n in names:
        if os.path.lexists(os.path.join(at(d), n)): found.add(shown(os.path.join(at(d), n)))
for top in ("/opt", "/usr/local"):
    for d, dirs, files in os.walk(at(top)):
        for n in files + dirs:
            if n == "kiln": found.add(shown(os.path.join(d, n)))
result = {"executors": sorted(found - allowed), "cuenca": {}}
if os.path.isdir(at("/opt/cuenca")):
    result["cuenca"] = {n: executable(os.path.join(at("/opt/cuenca"), n)) for n in sorted(os.listdir(at("/opt/cuenca")))}
result["empty_lean"] = os.path.isdir(at("/opt/lean")) and not os.listdir(at("/opt/lean"))
print(json.dumps(result))
'''.replace("EXECUTOR_DIRS", repr(EXECUTOR_DIRS))
# The pins that deploy/runtime/sources.json holds at the built commit: no more, no less.
PIN_KEYS = {"go_version", "base_image"}
# The control release artifact: the programs of the control node, without Docker
# and without the runtime image. They come from the build of the runtime, so
# both artifacts carry one revision.
CONTROL_PROGRAMS = ("cuenca-controller", "cuenca-cache")
CONTROL_ARCHIVE = "cuenca-control.tar.gz"
ROOTFS_ARCHIVE = "rootfs.tar.zst"


def run(*args, **kwargs):
    return subprocess.run([str(a) for a in args], check=True, **kwargs)


def output(*args, **kwargs):
    return run(*args, capture_output=True, text=True, **kwargs).stdout.strip()


def sha256(path):
    with Path(path).open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def resolve_revision(repo, revision):
    """The full commit SHA to build: the named one, or the current commit of a clean checkout."""
    if revision is None:
        # Every file of the checkout must be the commit's, so that what the
        # operator sees is what the runtime holds. Ignored files are no sources.
        if output("git", "-C", repo, "status", "--porcelain", "--untracked-files=all"):
            raise ValueError("the checkout has changes or untracked files; commit them or name --revision")
        revision = output("git", "-C", repo, "rev-parse", "--verify", "HEAD^{commit}")
    if not re.fullmatch(r"[a-f0-9]{40}", revision):
        raise ValueError("source revision must be a full commit SHA")
    if output("git", "-C", repo, "rev-parse", "--verify", revision + "^{commit}") != revision:
        raise ValueError("source commit mismatch")
    return revision


def read_pins(repo, revision):
    """The runtime pins of the commit. A commit that pins other sources is of another builder."""
    pins = json.loads(output("git", "-C", repo, "show", revision + ":deploy/runtime/sources.json"))
    if not isinstance(pins, dict) or set(pins) != PIN_KEYS:
        raise ValueError("deploy/runtime/sources.json must hold exactly " + ", ".join(sorted(PIN_KEYS)))
    if not isinstance(pins["go_version"], str) or not re.fullmatch(r"go[0-9]+\.[0-9]+(\.[0-9]+)?", pins["go_version"]):
        raise ValueError("Go version pin must be an exact release such as go1.27.3")
    if not isinstance(pins["base_image"], str) or not re.fullmatch(r".+@sha256:[a-f0-9]{64}", pins["base_image"]):
        raise ValueError("base image must use a digest")
    return pins


def check_module(source, env):
    """The linker sets a symbol only when it exists, and silently ignores a wrong path."""
    module = re.search(r"^module\s+(\S+)\s*$", (source / "go/go.mod").read_text(), re.MULTILINE)
    if not module or module.group(1) != MODULE:
        raise ValueError("go/go.mod must declare the module " + MODULE)
    package = REVISION_SYMBOL.rsplit(".", 1)[0]
    if output("go", "list", "-f", "{{.ImportPath}}", "./internal/buildinfo", cwd=source / "go", env=env) != package:
        raise ValueError("the build revision package is not " + package)
    if not any(re.search(r"^var revision\b", f.read_text(), re.MULTILINE) for f in (source / "go/internal/buildinfo").glob("*.go")):
        raise ValueError("the build revision variable is missing from " + package)


def build_programs(source, revision, bin_dir, env):
    """Build the runtime programs, excluding separately released user clients."""
    # The participants of a build compare this revision.
    ldflags = "-X " + REVISION_SYMBOL + "=" + revision
    packages = output("go", "list", "./cmd/...", cwd=source / "go", env=env).splitlines()
    packages = [p for p in packages if p.rsplit("/", 1)[-1] not in CLIENT_PROGRAMS]
    run("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", str(bin_dir) + "/", *packages, cwd=source / "go", env=env)
    names = {binary.name for binary in bin_dir.iterdir()}
    if names.intersection(CLIENT_PROGRAMS):
        raise ValueError("user clients must not be included in the runtime")
    if not set(REPORTING) <= names:
        raise ValueError("the build lacks " + ", ".join(sorted(set(REPORTING) - names)))
    for binary in bin_dir.iterdir():
        # Every program comes from the one module at the one revision. With
        # -trimpath the build record omits -ldflags, and the revision is in
        # the binary only when the linker found the symbol.
        info = output("go", "version", "-m", binary, env=env)
        if not re.search(r"^\tmod\t" + re.escape(MODULE) + r"\s", info, re.MULTILINE):
            raise ValueError(binary.name + " is not a program of " + MODULE)
        if binary.name in REPORTING and revision.encode() not in binary.read_bytes():
            raise ValueError(binary.name + " does not hold the build revision")
        binary.chmod(0o755)


def write_control_archive(bin_dir, revision, destination):
    """Write the control archive from the built programs and return its record for release.json.

    The archive holds cuenca-source.json first, then bin/cuenca-controller and
    bin/cuenca-cache, and nothing else. It is deterministic: equal programs and
    an equal revision give equal bytes.
    """
    if not re.fullmatch(r"[a-f0-9]{40}", revision):
        raise ValueError("source revision must be a full commit SHA")
    programs = [Path(bin_dir) / name for name in CONTROL_PROGRAMS]
    missing = [p.name for p in programs if p.is_symlink() or not p.is_file()]
    if missing:
        raise ValueError("the build lacks the control programs " + ", ".join(missing))
    destination = Path(destination)
    if os.path.lexists(destination):
        raise FileExistsError("control archive already exists")
    source = json.dumps({"source_revision": revision}, sort_keys=True).encode() + b"\n"
    # Only a complete archive gets the final name.
    fd, temporary = tempfile.mkstemp(prefix="." + destination.name + ".", dir=destination.parent)
    try:
        with os.fdopen(fd, "wb") as out, gzip.GzipFile(fileobj=out, mode="wb", mtime=0, filename="") as stream:
            with tarfile.open(fileobj=stream, mode="w|", format=tarfile.PAX_FORMAT) as tar:
                for name, mode, data in [("cuenca-source.json", 0o644, source)] + \
                        [("bin/" + p.name, 0o755, p.read_bytes()) for p in programs]:
                    entry = tarfile.TarInfo(name)
                    entry.size, entry.mode = len(data), mode
                    entry.uid = entry.gid = entry.mtime = 0
                    entry.uname = entry.gname = ""
                    tar.addfile(entry, io.BytesIO(data))
        os.chmod(temporary, 0o644)
        os.link(temporary, destination)
    finally:
        os.unlink(temporary)
    return dict(control_file=destination.name, control_sha256=sha256(destination), control_bytes=destination.stat().st_size)


def copy_host_programs(source, destination):
    """The host programs of deploy/host that the runtime holds at /opt/cuenca/host: launch.py, software.py and their modules."""
    destination.mkdir()
    for path in sorted(Path(source).glob("*.py")):
        shutil.copyfile(path, destination / path.name)
        (destination / path.name).chmod(0o644)


def write_rootfs_archive(image, destination):
    """Write the root filesystem of the image as a zstd tar archive and return its record for release.json.

    The archive leaves out device files and pipes: the build user of a host
    unpacks it without privileges (deploy/host/software.py).
    """
    destination = Path(destination)
    container = output("docker", "create", "--network", "none", image)
    try:
        with destination.open("xb") as out:
            compress = subprocess.Popen(["zstd", "-q", "-T0", "-c"], stdin=subprocess.PIPE, stdout=out)
            export = subprocess.Popen(["docker", "export", container], stdout=subprocess.PIPE)
            try:
                with tarfile.open(fileobj=export.stdout, mode="r|") as source, \
                        tarfile.open(fileobj=compress.stdin, mode="w|", format=tarfile.PAX_FORMAT) as target:
                    for member in source:
                        if member.ischr() or member.isblk() or member.isfifo():
                            continue
                        target.addfile(member, source.extractfile(member) if member.isfile() else None)
            finally:
                export.stdout.close()
                compress.stdin.close()
                codes = export.wait(), compress.wait()
        if any(codes):
            raise ValueError("the root filesystem export failed")
    except BaseException:
        destination.unlink(missing_ok=True)
        raise
    finally:
        run("docker", "rm", "--force", container, stdout=subprocess.DEVNULL)
    return dict(rootfs_file=destination.name, rootfs_sha256=sha256(destination), rootfs_bytes=destination.stat().st_size)


def inspect_image(image, names=EXECUTOR_NAMES, allowed=()):
    """Run the probe in an image, as the image's user and without network."""
    return json.loads(output("docker", "run", "--rm", "--network", "none", "--entrypoint", "python3", image,
                             "-c", PROBE, "/", json.dumps(sorted(names)), json.dumps(sorted(allowed)), json.dumps(list(RUNTIME_PATH))))


def verify_inspection(inspection, programs):
    if inspection['executors'] or not inspection['empty_lean']:
        raise ValueError('runtime has unexpected executors or a populated /opt/lean')
    # The host programs are a directory of Python modules, not executors.
    if inspection['cuenca'] != dict({name: True for name in programs}, host=False):
        raise ValueError('/opt/cuenca differs from the built programs')


def export_git(repo, revision, dest):
    if not re.fullmatch(r"[a-f0-9]{40}", revision):
        raise ValueError("source revision must be a full commit SHA")
    if output("git", "-C", repo, "rev-parse", "--verify", revision + "^{commit}") != revision:
        raise ValueError("source commit mismatch")
    dest.mkdir()
    with tempfile.TemporaryFile() as archive:
        run("git", "-C", repo, "archive", revision, stdout=archive)
        archive.seek(0)
        with tarfile.open(fileobj=archive) as tar:
            tar.extractall(dest, filter="data")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, default=ROOT.parent, help="Cuenca Git repository; default: the one of this builder")
    parser.add_argument("--revision", help="full commit SHA to build; default: the current commit of a clean --source checkout")
    parser.add_argument("--architecture", choices=["arm64", "amd64"], required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--archive-ssh-host", help="compress on this verified Docker host before download; use the configured SSH identity")
    parser.add_argument("--remote-archive-only", action="store_true", help="keep the archive on the verified Docker host for direct worker distribution")
    parser.add_argument("--max-export-bytes", type=int, default=2 * 1024**3, help="maximum compressed remote export; reserve traffic before invoking")
    args = parser.parse_args()
    if args.archive_ssh_host and not re.fullmatch(r"[a-zA-Z0-9_.-]+@[a-zA-Z0-9_.:-]+", args.archive_ssh_host):
        parser.error("archive SSH host must be user@host")
    if args.remote_archive_only and not args.archive_ssh_host:
        parser.error("--remote-archive-only requires --archive-ssh-host")
    if args.max_export_bytes < 1:
        parser.error("export bound must be positive")
    args.output = args.output.resolve()
    args.source = args.source.resolve()
    revision = resolve_revision(args.source, args.revision)
    pins = read_pins(args.source, revision)
    env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH=args.architecture, GOTOOLCHAIN="local")
    if output("go", "env", "GOVERSION", env=env) != pins["go_version"]:
        raise ValueError("Go version differs from deploy/runtime/sources.json")
    args.output.mkdir(parents=True, exist_ok=False)
    with tempfile.TemporaryDirectory(prefix="runtime-", dir=args.output) as tmp:
        work = Path(tmp)
        source = work / "cuenca"
        export_git(args.source, revision, source)
        runtime = source / "deploy/runtime"
        check_module(source, env)
        context = work / "context"
        context.mkdir(); (context / "bin").mkdir()
        build_programs(source, revision, context / "bin", env)
        # The control archive takes the programs of this build, so it shares the runtime's revision.
        control = write_control_archive(context / "bin", revision, args.output / CONTROL_ARCHIVE)
        shutil.copyfile(runtime / "Dockerfile", context / "Dockerfile")
        copy_host_programs(source / "deploy/host", context / "host")
        # Hosts use the classic image store, where an image ID is its config digest. The containerd
        # store reports the manifest digest instead, so a pin made there never matches a host.
        if '"io.containerd.snapshotter.v1"' in output("docker", "info", "--format", "{{json .DriverStatus}}"):
            raise SystemExit("build the runtime with the classic Docker image store "
                             "(features.containerd-snapshotter=false in /etc/docker/daemon.json)")
        tag = "cuenca-runtime:build-" + os.urandom(6).hex()
        run("docker", "build", "--platform", "linux/" + args.architecture, "--build-arg", "BASE_IMAGE=" + pins["base_image"], "-t", tag, context)
        image = output("docker", "image", "inspect", "--format", "{{.Id}}", tag)
        actual_arch = output("docker", "image", "inspect", "--format", "{{.Architecture}}", image)
        if actual_arch != args.architecture:
            raise ValueError("built image architecture mismatch")
        binaries = sorted(p.name for p in (context / "bin").iterdir())
        if RETIRED & set(binaries):
            raise ValueError("the build made retired programs: " + ", ".join(sorted(RETIRED & set(binaries))))
        # The executor layer holds exactly the built programs, and the toolchain is the verified one.
        verify_inspection(inspect_image(image, EXECUTOR_NAMES | set(binaries), {"/opt/cuenca/" + n for n in binaries}),
                          binaries)
        rootfs = write_rootfs_archive(image, args.output / ROOTFS_ARCHIVE)
        archive = args.output / "runtime.tar.gz"
        if args.archive_ssh_host:
            # Compress on the Docker host. Before an export from a paid host, the caller
            # must reserve traffic for --max-export-bytes.
            remote = r'''import pathlib,tempfile,subprocess,gzip,shutil,json,os,hashlib
fd,name=tempfile.mkstemp(prefix='cuenca-runtime-',suffix='.tar.gz',dir='/var/tmp');os.close(fd)
p=pathlib.Path(name)
try:
 with gzip.open(p,'wb',compresslevel=1) as stream:
  child=subprocess.Popen(['docker','save',IMAGE],stdout=subprocess.PIPE)
  try:shutil.copyfileobj(child.stdout,stream,length=1024*1024)
  finally:child.stdout.close();code=child.wait()
  if code:raise RuntimeError('Docker archive export failed')
 if p.stat().st_size>MAXIMUM:raise RuntimeError('compressed runtime exceeds reserved export bound')
 with p.open('rb') as data: checksum=hashlib.file_digest(data,'sha256').hexdigest()
 print(json.dumps({'path':name,'bytes':p.stat().st_size,'sha256':checksum}))
except BaseException:
 p.unlink(missing_ok=True);raise
'''
            remote = remote.replace("IMAGE", repr(image)).replace("MAXIMUM", repr(args.max_export_bytes))
            exported = json.loads(output("ssh", args.archive_ssh_host, shlex.join(["python3", "-c", remote])))
            if not args.remote_archive_only:
                with archive.open("xb") as stream:
                    run("ssh", args.archive_ssh_host, shlex.join(["cat", exported["path"]]), stdout=stream)
                if archive.stat().st_size != exported["bytes"] or sha256(archive) != exported["sha256"]:
                    raise ValueError("remote runtime export differs")
                run("ssh", args.archive_ssh_host, shlex.join(["rm", "--", exported["path"]]))
        else:
            with gzip.open(archive, "wb", compresslevel=1) as stream:
                child = subprocess.Popen(["docker", "save", image], stdout=subprocess.PIPE)
                try:
                    shutil.copyfileobj(child.stdout, stream, length=1024 * 1024)
                finally:
                    child.stdout.close()
                    code = child.wait()
                if code:
                    raise ValueError("Docker archive export failed")
        release = dict(pins, cuenca_revision=revision, base_image=pins["base_image"],
                       schema=2, architecture=args.architecture, image=image,
                       archive_sha256=exported["sha256"] if args.remote_archive_only else sha256(archive),
                       archive_file=archive.name, archive_bytes=exported["bytes"] if args.remote_archive_only else archive.stat().st_size,
                       executor_check=dict(names=sorted(EXECUTOR_NAMES), directories=list(EXECUTOR_DIRS), programs=binaries),
                       **control, **rootfs)
        if args.remote_archive_only:
            release.update(archive_remote_host=args.archive_ssh_host, archive_remote_path=exported["path"], archive_bytes=exported["bytes"])
        (args.output / "release.json").write_text(json.dumps(release, indent=2) + "\n")
    print("Runtime:", args.output, "Image:", image)


if __name__ == "__main__":
    main()
