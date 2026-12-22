#!/usr/bin/env bash
# Native end-to-end test. The installed Lake driver and Lean build a small
# multi-module project through cuenca-build, which runs the coordinator, the
# stub and 2 worker processes. Each worker has a workspace root of its own, so
# the workers must translate paths. The test then compares the artifacts
# byte-for-byte with a plain (non-distributed) build.
#
# The test checks the contract between Lake and the stub without Docker or
# mathlib. It is also the only end-to-end check of the deferred `leanir` job
# (a module with compiler.postponeCompile). When the manifest schema, the path
# translation or the artifact flow is wrong, phase 3 fails (a job that no
# worker runs fails the build) or phase 5 finds different bytes.
#
# The script runs Lake with a toolchain directory of its own: links to the
# Lean installation, the driver and wrappers for bin/lean
# and bin/leanir. A wrapper keeps a copy of each setup file that a job reads,
# then runs the real program. The build releases its worker workspaces at
# its end; the copies let phase 4 check what the workers read.
#
# Prerequisites:
#   - PREP_TOOLCHAIN_ROOT points to the unpacked default driver sysroot
#   - Git and Python 3
#   - CUENCA_BIN can name a directory with cuenca-prep, cuenca-build,
#     cuenca-workspace, worker and stub; otherwise the script builds them
set -uo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
GO_DIR="$(cd "$HERE/../go" && pwd)"
LEAN_ROOT="$(cd "${PREP_TOOLCHAIN_ROOT:?set PREP_TOOLCHAIN_ROOT to the driver sysroot}" && pwd -P)"
LAKE="$LEAN_ROOT/bin/lake"
# Lake writes canonical paths, so every root must be canonical too. On macOS,
# $TMPDIR is below /var, a link to /private/var; pwd -P resolves it.
NAT="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/lake-native-e2e.XXXXXX")" && pwd -P)"
BIN="$NAT/bin"
LOGS="$NAT/logs"
TC="$NAT/toolchain/default"
STATE="$NAT/workspaces"
OBSERVED="$NAT/observed"

fail() { echo "FAIL: $*"; echo "  (workdir kept: $NAT)"; exit 1; }
pass() { echo "PASS: $*"; }

[ -x "$LEAN_ROOT/bin/cuenca-build-driver" ] || fail "missing build driver"
mkdir -p "$BIN" "$LOGS" "$OBSERVED"
echo "[native-e2e] building binaries into $BIN"
if [ -n "${CUENCA_BIN:-}" ]; then
  cp "$CUENCA_BIN"/{cuenca-prep,cuenca-build,cuenca-workspace,worker,stub} "$BIN/" || fail "copy binaries"
else
  (cd "$GO_DIR" && go build -o "$BIN" ./cmd/...) || fail "go build"
fi

# The project template has a chain and a diamond of imports, with a transitive
# import: C imports only B, and Lean needs A's olean to load it.
TPL="$NAT/tpl"
mkdir -p "$TPL/Dtest"
cat > "$TPL/lakefile.toml" <<EOF
name = "dtest"
defaultTargets = ["Dtest", "Mode", "Delayed"]

[[lean_lib]]
name = "Dtest"

[[lean_lib]]
name = "Mode"

[[lean_lib]]
name = "Delayed"
leanOptions = { compiler.postponeCompile = true }
EOF
cat > "$TPL/Dtest/A.lean" <<'EOF'
def aVal : Nat := 41
theorem aThm : aVal = 41 := rfl
EOF
cat > "$TPL/Dtest/B.lean" <<'EOF'
import Dtest.A
def bVal : Nat := aVal + 1
theorem bThm : bVal = 42 := rfl
EOF
cat > "$TPL/Dtest/C.lean" <<'EOF'
import Dtest.B
-- bThm's statement mentions aVal: loading C's deps requires A.olean
-- transitively even though C never imports A directly.
def cVal : Nat := bVal * 2
theorem cThm : cVal = 84 := rfl
EOF
cat > "$TPL/Dtest/D.lean" <<'EOF'
import Dtest.A
def dVal : Nat := aVal - 1
EOF
cat > "$TPL/Dtest/E.lean" <<'EOF'
import Dtest.C
import Dtest.D
def eVal : Nat := cVal + dVal
theorem eThm : eVal = 124 := rfl
EOF
cat > "$TPL/Dtest.lean" <<'EOF'
import Dtest.A
import Dtest.B
import Dtest.C
import Dtest.D
import Dtest.E
EOF
cat > "$TPL/Mode.lean" <<'EOF'
module
public def moduleValue : Nat := 7
EOF
cat > "$TPL/Delayed.lean" <<'EOF'
module
import Mode
public def delayedValue : Nat := moduleValue + 1
EOF

