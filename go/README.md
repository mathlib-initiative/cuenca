# Cuenca Go code

Start with the [cluster architecture](../docs/architecture.md) for the
request lifecycle. The [Go code map](docs/ARCHITECTURE.md#programs) links
each command in `cmd/` to its packages in `internal/`. The gRPC protocol
and generated bindings live in `proto/`.

## Documents

| Document | Defines |
| --- | --- |
| [ARCHITECTURE.md](docs/ARCHITECTURE.md) | Programs, packages, composition and execution assumptions. |
| [Service contracts](docs/SERVICE-CONTRACTS.md) | Ownership, interfaces, compatibility and sandbox rules. |
| [Build frontend](docs/BUILD-FRONTEND.md) | Frontend selection, executable interface and output requirements. |
| [Build request API](docs/REQUEST-API.md) | Public routes, patches, sessions, errors and stable results. |
| [Request controller](docs/CONTROLLER.md) | Preparation, placement, machine changes and private routes. |
| [Request state](docs/REQUEST-STORE.md) | Retries, releases, recovery, retention and build records. |
| [Host API](docs/HOST-API.md) | Host permissions, operations, attempts and results. |
| [Cache finalization](docs/FINALIZATION.md) | Evidence, deadlines, acknowledgment and recovery. |
| [AUTH.md](docs/AUTH.md) | The GitHub login routes (`/v1/auth`) of the controller. |
| [WORKSPACE-MANAGER.md](docs/WORKSPACE-MANAGER.md) | The workspace manager, templates, the workspace description and the host service's workers. |
| [PREPARATION.md](docs/PREPARATION.md) | The `git-recipe-v2` source format, capture, patched sources and reconstruction. |
| [BUILDS.md](docs/BUILDS.md) | One build: options, start, outcome, cleanup, result directory. |
| [SPEC.md](docs/SPEC.md) | The stub, the coordinator and the worker: RPCs, artifact endpoints, one job. |
| [LAKE-CONTRACT.md](docs/LAKE-CONTRACT.md) | The manifest that the tool adapter sends to the stub (schema 2) and its closure nodes. |
| [NATIVE_CACHE.md](docs/NATIVE_CACHE.md) | Native Lake cache reads, output maps, the cache outbox and publication. |
| [WORKER-INPUT-CACHE.md](docs/WORKER-INPUT-CACHE.md) | The optional cache of verified inputs on workers. |

## Build and test

The module needs Go 1.27 (`go.mod`). The CI checks and the runtime image use
Go 1.27.3 (`../deploy/runtime/sources.json`). Run these commands from `go/`:

```sh
export GOTOOLCHAIN=go1.27.3
go build -o ./build/ ./cmd/...
go test ./...
go test -race ./...
go vet ./...
go fix -diff ./...
gofmt -l .
```

`go build` writes the programs to `build/`, which Git ignores. A release
build sets the Cuenca revision at link time with
`-ldflags "-X github.com/mathlib-initiative/cuenca/go/internal/buildinfo.revision=<commit>"`.

After a change to `proto/cuenca.proto`, regenerate the bindings with
`go generate ./proto`. Generation needs `protoc`, `protoc-gen-go` and
`protoc-gen-go-grpc` on `PATH`.

Run the [installed frontend checks](../lake/README.md#test-an-installed-archive)
for each archive. The following harnesses also work on a native development machine.

| Harness, relative to `go/` | Coverage |
| --- | --- |
| `../local_sim/native-e2e.sh` | Real Lean jobs through `cuenca-build` with two workers, deferred code generation, path translation, artifacts identical to a plain build, release of the retained workspace, concurrent builds and a new build after an edit. |
| `../local_sim/recipe-e2e.sh` | Repository recipes, concurrent builds with dirty sources, a declared asset, matching local outputs and cleanup. |

Set `PREP_TOOLCHAIN_ROOT` to the unpacked `lean/default` directory.
The native harness keeps a copy of each setup file that a job reads. It
checks the translated paths after the build releases the workers. Both
scripts read `CUENCA_BIN` for prebuilt programs. The container tests in
`../deploy/tests` run the controller, the host services and builds together.

## Worker

`cuenca-build` and `cuenca-host` start every worker; an operator does not.
The worker's options:

| Option | Meaning |
| --- | --- |
| `--workspace-file FILE` | The workspace description. It supplies the build, the workspace, the Lake directory and the toolchain roots. |
| `--grpc-addr`, `--blob-addr` | Listen addresses; defaults `0.0.0.0:18100` and `0.0.0.0:18101`. Both callers pass port 0, except for the head worker's control port, which the build picks before it starts the head worker. |
| `--advertise-host HOST` | The host name that the worker registers with its ports. |
| `--coordinator-addr ADDR` | The build's coordinator. |
| `--slots N` | Concurrent jobs; default `runtime.NumCPU()`, a logical CPU count, not a container quota. |
| `--head-workspace` | The head worker: it works on the head's files and takes no root lock. |
| `--host-slots-dir DIR`, `--host-slots N` | The machine's host slots. |
| `--supervised-stdin` | Stop when the host supervisor closes standard input. |
| `--cache-outbox DIR` | Keep successful native pack archives ([NATIVE_CACHE.md](docs/NATIVE_CACHE.md)). |
| `--input-cache DIR` and its limits | The persistent input cache ([WORKER-INPUT-CACHE.md](docs/WORKER-INPUT-CACHE.md)). |
| `--executor-mode`, `--executor-rootfs`, `--executor-bubblewrap` | The execution profile ([offline execution](docs/SERVICE-CONTRACTS.md#offline-compiler-execution)). |
| `--peer-fetch-concurrency N` | Parallel peer pulls of one `PeerFetch`; default 8. |
| `--heartbeat-interval D` | Registration heartbeat; default 10 s. |
| `-v`, `--log-file FILE` | Debug logging; an extra log file. |

## Stub

The build frontend invokes `stub <manifest.json>` via `LAKE_WRAPPED_EXEC`. These
environment variables configure the stub. `cuenca-build` and
`buildcontext.Build` set them
([BUILDS.md](docs/BUILDS.md#environment-of-lake-and-the-stubs)), except
`LAKE_DIST_LOG_LEVEL`.

| Variable | Meaning |
| --- | --- |
| `LAKE_DIST_COORDINATOR` | Coordinator `host:port`; required. |
| `LAKE_DIST_ATTEMPT` | Attempt ID; must match the selected worker and prepared roots. |
| `LAKE_DIST_TOKEN` | Per-attempt capability for coordinator, worker and artifact calls. |
| `LAKE_CRITICAL_PATH_SLOTS` | Compiler budget for the build frontend. |
| `TMPDIR` | Temporary directory for this attempt. |
| `LAKE_DIST_SCHEMA` | Manifest schema. The build sets `2`; the stub refuses another value. |
| `LAKE_DIST_PRODUCED_LOG` | The produced log: the outputs that finished jobs and cache restores wrote on the head. |
| `LAKE_DIST_FAULT_LOG` | Record of jobs that ended with an executor error and not with a result of the compiler. |
| `LAKE_DIST_PACK_LOG` | Hints of finished native packs for early uploads ([NATIVE_CACHE.md](docs/NATIVE_CACHE.md#early-uploads)). `buildcontext.Build` sets it for every native cache build. |
| `LAKE_DIST_LOG_FILE` | Append stub logs to this file. Lake shows the stub's stderr as compiler output, so the stub writes its own records there only when the job ends with an executor error. With a file, those records are only errors. |
| `LAKE_DIST_DROP_SETUP` | `1` deletes each job's setup files on the head after the job succeeds. `cuenca-build --drop-setup` sets it. |
| `LAKE_DIST_HEAD_WORKSPACE` | Prepared head workspace. Defaults to the stub's working directory. |
| `LAKE_DIST_HEAD_LAKE_DIR` | The `.lake` directory of the prepared head package. Defaults to `<workspace>/.lake`. |
| `LAKE_DIST_HEAD_WORKER` | Advertised gRPC address of the head worker. A job assigned to that address runs on the head worker. |
| `LAKE_DIST_LOG_LEVEL` | `DEBUG`, `INFO`, `WARN` or `ERROR`; default `INFO`. |

With a native cache profile, `buildcontext.Build` also sets
`LAKE_DIST_CACHE_CHANGED_ONLY` and, for remote packing, `LAKE_DIST_CACHE_PACK`.
See the [frontend contract](docs/BUILD-FRONTEND.md) for their meanings.

If all three tries end in executor errors, the stub exits with 71 and writes
a line to `LAKE_DIST_FAULT_LOG`. The build reports the reason `executor`
([SPEC.md](docs/SPEC.md#8-stub-lifecycle)).

Services write structured `slog` records to stderr. The stub forwards only
the final try's compiler diagnostics to Lake
([logging](docs/SPEC.md#11-logging-and-observability)).
`cuenca-prep capture` prints the recipe digest.

## Operating a cluster

Operator procedures, such as adding workers to a running cluster, are in the
operator documentation: [workers](../docs/operators/workers.md) and
[operations](../docs/operators/operations.md).
