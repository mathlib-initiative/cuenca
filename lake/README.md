# Lake driver

Cuenca ships the Lake driver as its `default` [build frontend](../go/docs/BUILD-FRONTEND.md).
The driver links against the Lake libraries in the Lean release named in
`lean-toolchain`. See
[Lake integration](SEMANTICS.md) for the assumptions to check on each release.

## Design

The driver asks Lake for jobs. Lake checks traces and decides whether to
reuse an artifact, restore it from the cache or run a command. Cuenca
publishes the results in Lake's native cache format.

- [LakeAdapter.lean](LakeAdapter.lean) loads the workspace, resolves the
  requested targets through Lake and requests imports and output jobs.
- [Driver.lean](Driver.lean) orders ready modules by the longest remaining
  dependency path. It respects the compiler budget for full and named
  builds. Archive jobs can overlap with compilation of importers.
- The [tool adapters](../go/cmd/cuenca-lake-tool/) describe each command
  and its files to the [stub](../go/docs/SPEC.md#1-participants). The
  worker runs the original upstream tools. Extraction runs on the head.

Keep release-specific knowledge in the [Lake integration](SEMANTICS.md).
The scheduler needs dependency and completion information. The executor
needs declared files and commands. An [alternative frontend](../go/docs/BUILD-FRONTEND.md)
can implement that interface without using these adapters.

## Contracts and limits

A normal native build records changed root modules. A retry with imported
partial results also records restored root modules. The regular service
publication policy applies, including its restrictions on sessions and
patches. See [frontend compatibility](../go/docs/BUILD-FRONTEND.md#compatibility)
before sharing a cache between frontends.

Use the Lake driver for source-defined Lean libraries and module targets with
ordinary Lean options. It supports `--wfail`, module-system imports, deferred
IR on current pins and multiple packages. The supported subset excludes
generated root prerequisites, precompiled libraries, plugins, extra
compiler arguments, custom facets and executable targets.
The driver rejects some unsupported requests. It cannot detect every
dynamic dependency in an arbitrary Lake configuration. Qualify the
project's actual preparation, cache and targets before enabling it.

The [build script](build.py) lists the supported source versions. Each
pin needs its own binary.

## Package a pin

On a native Linux builder, unpack and verify the official Lean release for
the pin and architecture. Use Python 3.11+, zstd, a C compiler and the Go
toolchain required by `go/go.mod`. From the Cuenca repository root, run:

```sh
python3 -B lake/bundle.py --stock /build/upstream --output /build/cuenca.tar.zst
```

The archive contains `lean/default/`, a complete sysroot with the driver,
its three executable tool adapters and the protocol marker. Record the
printed SHA-256 and byte count in the [toolchain table](../docs/operators/releases.md#toolchain-archives).
Record the upstream Lean commit and keep the matching Cuenca revision
with your build receipt. Rebuild the archive for each pin, architecture
and driver change.

## Test an installed archive

Run on Linux as a build user in an isolated test environment. Use a
verified, unpacked archive. Set `bundle` to its `lean/` directory,
`runtime` to the unpacked Cuenca runtime root and `bwrap` to the
non-setuid Bubblewrap executable (0.10 or later, with `--overlay-src`
and `--overlay`). Use absolute paths. Enable user namespaces and use a
temporary filesystem that permits unprivileged OverlayFS mounts.
Run from the Cuenca repository root.

If you built the runtime in `build/runtime`, use the host installer’s
unpacker as the build user. It prepares the empty mount points that
Bubblewrap needs, including `/state`. Keep the same shell for the tests.

```sh
runtime=$(mktemp -d)/rootfs
python3 -B - build/runtime/rootfs.tar.zst "$runtime" <<'PYTHON'
from pathlib import Path
import sys
from deploy.host.software import unpack_runtime
unpack_runtime(Path(sys.argv[1]), Path(sys.argv[2]))
PYTHON
```

Run the tests with `bundle`, `runtime` and `bwrap` set as above.

```sh
set -eu
scratch=$(mktemp -d)
export CUENCA_TEST_BUNDLE="$bundle" CUENCA_TEST_LEAN="$bundle"
export CUENCA_NATIVE_EXECUTOR_ROOTFS="$runtime" CUENCA_NATIVE_EXECUTOR_BWRAP="$bwrap"
export CUENCA_TEST_RUNTIME="$runtime" CUENCA_TEST_BWRAP="$bwrap"
export CUENCA_TEST_STUB="$scratch/stub" CUENCA_TEST_WORKER="$scratch/worker"
export CUENCA_TEST_PACKS="$scratch/packs"
mkdir "$CUENCA_TEST_PACKS"
frontends="default ${CUENCA_TEST_ALTERNATE:-}"
cd go
go build -o "$CUENCA_TEST_STUB" ./cmd/stub
go build -o "$CUENCA_TEST_WORKER" ./cmd/worker
for name in $frontends; do
  CUENCA_TEST_FRONTEND="$name" go test -count=1 -run '^TestNativePreparation$' ./internal/preparation
done
CUENCA_TEST_EXAMPLE="$(cd ../examples/lean-library && pwd)" go test -count=1 -run '^TestInstalledFrontends$' ./internal/buildrun
go test -count=1 -run '^TestInstalledPublication$' ./internal/cacheservice
```

Each frontend uses two loopback worker services. The publisher checks each
stored pack against its input in an in-memory object store. To test another
installed frontend, export `CUENCA_TEST_ALTERNATE` with its ID before running
the commands. The tests compare canonical maps and exercise both restore
directions. On a 4.37 pin, run this additional check from `go/` to verify
a restore that regenerates deferred IR.

```sh
CUENCA_TEST_ALTERNATE= CUENCA_TEST_PACKS= CUENCA_TEST_DEFERRED=1 go test -count=1 -run '^TestInstalledFrontends$' ./internal/buildrun
```

The test leaves the binaries and packs under `$scratch` for inspection.
Remove that directory after the check.