# Resolve the Lean installation of the toolchain pin (one host for all roles).
LEAN_BIN_DIR="$LEAN_ROOT/bin"
# Keep the driver executable and marker inside the test installation.
mkdir -p "$TC/bin" "$TC/share/cuenca"
cp "$LEAN_ROOT/share/cuenca/driver-v1" "$TC/share/cuenca/"
for item in "$LEAN_ROOT"/share/*; do
  [ "$(basename "$item")" = cuenca ] || ln -s "$item" "$TC/share/$(basename "$item")"
done
for item in "$LEAN_ROOT"/*; do
  case "$(basename "$item")" in bin|share) continue ;; esac
  ln -s "$item" "$TC/$(basename "$item")"
done
for item in "$LEAN_ROOT"/bin/*; do
  name="$(basename "$item")"
  case "$name" in
    cuenca-build-driver) cp "$item" "$TC/bin/$name" ;;
    lake) ln -s "$LAKE" "$TC/bin/lake" ;;
    lean|leanir)
      cat > "$TC/bin/$name" <<EOF
#!/bin/sh
# Keep the job directory and a copy of each setup file, then run $name.
for arg in "\$@"; do
  case "\$arg" in
    --setup=*) setup="\${arg#--setup=}" ;;
    *.setup.json|*.irsetup.json) setup="\$arg" ;;
    *) continue ;;
  esac
  record="\$(mktemp "$OBSERVED/job.XXXXXX")" || exit 70
  pwd -P > "\$record.dir"
  find "\$PWD/.lake/dist/closures" -name '*.json' 2>/dev/null | wc -l > "\$record.nodes"
  cp "\$setup" "\$record.\${setup##*/}" || exit 70
done
exec "$item" "\$@"
EOF
      chmod +x "$TC/bin/$name" ;;
    *) ln -s "$item" "$TC/bin/$name" ;;
  esac
done
[ -x "$TC/bin/lake" ] || fail "no lake in the toolchain directory"
echo "$TC" > "$TPL/lean-toolchain"
echo "[native-e2e] lean: $LEAN_BIN_DIR/lean"
echo "[native-e2e] lake: $LAKE"
echo "[native-e2e] toolchain directory: $TC"

SHA256=(shasum -a 256)
command -v shasum >/dev/null || SHA256=(sha256sum)

hash_build() { # $1: a Lake build directory → sha256 of every build artifact, path-relative
  (cd "$1" 2>/dev/null && find . -type f \( -name '*.olean' -o -name '*.olean.server' -o -name '*.olean.private' -o -name '*.ir' -o -name '*.ir.sig' -o -name '*.c' \) -print0 \
    | sort -z | xargs -0 "${SHA256[@]}" 2>/dev/null)
}
local_lake() { # $1: project dir, then lake arguments; plain lake with the same toolchain
  local dir="$1"
  shift
  (cd "$dir" && env -u LAKE_WRAPPED_EXEC LEAN_SYSROOT="$TC" PATH="$TC/bin:$PATH" \
    LEAN_PATH= LEAN_SRC_PATH= LAKE_ARTIFACT_CACHE=false "$TC/bin/lake" "$@")
}
local_build() { # $1: project dir
  local_lake "$1" build
}
with_mode() { # $1: new project dir, $2: value of moduleValue
  cp -R "$TPL" "$1"
  sed "s/:= 7/:= $2/" "$TPL/Mode.lean" > "$1/Mode.lean"
}

echo "=== phase 1: baseline (plain lake build, no wrapping) ==="
cp -R "$TPL" "$NAT/baseline"
local_build "$NAT/baseline" >"$LOGS/baseline.log" 2>&1 || { tail -5 "$LOGS/baseline.log"; fail "baseline build"; }
BASE_HASHES="$(hash_build "$NAT/baseline/.lake/build")"
[ -n "$BASE_HASHES" ] || fail "baseline produced no artifacts"
pass "baseline build ($(echo "$BASE_HASHES" | wc -l | tr -d ' ') artifacts)"

