#!/usr/bin/env python3
"""Build a stock-Lake frontend with the compiler and Lake of one release."""
import argparse
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent


def build(stock, output):
    stock = stock.resolve(strict=True)
    env = {k: v for k, v in os.environ.items() if not k.startswith(("LEAN_", "LAKE_", "ELAN_"))}
    env["LEAN_SYSROOT"] = str(stock)
    lean, leanc = stock / "bin/lean", stock / "bin/leanc"
    version = subprocess.check_output([lean, "--version"], env=env, text=True)
    match = re.search(r"version (4\.\d+\.\d+(?:-rc\d+)?)", version)
    if not match or match[1] not in ("4.33.1", "4.34.1", "4.36.0", "4.37.0-rc1", "4.37.0-rc2", "4.37.0"):
        raise ValueError("unqualified Lean version: " + version.strip())
    compat = "combined" if match[1] in ("4.33.1", "4.34.1") else "current"
    output.mkdir(parents=True, exist_ok=False)
    output = output.resolve()
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        env["LEAN_PATH"] = str(work)
        shutil.copyfile(HERE / "compat" / (compat + ".lean"), work / "CuencaCompat.lean")
        modules = ("CuencaCompat", "LakeAdapter", "Driver")
        for mod in modules:
            if mod != "CuencaCompat":
                shutil.copyfile(HERE / (mod + ".lean"), work / (mod + ".lean"))
            subprocess.run([lean, "-o", mod + ".olean", "-c", mod + ".c", mod + ".lean"],
                           env=env, cwd=work, check=True)
        (output / "bin").mkdir()
        subprocess.run([leanc, "-o", output / "bin/cuenca-build-driver", *(mod + ".c" for mod in modules),
                        "-lLake", "-rdynamic"], cwd=work, env=env, check=True)
    tools = output / "libexec/cuenca-lake"
    tools.mkdir(parents=True)
    subprocess.run(["go", "build", "-trimpath", "-o", tools / "lean", "./cmd/cuenca-lake-tool"],
                   cwd=HERE.parent / "go", check=True)
    for tool in ("leanir", "leantar"):
        os.link(tools / "lean", tools / tool)
    marker = output / "share/cuenca/driver-v1"
    marker.parent.mkdir(parents=True)
    marker.write_text("1\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("stock", type=Path)
    parser.add_argument("output", type=Path, help="new directory for the files to add to stock Lean")
    args = parser.parse_args()
    build(args.stock, args.output)
