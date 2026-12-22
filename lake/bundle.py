#!/usr/bin/env python3
"""Package the Cuenca build driver with a pinned Lean release."""
import argparse
import filecmp
import hashlib
import json
import os
import re
from pathlib import Path
import stat
import subprocess
import tarfile
import tempfile


def compiler_version(root):
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("LEAN_", "LAKE_", "ELAN_", "LD_", "DYLD_"))}
    return subprocess.check_output([root.resolve() / "bin/lean", "--version"], env=env, text=True).strip()


def archive(stock, additions, output, *, alternatives=None):
    """Each installation pairs a complete Lean sysroot with driver files."""
    installations = {"default": (stock, additions)}
    for name, inputs in (alternatives or {}).items():
        if name == "default" or not re.fullmatch(r"[a-z][a-z0-9-]{0,62}", name):
            raise ValueError("invalid alternative driver ID")
        installations[name] = inputs
    for name, (root, extra) in installations.items():
        if any(output.resolve().is_relative_to(src.resolve()) for src in (root, extra)):
            raise ValueError("output archive inside an input directory")
        if name != "default" and (compiler_version(root) != compiler_version(stock)
                                  or not filecmp.cmp(root / "bin/lean", stock / "bin/lean", shallow=False)):
            raise ValueError("different Lean compilers")
        if (extra / "share/cuenca/driver-v1").read_bytes() != b"1\n":
            raise ValueError("missing driver-v1 marker")
        required = [extra / "bin/cuenca-build-driver"]
        if name == "default":
            required.extend(extra / "libexec/cuenca-lake" / tool for tool in ("lean", "leanir", "leantar"))
        if any(not path.is_file() or not os.access(path, os.X_OK) for path in required):
            raise ValueError("missing driver executable or helper")
        for item in extra.rglob("*"):
            original = root / item.relative_to(extra)
            if item.is_symlink() or original.is_symlink() or (original.exists() and not
                    (item.is_dir() and original.is_dir())):
                raise ValueError("driver would overwrite an upstream file")

    def metadata(member):
        member.uid = member.gid = member.mtime = 0
        member.uname = member.gname = ""
        return member

    def add(tar, name, root, extra):
        prefix = Path("lean") / name

        def shared(member):
            # Hard-link identical files in the same archive. Each sysroot
            # can still be mounted on its own in a build sandbox.
            if name != "default" and member.isreg():
                rel = Path(member.name).relative_to(prefix)
                original = stock / rel
                if (original.is_file() and not original.is_symlink()
                        and stat.S_IMODE(original.stat().st_mode) == stat.S_IMODE(member.mode)
                        and filecmp.cmp(original, root / rel, shallow=False)):
                    member.type = tarfile.LNKTYPE
                    member.linkname = str(Path("lean/default") / rel)
                    member.size = 0
            return metadata(member)

        tar.add(root, arcname=str(prefix), filter=shared)
        for path in sorted(extra.rglob("*")):
            rel = path.relative_to(extra)
            if path.is_dir() and (root / rel).is_dir():
                continue
            tar.add(path, arcname=str(prefix / rel), recursive=False, filter=metadata)

    with output.open("xb") as dest, subprocess.Popen(
            ["zstd", "-q", "-T4", "-c"], stdin=subprocess.PIPE, stdout=dest) as proc:
        with proc.stdin, tarfile.open(mode="w|", fileobj=proc.stdin, format=tarfile.PAX_FORMAT) as tar:
            for name, (root, extra) in installations.items():
                add(tar, name, root, extra)
        if proc.wait() != 0:
            raise RuntimeError("zstd failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stock", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    from build import build
    with tempfile.TemporaryDirectory(dir=args.output.parent) as tmp:
        files = Path(tmp) / "driver"
        build(args.stock, files)
        compressed = Path(tmp) / "bundle.tar.zst"
        archive(args.stock, files, compressed)
        with compressed.open("rb") as data:
            digest = hashlib.file_digest(data, "sha256").hexdigest()
        if args.output.exists():
            raise FileExistsError(args.output)
        compressed.rename(args.output)
        print(json.dumps({"sha256": digest, "bytes": args.output.stat().st_size}))


if __name__ == "__main__":
    main()