echo "=== phase 2: capture the sources as Git recipes ==="
# The recipes name a commit of this repository and carry the uncommitted files.
SRC="$NAT/source"
cp -R "$TPL" "$SRC"
local_lake "$SRC" update >"$LOGS/update.log" 2>&1 || { tail -5 "$LOGS/update.log"; fail "lake update"; }
echo '.lake/' > "$SRC/.gitignore"
git -C "$SRC" init -q
git -C "$SRC" add .
git -C "$SRC" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm base
git -C "$SRC" remote add origin "file://$SRC"
capture() { # $1: name, $2: value of moduleValue
  sed "s/:= 7/:= $2/" "$TPL/Mode.lean" > "$SRC/Mode.lean"
  "$BIN/cuenca-prep" capture --format git-recipe-v2 --source "$SRC" \
    --output "$NAT/recipe-$1.tar" > "$NAT/recipe-$1.digest" 2>"$LOGS/capture-$1.log" \
    || { cat "$LOGS/capture-$1.log"; fail "capture $1"; }
}
capture a 7
capture b 11
TOOLCHAIN_SHA256="$(printf 'native fixture: %s' "$("$TC/bin/lean" --version)" | "${SHA256[@]}" | cut -d' ' -f1)"
pass "recipes captured"

build() { # $1: result name, $2: recipe name, then extra cuenca-build arguments
  local name="$1" recipe="$2"
  shift 2
  "$BIN/cuenca-build" --source-format git-recipe-v2 --state "$STATE" --result "$NAT/result-$name" \
    --bundle "$NAT/recipe-$recipe.tar" --digest "$(cat "$NAT/recipe-$recipe.digest")" \
    --attempt-id "native-$name-$$" --toolchain-root "$NAT/toolchain" --cache-key local-fixture --toolchain-sha256 "$TOOLCHAIN_SHA256" \
    --workers 2 --slots 2 "$@" >"$LOGS/build-$name.log" 2>&1
}
result() { # $1: result name, $2: Python expression over the result r
  python3 -I -c 'import json, sys; r = json.load(open(sys.argv[1])); print(eval(sys.argv[2]))' \
    "$NAT/result-$1/result.json" "$2"
}
workspace_of() { # $1: handle → the workspace directory of its workspace description
  "$BIN/cuenca-workspace" inspect --state "$STATE" --handle "$1" --source-format git-recipe-v2 \
    | python3 -I -c 'import json, os, sys
record = json.load(sys.stdin)
description = json.load(open(record["description_file"]))
print(os.path.join(os.path.dirname(record["description_file"]), description["workspace"]))'
}

echo "=== phase 3: distributed lake build through cuenca-build ==="
build a a --output head || { tail -15 "$LOGS/build-a.log" "$NAT/result-a/stub.log"; fail "distributed build"; }
[ "$(result a "r['state']")" = succeeded ] || fail "build a: $(cat "$NAT/result-a/result.json")"
pass "distributed lake build succeeded"

echo "=== phase 4: verify the work actually ran on workers ==="
JOBS_DONE="$(result a "r['remote_jobs']")"
[ "$JOBS_DONE" -ge 9 ] || fail "expected >=9 remote jobs (including leanir), the build counted $JOBS_DONE"
[ -s "$NAT/result-a/faults.log" ] && fail "a job ended with an executor error: $(head -1 "$NAT/result-a/faults.log")"
pass "$JOBS_DONE jobs ran remotely (0 executor faults)"

HEAD_HANDLE="$(result a "r['handles'][0]")"
WORKER_HANDLES="$(result a "' '.join(r['handles'][1:])")"
HEAD_WORKSPACE="$(workspace_of "$HEAD_HANDLE")" || fail "inspect the head workspace"
# On one host, an untranslated setup file can accidentally read the head's
# artifacts. Check both elaboration and deferred-codegen setup files explicitly.
python3 -I - "$OBSERVED" "$STATE" "$HEAD_HANDLE" "$WORKER_HANDLES" <<'PY' || fail "worker setup files"
import json, pathlib, sys
observed, state, head, workers = sys.argv[1:]
state, workers = pathlib.Path(state), workers.split()
jobs = {w: [] for w in workers}
for record in pathlib.Path(observed).glob("job.??????.dir"):
    directory = record.read_text().strip()
    owner = [w for w in workers if directory.startswith(f"{state / w}/")]
    if not owner:
        continue  # the plain local builds
    stem = record.name[:-len(".dir")]
    nodes = int(record.with_name(stem + ".nodes").read_text())
    for copy in record.parent.glob(stem + ".*.json"):
        jobs[owner[0]].append((copy.name[len(stem) + 1:], copy.read_text(), nodes))
