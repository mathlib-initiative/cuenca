#!/usr/bin/env bash
# Real Lean: repository recipes -> concurrent builds -> matching local outputs.
# Use an unpacked driver sysroot and the stock Lake it ships.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
TC="${PREP_TOOLCHAIN_ROOT:?set PREP_TOOLCHAIN_ROOT to the driver sysroot}"
TC="$(cd "$TC" && pwd -P)"
[[ "$TC" == */default ]] || { echo "Expected a bundle default sysroot" >&2; exit 1; }
RUN="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/lake-recipe-e2e.XXXXXX")" && pwd -P)"
BIN="$RUN/bin"
PIDS=()
cleanup() { for p in "${PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done; wait 2>/dev/null || true; }
trap cleanup EXIT
fail() { echo "FAIL: $* (workdir: $RUN)"; exit 1; }
mkdir -p "$BIN" "$RUN/source" "$RUN/dep"
if [ -n "${CUENCA_BIN:-}" ]; then
  cp "$CUENCA_BIN"/{cuenca-prep,cuenca-build,cuenca-workspace,worker,stub} "$BIN/"
else
  (cd "$HERE/../go" && go build -o "$BIN" ./cmd/...)
fi
cat > "$RUN/source/lakefile.lean" <<'EOF'
import Lake
open Lake DSL
package recipe
require dep from "../dep"
@[default_target]
lean_lib Main
EOF
cat > "$RUN/dep/lakefile.toml" <<'EOF'
name = "dep"
[[lean_lib]]
name = "Dep"
EOF
write_sources() {
  local value="$1" asset="$2"
  echo "def depValue : Nat := $value" > "$RUN/dep/Dep.lean"
  cat > "$RUN/source/Main.lean" <<EOF
import Dep
import Lean
def mainValue := depValue + 1
example : mainValue = $((value+1)) := rfl
def assetText : String := include_str "asset.txt"
EOF
  echo "$asset" > "$RUN/source/asset.txt"
}
write_sources 7 base
for role in source dep; do echo "$TC" > "$RUN/$role/lean-toolchain"; done
(cd "$RUN/source" && "$TC/bin/lake" update) > "$RUN/update.log" 2>&1 \
  || { tail -20 "$RUN/update.log"; fail 'resolve dependencies'; }
for role in source dep; do
  echo '.lake/' > "$RUN/$role/.gitignore"
  git -C "$RUN/$role" init -q
  git -C "$RUN/$role" add .
  git -C "$RUN/$role" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm base
  git -C "$RUN/$role" remote add origin "file://$RUN/$role"
done
TOOLCHAIN_SHA256="$(printf 'recipe fixture: %s' "$("$TC/bin/lean" --version)" | shasum -a 256 | cut -d' ' -f1)"
for attempt in a b; do
  value=11
  if [ "$attempt" = b ]; then value=23; fi
  write_sources "$value" "captured-asset-$attempt"
  "$BIN/cuenca-prep" capture --format git-recipe-v2 --source "$RUN/source" \
    --output "$RUN/recipe-$attempt.tar" > "$RUN/recipe-$attempt.digest"
  # The baseline builds the same recipe with a workspace manager of its own.
  printf '{"version":1,"attempt_id":"baseline-%s","participant_id":"head","source":{"format":"git-recipe-v2","location":"%s","sha256":"%s"},"cache_key":"local-fixture","toolchain_sha256":"%s","toolchain_root":"%s"}' \
    "$attempt" "$RUN/recipe-$attempt.tar" "$(cat "$RUN/recipe-$attempt.digest")" "$TOOLCHAIN_SHA256" "$TC" > "$RUN/baseline-$attempt.json"
  description="$("$BIN/cuenca-workspace" prepare --state "$RUN/baseline-workspaces" --source-format git-recipe-v2 \
    --request "$RUN/baseline-$attempt.json" | python3 -c 'import json, sys; print(json.load(sys.stdin)["description_file"])')"
  ln -s "$(dirname "$description")" "$RUN/baseline-$attempt"
  env -u LAKE_WRAPPED_EXEC LAKE_ARTIFACT_CACHE=false LAKE_RESTORE_ARTIFACTS=false \
    "$BIN/cuenca-prep" build --workspace-file "$description" \
    > "$RUN/baseline-$attempt.log" 2>&1 \
    || { tail -30 "$RUN/baseline-$attempt.log"; fail "baseline $attempt"; }
done
# Change the live tree after both captures. Neither attempt may use these bytes.
write_sources 99 later-live-edit
for attempt in a b; do
  "$BIN/cuenca-build" --source-format git-recipe-v2 --state "$RUN/workspaces" \
    --result "$RUN/result-$attempt" --bundle "$RUN/recipe-$attempt.tar" \
    --digest "$(cat "$RUN/recipe-$attempt.digest")" --attempt-id "recipe-$$-$attempt" \
    --toolchain-root "$(dirname "$TC")" --cache-key local-fixture --toolchain-sha256 "$TOOLCHAIN_SHA256" --workers 2 --slots 1 \
    > "$RUN/result-$attempt.log" 2>&1 &
  PIDS+=("$!")
done
for pid in "${PIDS[@]}"; do
  wait "$pid" || { tail -n 30 "$RUN"/result-*.log; fail 'concurrent recipe build'; }
done
PIDS=()
for attempt in a b; do
  mkdir "$RUN/outputs-$attempt"
  tar -xf "$RUN/result-$attempt/artifacts.tar" -C "$RUN/outputs-$attempt"
done
python3 - "$RUN" <<'PY'
import hashlib, json, pathlib, sys
root = pathlib.Path(sys.argv[1])
def hashes(directory):
    suffixes = ('.olean', '.ilean', '.olean.server', '.olean.private', '.ir', '.ir.sig', '.c')
    return {str(p.relative_to(directory)): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in directory.rglob('*') if p.is_file() and p.name.endswith(suffixes)}
report = {'passed': True, 'builds': {}}
for attempt in ('a', 'b'):
    result = json.loads((root / f'result-{attempt}/result.json').read_text())
    assert result['state'] == 'succeeded' and result['cleanup'] and result['remote_jobs'] >= 2, result
    expected = hashes(root / f'baseline-{attempt}/workspace/.lake')
    actual = hashes(root / f'outputs-{attempt}')
    assert expected and expected == actual, (attempt, expected, actual)
    marker = f'captured-asset-{attempt}'.encode()
    assert marker in (root / f'outputs-{attempt}/build/lib/lean/Main.olean').read_bytes()
    for handle in result['handles']:
        record = json.loads((root / 'workspaces' / 'released' / handle / 'record.json').read_text())
        assert record['state'] == 'released', record
        assert not (root / 'workspaces' / handle / 'data').exists()
    report['builds'][attempt] = result
    report['builds'][attempt]['artifact_hashes'] = actual
assert report['builds']['a']['artifact_hashes'] != report['builds']['b']['artifact_hashes']
assert any((root / 'workspaces/git-mirrors').glob('*/HEAD'))
(root / 'verification.json').write_text(json.dumps(report, indent=2) + '\n')
print('RECIPE E2E: PASSED (two concurrent dirty snapshots, remote compilation, matching local artifacts, asset delivery, released workspaces).')
PY
# Stock Lake can build this project. The driver must reject the dynamic
# prerequisite before submitting any work and report the specific reason.
mkdir "$RUN/unsupported"
cat > "$RUN/unsupported/lakefile.lean" <<'EOF'
import Lake
open Lake DSL
package generated
input_file asset where
  path := "asset.txt"
@[default_target]
lean_lib Main where
  needs := #[asset]
EOF
echo 'def foo := 1' > "$RUN/unsupported/Main.lean"
echo test > "$RUN/unsupported/asset.txt"
(cd "$RUN/unsupported" && LEAN_SYSROOT="$TC" "$TC/bin/lake" build) > "$RUN/stock-needs.log" 2>&1 \
  || fail 'stock build with a generated prerequisite'
if (cd "$RUN/unsupported" && TMPDIR="$RUN" LEAN_SYSROOT="$TC" \
    "$TC/bin/cuenca-build-driver" "" "" -- Main) > "$RUN/driver-needs.log" 2>&1; then
  fail 'accepted a generated prerequisite'
fi
grep -Fq 'unsupported generated prerequisites for Main' "$RUN/driver-needs.log" \
  || fail 'missing prerequisite diagnostic'
echo "PASS: generated prerequisite reported by Lake"
echo "Evidence: $RUN/verification.json"
