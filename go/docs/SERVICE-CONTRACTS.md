# Service contracts

Start with the [cluster architecture](../../docs/architecture.md) for a
complete example or the [Go code map](ARCHITECTURE.md) to find a program.

## Follow a request

| Step | Contract | What crosses the boundary |
| --- | --- | --- |
| 1. Submit | [Build request API](REQUEST-API.md) | The client sends a project, commit, targets and optional patch. The controller returns the status for the supplied request ID. |
| 2. Prepare and place | [Controller](CONTROLLER.md) | The host returns a verified source digest. The controller chooses compatible machines and reserves capacity. |
| 3. Start an attempt | [Host API](HOST-API.md) | The controller sends an attempt specification. The host runs one [build](BUILDS.md) and reports its result. |
| 4. Evaluate targets | [Build frontend](BUILD-FRONTEND.md) | The build runner passes the package overrides, output map path and requested targets to the selected executable. |
| 5. Run commands | [Execution protocol](SPEC.md) | The frontend describes each job. The coordinator assigns a worker. The stub installs the outputs on the head. |
| 6. Publish | [Cache finalization](FINALIZATION.md) | The controller supplies evidence. The cache service updates the [native maps](NATIVE_CACHE.md#publication) and acknowledges the result. |
| 7. Recover and clean up | [Request state](REQUEST-STORE.md) | The controller records results and pending releases. Each host confirms cleanup. |

Use the [ownership table](#ownership) to locate a decision. Check
[identities](#identities) and [installed toolchains](#installed-toolchains)
when a host cannot join a build. [Offline execution](#offline-compiler-execution)
describes what compiler processes can read and write.

## Ownership

| Component | Responsibility |
|---|---|
| Lake | Dependency relations, tool commands, build traces and artifact validity. |
| Build frontend | Which eligible module to start next, within the attempt's slot budget. |
| Executor (stub, coordinator, worker) | Which worker runs a compiler job that Lake made ready, and how its inputs and outputs travel. |
| Workspace manager | Select the newest matching [template](WORKSPACE-MANAGER.md#templates) in the first eligible scope. Manage local files, snapshots and storage limits. |
| Build runner (`cuenca-build`) | Start participants, record the outcome and outputs, and decide which workspaces to [retain](BUILDS.md#cleanup). |
| Host service (`cuenca-host`) | Manage local workers, attempts, source preparation and workspaces. Check whether an attempt qualifies for a template and in which scope. |
| Request controller (`cuenca-controller`) | Place requests, decide whether an attempt publishes (`publish`) and request snapshots. |
| Cache service (`cuenca-cache`) | Verify stored objects, merge revision maps and advance the project's accepted map. |
| Source preparation (`cuenca-prep`) | The content of a frozen source object. |
| Deployment | Machines, network, privileged host setup, delivery of the runtime. |

## Interfaces inside an attempt

The host starts `cuenca-build --attempt NAME` and reads `result.json`.
The runner uses `workspace.Spec`, `workspace.Record` and the use lock to
manage [workspaces](WORKSPACE-MANAGER.md). Each participant reads a
`workspace.json` description. The runner contacts remote hosts through the
[host API](HOST-API.md) for source objects, workspaces and worker processes.
Operators inspect `/v1/status` and `/v1/workspaces/{handle}` through that API.

The frontend sends the stub a [manifest](LAKE-CONTRACT.md) for each
distributed command. The stub, coordinator and workers use gRPC and HTTP
to assign jobs and transfer missing files. The [Lake driver](../../lake/README.md)
delegates dependency resolution and incremental checks to Lake.

## Retries

| Unit | Who retries | Limit and effect |
| --- | --- | --- |
| [Build attempt](REQUEST-STORE.md#record-and-states) | Controller | Up to two attempts per request for eligible infrastructure failures. A second attempt gets a new ID. |
| [Job assignment](SPEC.md#8-stub-lifecycle) | Stub | Up to three tries for an executor failure. A definitive compiler result ends the job. |
| [Command execution](SPEC.md#memory-admission-and-retry) | Worker | One retry after an out-of-memory kill, in the same assignment. The command runs alone. |

The [cache service](FINALIZATION.md) can retry publication without
recompiling. A caller who resubmits a failed build uses a new request ID.

## Identities

The cache key determines what a build can reuse. The archive digest and
Cuenca revision determine which machines can participate.

| Identity | Meaning | Where it is checked |
|---|---|---|
| Cache namespace (`cache_key`) | Stable `<Lake toolchain key>_<arch>`. Independent of the runtime and Lake archive digest. | Workspaces, attempts, caches and catalogs. |
| Archive (`toolchain_sha256`) | SHA-256 of the entire toolchain archive, including all installed frontends. | Frozen after source preparation. Every participant and cache publisher must match it. Templates also include it. |
| Cuenca revision (`cuenca_revision`) | The build of the Cuenca programs. | The build runner compares its own with each host's (`hostservice.Info`). |
| Toolchain versions (`toolchain`) | The version strings of `lean` and `lake`, and the platform. A check against mistakes, not an identity of bytes. | Workspace description; between head and workers. |
| Format versions | Host API (`InfoVersion` 4), workspace spec (1), workspace record (`RecordVersion` 2), workspace description (`FlexibleVersion` 4), controller store (`StoreVersion` 2), attempt store and preparation store (`StoreVersion` 1 each), Lake manifest schema 2 with closure node schema 1. | By each reader. The build runner and the controller compare the host API version with their own. |
| Layout | The relative paths of the workspace, the artifact root and the declared build directories. | Head against workers. |

Rules:

- A new Cuenca revision, runtime image or Lake build keeps the cache key.
- A different Lean release or architecture uses a different cache key.
- The deployment derives the cache key from the exact toolchain pin and architecture.
  It pins the archive digest separately. Every participant must match that digest.
- A new archive digest invalidates templates and retained workspaces. Native Lake
  artifacts keep their namespace.

The environment variables that reach the compiler are a fixed policy of the
workspace description (`buildcontext.Description.Environment`,
[SPEC.md](SPEC.md#3-path-roots)). They are not part of an identity.

## Build directories

The preparation declares the packages of a workspace: the root package and
every entry of the packages file. The workspace description lists one build
directory for each, `<package>/.lake/build`. The workspace manager and the
build runner take build outputs only from these directories.

- A package that sets its own build directory is not supported. A build
  detects such a project at its end, because a job's output then lies outside
  the declared directories. The build then does not keep its workspace for
  publication.
- A directory that looks like a build directory and belongs to no declared
  package is ordinary source content.

## Installed toolchains

Every build host reports the same pin-to-archive table. Each entry has
`cache_key`, `sha256` and `directory`. Controller and cache-service configuration
use the same table without directories. The host selects the exact directory
for the attempt and binds it at `/opt/lean` in the sandbox. Worker admission
checks the selected archive digest as well as the Cuenca revision.

Cache keys use `[A-Za-z0-9_.-]{1,300}`, excluding `.` and `..`. Digests retain
the SHA-256 validator. A runtime release does not change a cache key.

## Offline compiler execution

`cuenca-host`, `cuenca-build` and `worker` accept an operator-owned execution
profile. Every deployed host uses `--executor-mode offline`, which also needs
`--executor-rootfs` and `--executor-bubblewrap`. The flag default,
`--executor-mode trusted`, runs commands directly as the worker's user; tests
and standalone development builds use it. A request cannot change these
settings.

Offline mode runs compiler and native pack commands through non-setuid
Bubblewrap on Linux. The host installs the pinned runtime root filesystem and
Bubblewrap outside build-writable paths. The native host and attempt
supervisors keep the overlay network and the leases. Before it enables this
mode, the deployment validates user namespaces, private proc mounts, disabled
nested user namespaces and the pinned Lean compiler. It must not use a chroot
or an incompatible outer container policy.

Each command sees its source workspace read-only and the build directories of
the trusted workspace description read-write. The runtime mounts no host-wide
cache, outbox, credentials, control state or Docker socket. Setup files under
`.lake/dist` stay readable; the trusted worker prepares them before execution.
The child has private network and PID namespaces, a private `/tmp`, and no
inherited workspace lock descriptors. Its environment keeps an allowlist of
compiler variables (`PATH`, `LANG`, `LC_ALL`, `LEAN_PATH`, `LEAN_SRC_PATH`,
`LEAN_SYSROOT`, `LEAN_ABORT_ON_PANIC`, `LEAN_NUM_THREADS`, `LD_LIBRARY_PATH`)
and explicit Lake job overrides, with `HOME` and `TMPDIR` set to `/tmp`.
Overrides reach only the child; the launcher's environment is fixed. The
trusted supervisor keeps the workspace locks and cancels the process group.
Bubblewrap also binds the child's lifetime to its parent.

Host-side output creation, stale-output removal and final validation use
rooted filesystem operations below the declared build directories. An output
must be a regular file; escaping links and special files fail validation. A
sandbox setup failure is an executor error. An executed compiler's nonzero
exit stays a compiler failure and publishes no declared outputs.

Bubblewrap reports a signal termination as an exit code such as 134. Offline
mode keeps that exit code and leaves the signal unknown; it does not infer
SIGABRT from exit 134. A signal of the launcher itself is an executor error.
Trusted mode reports native signal fields.

On a native cache head, each head Lake process (configuration, `cache add`,
the Mathlib cache helper and the build frontend) runs in a second Bubblewrap
profile. It has no `/config`, an empty `/state` apart from its binds, the
shared artifacts as read-only overlay lowers, and a private upper for the
build. A build that does not publish also sees the
[unpublished artifacts](NATIVE_CACHE.md#projects), below the published ones.
The profile keeps the host network, because stubs reach the coordinator and
Lake reaches the cache services. The trusted build moves verified new
artifacts into the shared store after Lake exits. The deployment checks this
exact mount on the real kernel and data filesystem before it enables the
head; there is no unsandboxed fallback. More than one native cache project
needs this mode.

Worker RPC handlers and publication stay trusted operations. The Lake sandbox
keeps admitted, reviewed repositories apart from each other. It does not
make arbitrary fork admission safe: it has no egress policy, and Lake's
artifact hash is not cryptographic.