setups = [s for js in jobs.values() for s in js]
assert setups, "no worker job read a setup file (are the wrappers in use?)"
for name, text, _ in setups:
    assert f"{state / head}/" not in text, f"worker setup retains a head path: {name}"
assert any(name.endswith(".irsetup.json") for name, _, _ in setups), "no worker ran a deferred leanir job"
# Lake wrote closure nodes on the head, the stub sent them to the workers,
# and the workers filled the setup files of modules without the module system.
# Dtest.E imports two modules, so its filled map holds every
# transitively imported Dtest module.
for worker, js in jobs.items():
    if js:
        assert any(nodes > 0 for _, _, nodes in js), f"worker {worker} holds no closure nodes"
filled = 0
for worker, js in jobs.items():
    for name, text, _ in js:
        if name == "E.setup.json":
            arts = json.loads(text)["importArts"]
            assert all(m in arts for m in ("Dtest.A", "Dtest.B", "Dtest.C", "Dtest.D")), \
                f"worker {worker} setup for Dtest.E was not filled from the closure"
            assert f"{state / worker}/" in text, f"worker {worker} filled setup lacks worker paths"
            filled = 1
assert filled, "no worker ran Dtest.E"
print(f"{len(setups)} worker setup files; jobs per worker: " + ", ".join(str(len(js)) for js in jobs.values()))
PY
pass "worker setup files contain no head artifact paths; a worker ran the deferred leanir job"

[ -s "$HEAD_WORKSPACE/.lake/dist/closures/dtest/Dtest/E.json" ] || fail "head has no closure node for Dtest.E"
grep -q 'schema=2' "$NAT/result-a/stub.log" || fail "stub log carries no schema=2 jobs"
pass "closure nodes on head and workers; setup files filled with worker paths"

echo "=== phase 5: artifacts byte-identical to baseline ==="
HEAD_HASHES="$(hash_build "$HEAD_WORKSPACE/.lake/build")"
if [ "$BASE_HASHES" != "$HEAD_HASHES" ]; then
  diff <(echo "$BASE_HASHES") <(echo "$HEAD_HASHES") | head -20
  fail "artifact mismatch vs baseline"
fi
pass "all artifacts byte-identical to the non-distributed build"

echo "=== phase 6: release the retained head ==="
"$BIN/cuenca-workspace" release --state "$STATE" --handle "$HEAD_HANDLE" --source-format git-recipe-v2 \
  >"$LOGS/release-head.log" 2>&1 || { cat "$LOGS/release-head.log"; fail "release the head"; }
pass "the retained head was released"

archive_hashes() { # $1: result name → hashes of the artifacts in its archive
  mkdir -p "$NAT/outputs-$1"
  tar -xf "$NAT/result-$1/artifacts.tar" -C "$NAT/outputs-$1" || return 1
  hash_build "$NAT/outputs-$1/build"
}

# Each build receives its sources once, before its workers start. The
# recipes carry edited files on top of one commit.
echo "=== phase 7: simultaneous builds with different uncommitted sources ==="
with_mode "$NAT/baseline-b" 11
local_build "$NAT/baseline-b" >"$LOGS/baseline-b.log" 2>&1 || fail "baseline B"
build concurrent-a a & A_PID=$!
build concurrent-b b & B_PID=$!
wait "$A_PID" || fail "concurrent build A"
wait "$B_PID" || fail "concurrent build B"
[ "$(archive_hashes concurrent-a)" = "$BASE_HASHES" ] || fail "build A contamination"
B_HASHES="$(hash_build "$NAT/baseline-b/.lake/build")"
[ "$(archive_hashes concurrent-b)" = "$B_HASHES" ] || fail "build B contamination"
pass "concurrent builds match their separate local baselines"

echo "=== phase 8: a live edit creates a fresh build ==="
with_mode "$NAT/baseline-c" 31
local_build "$NAT/baseline-c" >"$LOGS/baseline-c.log" 2>&1 || fail "baseline C"
capture c 31
build next-edit c || fail "next edit"
[ "$(archive_hashes next-edit)" = "$(hash_build "$NAT/baseline-c/.lake/build")" ] || fail "stale result after edit"
[ "$(hash_build "$NAT/outputs-concurrent-b/build")" = "$B_HASHES" ] || fail "old snapshot changed"
pass "new edit uses its own snapshot while the previous outputs stay unchanged"

echo
echo "NATIVE E2E: ALL PHASES PASSED  (workdir: $NAT)"
