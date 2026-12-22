# Execution protocol

Use this reference to implement or debug one distributed command.
[The build diagrams](../../docs/architecture.md#one-compiler-job) show
how a command fits into a request.

| Question | Reference |
| --- | --- |
| Which messages cross the wire? | [Protobuf schema](../proto/cuenca.proto), package `cuenca.v1` |
| What do the RPCs guarantee? | [Coordinator](#4-coordinator-service-coordinatorservice), [worker](#5-worker-service-workerservice) and [artifact transfers](#6-blob-endpoints-http2-cleartext) |
| Which files does the frontend declare? | [Manifest and closure nodes](LAKE-CONTRACT.md) |
| How does the stub recover? | [Job lifecycle](#8-stub-lifecycle) and [failure modes](#12-failure-mode-reference) |
| Which process starts each participant? | [Build startup](BUILDS.md#start) and [workspace description](WORKSPACE-MANAGER.md#workspace-description) |

## 1. Participants

The selected build frontend runs on the head. It calls the stub for each
distributed command. The [Lake driver](../../lake/README.md) does this through
a tool adapter. The coordinator reserves worker slots and records artifact
locations. The assigned worker executes the command in its prepared workspace.

The coordinator runs inside `cuenca-build` for one attempt.
The [registration check](../internal/buildrun/head.go) waits for the
initial participants, excluding lost workers and remote workers that
prepare alongside the build. The frontend can start while those remote
workers prepare. They become eligible when they register.

Workers register and announce artifacts through the coordinator. A worker pulls
artifact bytes directly from peer workers when the stub requests `PeerFetch`.
The coordinator transports metadata only. Source preparation finishes before
worker startup; artifact endpoints are not a source-sync protocol.

The head worker is a worker on the head's own files (`worker --head-workspace`,
`cuenca-build --head-worker-slots`). Its jobs need no transfer (§8).

## 2. Protocols and ports

| Interface | Protocol | Listen address |
| --- | --- | --- |
| Coordinator control | Unary gRPC over cleartext HTTP/2 | `cuenca-build --coordinator-listen`; default `127.0.0.1:0` |
| Worker control | Unary gRPC over cleartext HTTP/2 | `worker --grpc-addr`; default `0.0.0.0:18100` |
| Worker artifacts | HTTP/2 cleartext; HTTP/1 also accepted | `worker --blob-addr`; default `0.0.0.0:18101` |

`cuenca-build` and `cuenca-host` start every worker on port 0, and the worker
registers the ports that the system gave it. The exception is the head
worker's control port: the build picks it before it starts the head worker,
because the stubs must know it (`LAKE_DIST_HEAD_WORKER`). With
`--advertise-host`, the worker advertises that host name with those ports.
Without it, the worker advertises a loopback listen address as it is.

The internal control and artifact protocols use separate listeners.
WireGuard encrypts traffic between hosts. Attempt IDs route requests.
Each build has its own runtime capability. `cuenca-build` makes 32 random
bytes at the start of the build and keeps them in memory. The coordinator,
the build's workers and its stubs require the capability on every call:

* gRPC calls carry the metadata `authorization: Bearer <capability>`. A call
  without it, or with another value, gets `Unauthenticated` before its handler
  runs.
* Worker artifact requests carry the header `Authorization: Bearer
  <capability>`. A request without it gets HTTP 401. `/healthz` stays open.

The build gives the capability to its workers in the environment variable
`CUENCA_BUILD_TOKEN`, and to its Lake in `LAKE_DIST_TOKEN` for the stubs. A
remote worker gets it through the `build_token` field of `POST /v1/workers`
on the host API, which mutual TLS protects. The host puts it in the
worker's environment only. A worker that `cuenca-host` starts does not run
without it. The capability is not in an argument list, a log, `result.json`,
the progress or metrics files, a worker record, or a host answer. Compiler and
pack children do not receive either variable, even when Lake's manifest names
one.

A build can access its own capability. Treat projects as trusted.
In-process tests can disable authentication with an empty capability.

Every gRPC peer (server and client) is configured through
`internal/grpcutil` with:

* A 64 MiB maximum message size in both directions. A `RunResp` can carry
  8 MiB of each compiler output stream, which exceeds gRPC's 4 MiB default.
  A request carries the job's own files and closure metadata, and the worker
  returns the missing list in bounded pages (§5.3).
* Keepalives: clients send pings every 30 s, also on idle connections, with a
  20 s response timeout. Servers permit pings at least 10 s apart. These
  settings detect broken connections; they impose no job deadline.

## 2.1 Builds

A worker process belongs to one build and works on one prepared workspace.
Builds on one host use separate worker processes and directories. A worker
takes its build from its workspace description (`--workspace-file`). The
head's Lake and its stubs take it from `LAKE_DIST_ATTEMPT`, which
`buildcontext.Build` sets from the head's description. IDs use at most 128
ASCII letters, digits, dots, colons, hyphens, or underscores. A workspace
description requires a nonempty ID.

The stub adds `attempt_id` to protobuf `Manifest` and `HeadRoots`, not to Lake
JSON. `Precheck`, `PeerFetch`, `Run` and `AcceptOutputs` reject an attempt ID
mismatch with `FailedPrecondition` before file access. Every artifact GET and
PUT and each input cache lookup carries `X-Lake-Dist-Attempt`. The worker
rejects a mismatch with HTTP 412. Peer GETs carry the requesting worker's
attempt ID.
`Status` exposes the attempt ID of each worker.

A worker locks `.lake-cuenca-attempt` files in its workspace and Lake directory
roots. The head worker takes no such lock: the head's Lake holds it for the
whole build. These persistent files also record the attempt ID. A second
process cannot claim a locked root, and a different build cannot claim a used
root. The workspace manager supplies fresh directories. The caller owns
cleanup; the worker does not sync sources or delete workspaces. This relies on
file locks and trusted preparation, not on OS isolation.

`worker --workspace-file FILE` requires the [current workspace format](SERVICE-CONTRACTS.md#identities)
(`buildcontext.FlexibleVersion`). Before it claims roots or opens listeners,
the worker takes the use lock of the workspace and validates the description:
its identities, its layout, the ownership markers and the exact `lean` and
`lake` version output. It does not hash sources.

The coordinator stores attempt IDs, not source digests. `cuenca-build` compares
the workspace descriptions of all participants before it starts the workers
([BUILDS.md](BUILDS.md#start)).

## 3. Path roots

Offline head and worker sandboxes both see the selected toolchain at
`/opt/lean`. Toolchain paths remain unchanged in commands, environments and
setup JSON. The host directory is only the mount source and the source for
trusted host-side input checks.

Four configured roots map head paths to worker paths. The worker translates
matching paths on receipt; paths outside these roots stay unchanged.

| Root             | Head meaning                       | Worker meaning                  |
| ---------------- | ---------------------------------- | -------------------------------- |
| `workspace`      | prepared project root             | prepared project root on the worker |
| `lake_dir` (protocol field `lake_home`) | the package's `.lake` directory, the artifact transfer root; defaults to `<workspace>/.lake` | corresponding private artifact root |
| `toolchain`      | compiler `bin/` directory          | corresponding compiler `bin/` directory |
| `toolchain_root` | compiler installation root        | corresponding installation root |

[LAKE-CONTRACT.md](LAKE-CONTRACT.md#deployment-roots-and-builds) describes how
the stub derives the head roots.

Translation rule: a single left-to-right pass over the input string tries
every head prefix in descending length order, and the longest match wins
(`internal/pathmap`). A match must start a path token and end at a path
component boundary. Bytes under no root are copied verbatim.

This covers absolute paths, exact root matches, colon-joined `LEAN_PATH`, and
decoded JSON string tokens (used for `setup.json`). JSON escapes are restored
after translation; numbers and other tokens are unchanged. The translator does
not rescan its output. When a worker's `lake_dir` contains the head's
(head=`/lake`, worker=`/lake/bar`), the translation emits `/lake/bar` once.

Artifacts can be transferred only beneath `lake_dir`. Sources and toolchain
files outside that root must be present before dispatch.

The stub resolves an omitted, null, or empty `cwd` to the package directory,
the parent of `lake_dir`. If `lake_dir` is not named `.lake`, it uses the build
workspace. It resolves a relative `cwd` against the same directory, then sends
an absolute path for worker translation. An explicit absolute `cwd` uses the
normal root mapping. A worker that receives an empty or relative `cwd` in a
direct RPC resolves it against the workspace. This resolution sets the
command's directory; it does not confine filesystem access.

The worker captures its base environment at startup. The worker and the head's
Lake (`buildcontext.Build`, which `cuenca-build` and `cuenca-prep build` use)
apply the same policy, `buildcontext.Description.Environment`: they overlay the
description's environment variables, set `LEAN_SYSROOT`, prepend the toolchain's
`bin` to `PATH`, clear `LEAN_PATH`, `LEAN_SRC_PATH` and `LAKE_CACHE_DIR`, and set
`LAKE_ARTIFACT_CACHE=false` and `LAKE_RESTORE_ARTIFACTS=true`. Other variables
stay host-local; the offline executor passes only an allowlist to the compiler
([offline execution](SERVICE-CONTRACTS.md#offline-compiler-execution)).
Manifest assignments overlay the captured base; the runner sets `PWD` to the
resolved command directory. The workspace manager must supply compatible
external tools and variables.

## 4. Coordinator service (`CoordinatorService`)

The package `internal/coord` implements the service. All methods are unary gRPC.
State is in memory and lasts as long as the build. `cuenca-build` sets two
options: the assignment TTL (`--assign-ttl`, §4.7) and the preferred worker, the
head worker (§4.2). The eviction window and the empty-pool wait keep their
defaults. A coordinator whose server stops with an error cancels the build
(§12).

### 4.1 `RegisterWorker(RegisterReq) → RegisterResp`

A heartbeat repeats the same `grpc_address`, `attempt_id`, `instance_id` and
`participant_id`. It refreshes liveness and updates `blob_address`, `slots` and
`memory_limit_bytes` without replacing reservations. A worker process generates
a new random `instance_id` at its start. A registration from a known address
with a different attempt ID, instance or participant drops the old entry's
reservations and artifact locations and allocates a fresh worker ID.
`cuenca-build` and `cuenca-host` do not start a second worker process for a
participant of a running build.

Workers try to register after both listeners bind. Each registration RPC has
a 5 s timeout. The worker waits 10 s after success, or 1 s after failure,
before the next try. `--heartbeat-interval` changes the success interval;
nothing in this repository passes it. The worker's local semaphore stays the
execution capacity limit.

Fields:

* `grpc_address`: nonempty control address, in `host:port` form.
* `blob_address`: nonempty artifact base URL.
* `slots`: job capacity; values below 1 become 1.
* `attempt_id`: the worker's attempt ID. The coordinator also accepts an empty
  ID, which selects a pool of workers without an attempt ID; every worker of
  this repository has a nonempty one (§2.1).
* `instance_id`: random process identity; required with a nonempty attempt ID.
* `participant_id`: the participant of the worker's workspace (`head`,
  `worker-N`), or empty. A nonempty value must be a valid attempt name. The
  coordinator keeps it for each worker ID and sums job reports by it.
* `memory_limit_bytes`: the memory that the worker's jobs may use together.
  Zero means unknown; the coordinator then places jobs by slots alone.

The response contains `worker_id` and echoes `attempt_id`. The worker counts a
response with another attempt ID as a failed registration.

### 4.2 `Assign(AssignReq) → AssignResp`

The coordinator filters workers by attempt, available slots and
[estimated memory](#memory-admission-and-retry). If a job exceeded its
memory limit while running alone, the coordinator prefers the largest
eligible workers for its next try. Among candidates, the configured preferred
worker takes priority. Otherwise the chooser maximizes announced input
coverage, then minimizes `in_use / capacity`. Ties have no stable order.

The coordinator reserves one slot before it returns the assignment.
`excluded_grpc_addresses` removes workers that failed an earlier try of this
job. When the exclusions remove every worker of the build, the coordinator
uses all of them again, because a failure can pass; the stub bounds its tries.
With no registered workers for the attempt, a request with exclusions
returns `Unavailable` immediately. For other requests the default wait
is 30 seconds. When the worker cache is enabled and the build specifies
initial remote workers, [the build disables this timeout](../internal/buildrun/run.go).
Preparation can then outlast 30 seconds. Cancellation and the build deadline
still apply. A busy pool has no empty-pool timeout.

A worker with 100,000 unreleased assignment identities (§4.7) gets no
more assignments. The RPC returns `ResourceExhausted`.

The response includes a random `assignment_id` that identifies this
reservation, the attempt ID, and `lease_ttl_ns` (§4.7). The stub rejects an
attempt ID mismatch before it sends files or executes commands: it releases
the assignment and fails the try.

The stub sends at most 64 distinct direct-import closure node paths as hints.
The chooser scores announced paths; `Precheck` determines the actual missing
inputs.

Cancellation: if `ctx` is cancelled while the RPC waits, it returns the
context error at once and changes no worker state.

Fairness: the wait is not FIFO. Two waiters can wake at the same time when
capacity becomes free; under the global mutex one of them takes the slot and
the other loops. There is no explicit queue.

### 4.3 `Release(ReleaseReq) → ReleaseResp`

Closes the reservation identified by `worker_id` and `assignment_id`, then
increments `jobs_done` once. An unknown or already released assignment succeeds
without changing another reservation. An expired assignment keeps its
completion identity until release or worker removal, so a late completion
counts once. Releases can arrive out of order or be repeated. A release for a
registered worker must use that worker's attempt ID, or it fails with
`FailedPrecondition`. A release for an unknown worker with an assignment ID
succeeds and changes nothing.

An empty `assignment_id` returns `InvalidArgument`. The stub always sends the
ID from `Assign`, also for a job on the head worker.

For every assignment, the stub defers `Release` with a bounded background
context, so job cancellation permits cleanup. If the stub process dies before
release, the assignment-TTL sweep reclaims the slot (§4.7).

### 4.4 `Announce(AnnounceReq) → AnnounceResp`

Records "worker X holds these head-side paths" under `(attempt_id, path)` keys.
The announcement's attempt ID must match the registered worker; an unknown
worker gets `NotFound`. Affinity uses the same attempt-qualified keys. An
announcement also refreshes the worker's liveness, like a heartbeat.

The producer marks paths whose bytes depend on the worker's layout in
`worker_local_paths`. For each such path also present in `paths`, the
coordinator removes any existing location for this worker and adds no new
location. Other paths are added if that worker does not already own a
location. The response counts newly added `(worker, path)` locations; no
caller reads the count.

The coordinator treats path names as opaque. The worker uses
`setupjson.WorkerLocalPaths` to mark `.setup.json` and `.irsetup.json` files.
These translated files must stay out of peer discovery. For separate worker
filesystems, the stub uploads setup files from the head and does not request
a peer copy.

Workers announce closure node files after a peer fetch or a head upload. Node
bytes keep head paths and are identical on every host. That announcement
establishes node ownership, not complete artifact residency.

A worker includes the job's node when it announces accepted outputs. A
missing-list scan from cursor zero with no missing inputs announces the node
and the `cuenca:closure-ready:<node>` key. The stub uses node paths for
affinity; `Precheck` verifies residency. Readiness keys are metadata, not
artifact paths.

Workers batch announcements by path count and estimated path bytes (§10).

### 4.5 `Locate(LocateReq) → LocateResp`

Returns the current peer list for each requested path in the requested build.
It returns no worker of another build. Paths with no known peers are absent
from the map. Each `PeerLoc` carries `worker_id` and `url` (the worker's blob
URL, ready for `GET <url>/artifact/<rel>`).

`max_peers > 0` bounds each path's peer list and enables a 4 MiB response
budget. With `max_peers = 0`, the response has no bound. The stub and the
worker always request four peers per path and bound their request batches
(§10).

`exclude_worker_id` identifies the destination for both input and closure
transfers. A nonzero ID must belong to a live worker of this attempt, or the
response is empty. The coordinator excludes the destination and any source
without a configured link to it. It then applies the two limits.

The head reads each participant's `peer_since` from the peers file and each
worker-only host's completed `topology.revision` from `/v1/info` at preparation.
It records these revisions before it starts a worker, also a late one.
Each end must know the other's current identity. A worker-only participant
with no confirmed revision uses head transfers.

The head supplies inputs with no eligible source, including entries that the
response budget omits. A failed transfer over a configured link also falls
back to the head. The peer client allows five seconds to dial and five to
receive headers. Large file transfers have a separate timeout.

### 4.6 `Report(JobReport) → ReportResp`

The stub sends one report for a definitive result. If all tries fail,
it reports the last worker that returned execution data, if any.
Field 25, `tries`, records the `ExecutionTry` entries from all workers in
order. The [coordinator](../internal/coord/coord.go) uses them to
[estimate memory](../internal/coord/memory.go) for later assignments.
A report does not release a slot or authorize reuse of an output.

The coordinator updates per-participant totals before it appends a report
to its buffer. When the buffer exceeds 100,000 reports, it drops the
oldest 10,000. `Metrics` sums fields 3 through 14 and counts each retained
report as one job, including reports without a definitive result.

### 4.7 Liveness: heartbeats, eviction, assignment TTL

The coordinator sweeps every 5 s to enforce two windows:

* Eviction (30 s): removes a worker whose last `RegisterWorker` or `Announce`
  is older than the window. This deletes its registration, artifact locations,
  and outstanding assignments. Eviction does not stop the worker or an active
  command. The next `Renew` of an assignment on that worker fails, so the stub
  cancels that try and retries elsewhere (§8). The worker's next successful
  heartbeat registers it under a fresh ID. The build detects the exit of a
  worker process without this window. The exit of a local worker ends the
  build; §12 describes the loss of a remote worker.
* Assignment TTL (`cuenca-build --assign-ttl`, default 30 min): reclaims a
  slot after its last assignment or renewal is older than the TTL. It keeps the
  unreleased assignment identity so that a late release counts once. Each
  worker permits at most 100,000 unreleased identities; a further assignment
  fails, so that completion evidence is not discarded.

`AssignResp.lease_ttl_ns` carries the TTL. The stub calls `Renew(ReleaseReq)`
every TTL/3 during input transfer, execution and output transfer. Renewal
checks the exact worker, attempt ID and assignment ID. It cannot revive an
expired or released assignment. The stub cancels its try at the first renewal
that fails or takes longer than TTL/3; the normal retry policy then applies.
It stops and joins the renewer before it releases the assignment.

A negative TTL disables expiry. The coordinator then sends a `lease_ttl_ns` of
zero, and the stub does not renew. The five-second sweep bounds the delay
between expiry and slot reclamation. Worker execution limits are independent.

### 4.8 `Status` / `Metrics`

* `Status` returns all registered workers, with each worker's attempt ID,
  participant ID, capacity, reserved slots and completed releases.
  `jobs_reported` counts retained reports; `uptime_s` is coordinator uptime.
  `cuenca-build` polls it to wait for its workers' registration, and sums
  `jobs_done` into `remote_jobs` at the end. This includes the head worker
  and excludes workers evicted before that final status check.
* `cuenca-build` reads the report sums by participant directly from its
  coordinator (not an RPC) and writes them to the `hosts` of its result. The
  sums include every report, also those that the report buffer dropped and
  those of evicted workers. Reports of workers without a participant sum
  under an empty participant.
* `Metrics` aggregates the report buffer into `totals` and a per-worker map,
  then sends a parallel `GetMetrics` RPC to each registered worker. The
  fan-out has its own 5 s timeout: a slow worker gives a `nil` snapshot, not a
  failure of the whole call. `cuenca-build` writes the answer to
  `metrics.json` before it stops the workers.

## 5. Worker service (`WorkerService`)

All methods are unary gRPC. The worker also exposes blob endpoints (§6).

### 5.1 `Healthz`

Liveness probe. Always `"ok"`. No program in this repository calls it.

### 5.2 `GetMetrics`

Returns worker counters and `t_compute_s`. Job and compute counters include
completed runs with a returned compiler exit code. They exclude runs that
return infrastructure errors, including cancellation or output validation
failures.

### 5.3 `Precheck(PrecheckReq) → PrecheckResp`

The worker translates each head path. It checks that fixed source inputs are
available and uses the per-attempt inventory for artifacts. The stub uploads
setup files on every invocation. Each build uses one immutable source object.

With `closure` set, the request also names the job's closure node by head path
and `closure_digest`, its SHA-256. The worker reads its copy of the node and
rejects a digest mismatch with `FailedPrecondition` before anything enters its
cache. It also rejects a changed digest for a cached job node within the
build. A job node that the worker does not hold comes back in
`unknown_closures`.

The worker reads the nodes from its own disk and visits each one once. It
resolves nodes that it does not hold from peers inside the same `Precheck`. It
lists unresolved nodes in `unknown_closures` and skips their subtrees. §8
describes this resolution and the stub's rounds. The worker parses each node
once per build. It checks that every path lies under the head `lake_dir`
without `..` segments, then translates the paths to its own roots and interns
them. `expanded_count` reports the expansion size.

The stub requests `inventory_version: 3`. The worker skips ready inputs and
returns missing paths in bounded pages. `verify_indices` gives the zero-based
positions in the page that need a head digest: potential workspace matches and
eligible persistent store lookups. The
[input contract](WORKER-INPUT-CACHE.md) defines readiness.
The worker echoes the requested version. A mismatch fails the try.
Workers reject other versions and requests without a closure with
`InvalidArgument`. The stub limits each received
missing-list response to 1 MiB plus 1 KiB.

Unknown closure nodes resolve before artifact paging. A response with
`unknown_closures` contains a bounded prefix, at most 4,096 paths within a
1 MiB path-metadata budget. The stub materializes that prefix and retries at
cursor zero. Unknown nodes at another cursor return `FailedPrecondition`.
Repeated unknown prefixes without progress fail the try.

After node resolution, `cursor` indexes the stable sequence of explicit
inputs followed by expanded artifacts. `packed_missing` contains a page of
missing paths. `next_cursor` and `more` identify the continuation. Each page
contains at most 4,096 paths and a 1 MiB budget computed as path bytes plus
16 bytes per path. The prefix encoding uses unsigned-varint prefix and suffix
lengths, then suffix bytes. Each prefix refers to the previous path in that
page. The decoder bounds both encoded data and expanded allocations.

The stub transfers each page before it requests the next, so completed
transfers cannot shift candidate positions. A warm worker can return one empty
page after it scans the full closure. The stub rejects unpacked `missing`
entries or a continuation that does not advance. This bounds the transfer
metadata of each page; the worker still holds closure paths and setup maps in
memory.

### 5.4 `PeerFetch(PeerFetchReq) → PeerFetchResp`

Each item names a head path and a peer URL. It can also carry the
decoded size and SHA-256. The worker rejects paths outside `lake_dir`.
It requests `GET <peer_blob_url>/artifact/<rel>` with `Accept-Encoding: zstd`
and decodes compressed responses. For raw compiler inputs, it checks
the supplied identity or requests an accepted peer copy (§6).
The worker stages the file under its open Lake root and renames it
into place.

Workers process the items in parallel up to `--peer-fetch-concurrency`
(default 8). The response has `fetched` (success count), `failed`
(per-path error strings), and `bytes` (total uncompressed bytes pulled).
The worker announces the closure nodes that it fetched.

### 5.5 `Run(RunReq) → RunResp`

The worker checks the attempt ID and the command, then acquires a local
execution slot. Cancellation applies while it waits and while the command
runs. This capacity limit also applies to jobs on the head worker. A worker
with `--host-slots-dir` also takes one of the machine's host slots (a file
lock in that directory) for the command; `cuenca-build --host-slots` and
`cuenca-host` set it.

See [memory admission and retry](#memory-admission-and-retry) for job
memory estimates, isolation and recovery after an out-of-memory kill.

The worker translates `cmd`, `args`, `cwd`, environment values, and outputs,
then calls `internal/execution`. The runner:

- Requires an absolute executable path and resolves the working directory as
  in §3.
- Creates output parent directories and removes old declared outputs before
  launch.
- Overlays manifest assignments on its captured base environment and sets
  `PWD`.
- Runs the compiler in its own process group. Cancellation kills that group
  and allows 30 s for the output pipes to close. On Linux the kernel also
  kills the compiler when the worker dies.
- Captures at most 8 MiB each of stdout and stderr.
- Validates every declared output as a regular file after exit 0.
- Tries to remove declared outputs after a failure and includes cleanup
  failures in the returned error.

`RunResp` carries the exit status, signal number, core-dump flag, bounded
stdout and stderr, truncation flags, duration, and the maximum
`peak_rss_bytes` from wait statistics across all tries.

`RunResp.tries` has one `ExecutionTry` per execution of the command, in order,
also with `executor_error`. Each has the worker ID, exit status, signal,
duration, `executor_failed`, `peak_rss_bytes` and these memory fields:

- `own_cgroup`: the try ran in its own cgroup. Without it,
  `memory_peak_bytes` and `oom_kills` are zero.
- `memory_peak_bytes`: the try cgroup's `memory.peak`. It covers the launcher
  and every child, including page cache charged to them.
- `oom_kills`: the try cgroup's `oom_kill`.
- `oom_killed`: the worker attributed the exit to an OOM kill.
- `exclusive`: the retry that ran alone.
- `memory_limit_bytes`: the smallest `memory.max` of the try's cgroup and its
  ancestors, or of the worker's cgroup without `own_cgroup`. Zero is no limit.

A canceled request returns its context status and no tries. A process signal
maps to exit status 128 plus its number and is a definitive observed outcome.
It is not an RPC failure, and it does not establish a proof error or a
deterministic failure. No failed process publishes outputs.

Runner failures, including diagnostic overflow, missing outputs, spawn failure,
and output cleanup errors, return `RunResp.executor_error` with the available
diagnostics and no outputs. These stay executor failures that the stub retries.
Truncated diagnostics do not become a valid compiler result. Validation before
execution and transport failures keep gRPC errors.

The stub forwards diagnostics from the final try only, after any output
downloads and journal writes. It annotates signals and executor errors on
stderr. Complete compiler stdout stays unframed for Lake's JSON parser.
The stub sends truncated stdout to stderr with an explanation.
A failed diagnostic write ends the job as an executor fault without a retry.
The stub removes the outputs. The head retains the journal entries for its audit.

The Lake driver sends the full Lake setup with `fill_setup: false`.
The worker translates paths and preserves Lake's import choices.
If a frontend requests `fill_setup: true` for a job that can use a
conservative import map, the worker fills `importArts` from the closure
and publishes the setup by atomic rename. An incomplete closure or
failed fill returns `FailedPrecondition` before execution. For this
mode a head worker fills a private copy (§8).

The worker's `Run` handler accepts schema numbers 0, 1 and 2. The
[frontend interface](BUILD-FRONTEND.md#implement-job-dispatch) is stricter.
The stub accepts only schema 2 and `Precheck` requires a closure.

A successful response lists all declared outputs in manifest order. For
nonempty outputs it also returns an opaque, single-use `output_ticket`.
The producer retains these files as tentative. A native pack worker with
`--cache-outbox` can still keep the archive locally on exit 0
([NATIVE_CACHE.md](NATIVE_CACHE.md)).

`t_compute_s` in the response is the wall time inside `cmd.Run()`.

#### Memory admission and retry

For each job ID the head uses the largest of the last four successful
cgroup peaks. Only publishing builds outside sessions can save observations.
The history is local to the head and groups jobs by project, toolchain,
platform and cache key. It keeps up to 50,000 jobs and favors the largest
estimates. A failed try that runs alone and suffers an OOM kill records
a lower bound. The coordinator prefers a larger worker for the next try
when one is available. A later successful measurement clears that bound.

The coordinator reserves the estimate until release or assignment expiry.
Workers on the same host also share reservations through their slot locks.
A job that needs the whole budget runs alone. A job without an estimate
uses a slot and reserves no bytes. A job that waits for memory can block
later arrivals until it fits. These estimates never affect cache validity.

On Linux, admission checks each finite cgroup v2 memory limit from the
worker up to the machine slice. It subtracts `inactive_file` and `active_file`
in `memory.stat` from `memory.current` before it compares usage to the limit.
Missing counters count as zero. It uses `MemAvailable` if no limit applies.
The free margin is the larger of 10% and 8 GiB, capped at 25% of the
limit on small machines. Below the margin a worker with no running job
can still take one free host slot, even if another attempt has jobs running.
Each worker logs memory waits at most once every 30 seconds. Host status
reports the cumulative number of jobs that waited in `memory_waits`,
including canceled jobs.

The native host and attempt units delegate the memory and pids controllers
(`Delegate=memory pids`) and keep their processes in the leaf
`DelegateSubgroup=supervisor`. A worker whose own cgroup is such a
`supervisor` leaf, with writable control files in its parent, runs each
command try in a fresh sibling cgroup `job-<worker-pid>-*` of that leaf. It enables
`+memory +pids` in the parent and starts the launcher (the compiler or
Bubblewrap) directly in the try cgroup (`clone3` with `CLONE_INTO_CGROUP`),
with its own process group and the parent-death signal.

After the launcher ends, the worker reads the try's `memory.peak` and the
`oom_kill` counter of its `memory.events`, kills whatever remains in the cgroup
(`cgroup.kill`) and removes it. This happens after every try, also after a
failed start, a signal or a cancellation; a failed removal is an executor
error. After a worker exits, the host service kills and removes any remaining
try cgroups for that worker PID before it releases the workspace lock.
The try cgroup sets no limit: the unit's limits bound all tries. Without
delegation (tests, containers, standalone builds) tries share the worker's
cgroup and have no memory measurement of their own.

If a job receives SIGKILL and `oom_kill` increased, a worker with host slots
retries the command once in the same assignment. A worker without host slots
does not retry. For Bubblewrap the worker uses verified child exit 137. A try
in its own cgroup uses that cgroup's counter, which starts at zero: the
supervisor leaf's `memory.events` does not count a kill in a sibling try
cgroup. Without its own cgroup a try compares the worker cgroup's counter
before and after. That counter is shared, so a concurrent OOM can coincide
with an unrelated exit 137.

Pending retries close admission before they release their original slots.
Each waits for all slots and runs alone. The final execution supplies the
outputs and diagnostics. The worker logs the retry and the memory limit.
Only a second OOM adds a message to stderr. It ends the job as a compiler
failure. Cancellation still stops the job.
Host status reports the cumulative number of retries in `oom_retries`.

### 5.6 AcceptOutputs

After successful installation, journaling and delivery of diagnostics,
the stub sends the winning worker the attempt ID and `output_ticket`.
The worker checks both, marks the entire output set as accepted, then calls
`Announce` for these paths and the job's closure node. A superseded or
consumed ticket fails with `FailedPrecondition`. A worker rejects a late
writer for a claimed input. A retry can replace an unclaimed tentative
result and invalidate its ticket.

The stub releases the assignment before confirmation. It bounds the
confirmation RPC with its cleanup timeout. Loss of the request or reply
does not trigger another try. Discovery is best effort. The head has the
complete result either way. Deploy the stub and workers together.

## 6. Blob endpoints (HTTP/2 cleartext)

Artifact requests use `/artifact/<rel>`:

* `GET /artifact/<rel>` serves the file at `lake_dir/<rel>`. The worker opens
  it through an `os.Root` of `lake_dir`: link resolution stays inside the
  root, absolute links are rejected, and a file that is missing, not regular
  or above 1 GiB gives 404. If the client advertises `Accept-Encoding: zstd`,
  the body is zstd-encoded on the fly with no `Content-Length`. Otherwise the
  body is the raw file with `Content-Length` set.
* `PUT /artifact/<rel>` accepts a body of up to 1 GiB on the wire and after
  optional zstd decoding, and atomically writes it to `lake_dir/<rel>`. The
  stub always sends zstd. The head worker refuses every PUT with HTTP 403:
  its files are the head's own.

Setup JSON passes through a streaming validator and path translator that uses
the `X-Head-*` roots (`internal/setupjson`). The translator keeps unknown
fields, array order and exact number tokens. Decoded input and translated
output have 256 MiB limits. Tokens have a 1 MiB limit and JSON nesting has a
128-level limit. Publication is atomic. Malformed JSON and a token or nesting
over its limit return 400. A decoded upload or a translated output over its
limit returns 413. A failed upload keeps an existing destination. Peer fetches
and head downloads keep their 1 GiB decoded limit.

Path safety for a PUT: `resolveUnderLakeDir` rejects a leading `/`, empty
paths, and segments equal to `.`, `..`, or the empty string, with HTTP 403.
After `filepath.Clean` the resolved path must stay under
`filepath.Clean(lake_dir)`. The worker opens `lake_dir` once, and it resolves
links from that directory. A link that leads out of `lake_dir` fails the
request. This rule covers `GET` and `PUT`, peer fetches, closure nodes and the
setup files that the worker fills. It does not confine the I/O of a command
that the worker runs. Workers are trusted execution services, not filesystem
sandboxes.

The stub sends these `X-Head-*` headers on every `PUT /artifact`:

* `X-Head-Workspace`
* `X-Head-Lake-Dir`
* `X-Head-Toolchain`
* `X-Head-Toolchain-Root`

A setup file requires `X-Head-Lake-Dir` (HTTP 400 without it). After the upload
of a closure node, the worker announces the node under its head path, which it
builds from `X-Head-Lake-Dir`.

For eligible inputs without a digest, the head sends `X-Cuenca-Raw-Size`.
Artifact GET responses also supply this decoded size. The receiver checks
the exact byte count before installation. A peer fetching such an input
sends `X-Cuenca-Accepted: 1` and requires the same header in the response.
The server checks its inventory even if the coordinator lists this source.
A head downloading tentative outputs omits this request header.

Workers with a [persistent input cache](WORKER-INPUT-CACHE.md) advertise its
version in `Precheck`. The stub sends attempt-scoped `POST /input-cache`
lookups with the size and SHA-256 of inputs selected for verification.
Inventory version 3 sets `verify_workspace` to check existing files even
on workers without a persistent store. The reply includes
workspace matches in `hits` and `bytes`. The optional `workspace_hits` and
`workspace_bytes` totals distinguish them for accounting. For a verified
PUT, it sends `X-Distbuild-Input-Size` and `X-Distbuild-Input-Sha256`; a setup
file with these headers gets 400. Verified peer fetches carry the same
identity. These writes and cache restores use the worker's pinned Lake
directory to confine path resolution.

A PUT with a digest or decoded size can ask to share the input.

* The stub sends `X-Cuenca-Input-Share: 1` and `Expect: 100-continue`.
* The worker can join an equivalent transfer before reading the body.
  A digest also allows a persistent cache lookup.
* The reply is 204 with `X-Cuenca-Input-Origin`: `received` (the worker read
  this body), `restored` (persistent cache) or `shared` (another request's
  transfer). The client sends no body for `restored` or `shared`.
* The stub waits for 100 Continue longer than its request timeout, so it sends
  no body that the worker did not ask for. It cancels the request when the
  upload returns. It reads the origin header only in reply to a shared PUT. An
  absent header means `received`.

Sharing preserves the identity checks of the original request. Without
the share header the worker reads the body.

`/healthz` answers `ok`.

## 7. The `Manifest` (Lake handoff)

The stub takes the path of a [schema 2 manifest](LAKE-CONTRACT.md#manifest-json)
in `argv[1]`. The [closure node](LAKE-CONTRACT.md#closure-nodes) describes
the job's import dependencies.

The stub reads the closure node once, checks that every path in it lies under
`lake_dir` without `..` segments, computes its SHA-256, and takes the direct
imports' node paths as the basis for `Assign` hints (§4.2). A missing or
invalid node fails with exit 71 before dispatch.

The manifest carries no deployment roots. The stub resolves `cwd` (§3) and adds
the roots and the attempt ID to protobuf `Manifest`. Roots and the attempt ID
are not part of Lake's JSON.

The protobuf `Manifest` records the Lake schema in field 15. Schema 2 carries
`closure` and `fill_setup` and requires node schema 1. No program sets or
reads fields 16, 17 and 18 of `Manifest` (`artifact_policy`,
`json_transport_version` and `resolved_json`), or the `artifact_policy` and
`json_transport_version` fields of `PrecheckReq` and `PrecheckResp`.

## 8. Stub lifecycle

The [job diagram](../../docs/architecture.md#one-compiler-job) shows
the successful remote path. The [stub](../internal/stub/stub.go) owns
the order of operations and the retry decision.

1. Request an assignment (§4.2). Renew it every TTL/3 when expiry is enabled.
2. For a separate workspace, upload setup data and resolve missing inputs
   in pages. Check eligible local copies before asking peers. A failed
   peer pull falls back to an upload from the head within the same try.
3. Call `Run`. On success, retrieve remote outputs and journal the head
   paths. Report the result and release the slot. The stub attempts
   `Release` even when a try fails. Report and release errors are nonfatal.
4. Deliver the final diagnostics. Confirm a successful output ticket
   with [AcceptOutputs](#56-acceptoutputs). A lost confirmation can
   reduce reuse. It cannot cause a second execution.

After a successful job, the stub appends the job's outputs to the produced log
(`LAKE_DIST_PRODUCED_LOG`) before it returns to Lake. A failed append fails the
try and removes the outputs on the head. A failed output download also removes
them. With `LAKE_DIST_DROP_SETUP=1`, the stub then deletes the job's setup files
on the head. For a native pack job (`:ltar`), the stub uploads the job's
`.trace` inputs from the head before the missing list, because Lake writes the
trace after compilation.

The stub uploads the job's closure node and setup files before the first
`Precheck`. Ancestor nodes then resolve in two places:

1. Inside each `Precheck`, the worker asks the coordinator's `Locate` which
   peers announced the nodes it does not hold. It pulls them over the peer
   artifact endpoint, announces them and expands again. Each pass handles one
   bounded batch, for at most 512 passes. Remaining unknown nodes return
   to the stub, including nodes beyond this pass limit.
2. While `unknown_closures` is not empty, the stub materializes those nodes
   through `Locate`, `PeerFetch` and head upload, then calls `Precheck` again.
   It resolves bounded unknown prefixes at cursor zero and fails the try if a
   prefix repeats. There is no fixed round count; cancellation applies.

The stub then transfers one packed page at a time and advances the candidate
cursor. The worker fills setup files in `Run` (§5.5). `closure_rounds` counts
precheck calls; `closure_fetched` and `closure_fetched_bytes` count node pulls
between rounds. The stub logs page count, packed bytes, missing count, expanded
count and closure rounds in `missing list complete`. These logs separate
control metadata from artifact bytes.

Jobs on the head worker that fill setup files use private setup copies and
remove them after execution. The original head setup file remains unchanged.
Resolved setups need only path translation, with no import traversal.

The head worker path requires `LAKE_DIST_HEAD_WORKER` to name a worker whose
configured paths resolve to the head's actual source and output files. The stub
compares that address with the assigned address as text. It skips precheck and
all artifact transfers, but calls the normal `Worker.Run` RPC. The worker
enforces its slots, command policy, output validation, cancellation, metrics,
and announcements. The stub still reports and releases the assignment. A
failed `Run` on the head worker removes the job's declared outputs on the head.
The deployment must make sure that all required files, including setup paths,
are valid in the shared layout. A worker on the same machine with private
files cannot use this path.

An ambiguous head worker `Run` failure ends the job. A command whose
reply was lost may still be writing to the head workspace. Starting a
second producer could race its writes or cleanup.

A failed try releases its reservation before the next assignment. The stub
waits 2 s between tries and excludes worker addresses that failed this job.
It does not wait for heartbeat eviction. Caller cancellation stops retries.
A compiler exit returned in `RunResp` is definitive, including nonzero exits.
Diagnostic overflow is an executor error even when the compiler returned a
normal exit code.

When the third try fails, the stub exits with 71. Unless the job was
cancelled, the stub appends the exit code and the manifest path to the file
that `LAKE_DIST_FAULT_LOG` names. Lake then fails the build. `cuenca-build`
reads the file and reports an infrastructure failure with the reason
`executor`, not a build failure.

The stub uses separate 10 s background contexts for `Report` and deferred
`Release`, also for jobs on the head worker. Worker-side `Announce` uses the
calling RPC's context. For `AcceptOutputs` the stub applies a 10 s timeout.
Each artifact HTTP request has a 10 minute timeout. Control RPCs such as `Run`
use the caller's context; the protocol supplies no general job timeout.

### 8.1 Exit codes

| Code   | Meaning                                                                    |
| ------ | -------------------------------------------------------------------------- |
| `0`    | Compiler exited 0 and declared outputs passed validation. |
| `1`    | Compiler exit 1. |
| `2`    | A library caller passed a configuration that does not resolve. The `stub` program resolves its configuration first and exits 71 instead. |
| `71`   | Invalid stub arguments, invalid stub configuration, an unset `$LAKE_DIST_COORDINATOR`, a manifest or node loading failure, a failed local diagnostic write, an ambiguous head execution, or an infrastructure failure in all three tries. The stub records each of these in the fault log. |
| *n*    | Other tool exit codes pass through. A signal gives 128 plus its number.    |

## 9. Concurrency invariants

* Coordinator state lives behind a single `sync.Mutex`. `Assign` waiters block
  on `<-s.freed`. A new registration, a capacity increase, a successful
  release, or a sweep that frees capacity closes and replaces that channel.
  Waiters take the lock to read `s.freed` before they select on it, so no
  wakeup is missed.
* Worker counters (`bytesUploadedIn` and others) are `atomic.Int64`.
  `t_compute_s` (a float64) is guarded by a small mutex because the Go
  standard library has no atomic float type.
* The head stages downloaded outputs in sibling `.artifact-*` files
  ([artifactio](../internal/artifactio/artifactio.go)). Workers stage raw
  inputs in sibling `.input-*` files under an open directory handle
  ([inputcache](../internal/inputcache/cache.go)). Both use atomic rename.
  A reader with an open file continues to read the original bytes.
* zstd coders are recycled through `internal/zstdpool` (`sync.Pool` of
  concurrency-1 encoders and decoders); one request owns a coder between Get
  and Put.

## 10. Transfer and connection limits

Stubs create connections per invocation. Workers share an HTTP client for peer
pulls. HTTP/2 multiplexes transfers on pooled connections; this does not
guarantee one TCP connection per peer pair.

The stub transfers up to eight files at the same time per job. Workers default
to eight concurrent pulls per `PeerFetch` call. These limits apply per call,
not across all jobs. Each artifact request has a 10 minute timeout.

The stub and the worker bound `Locate`, `PeerFetch`, node discovery and
announcement batches to 4,096 paths and a 1 MiB metadata budget. Path batches
charge 16 bytes per path beyond the string length. `PeerFetch` charges the
path, peer URL and digest lengths plus 64 bytes per item. These are
caller-side bounds, not server request limits. `Locate` applies its 4 MiB
response budget only when `max_peers > 0` (§4.5).

Each missing-artifact page has the same path budget, and the stub limits both
encoded and decoded missing-list data. Each job's manifest, explicit
inputs and root node stay proportional to the job's own inputs and direct
imports.

The worker caches parsed nodes and interned strings for the build. The
`closure_cache_bytes` metric counts interned string contents, not all cache
allocations or worker RSS. Each cache keeps at most `max(8, worker slots)`
complete closure expansions. This is an entry count, not a byte limit. The
setup maps of modules without the module system and Lean's import state need
memory proportional to the graph. Setup transport streams JSON within its
byte, token and nesting limits (§6).

Artifact bodies and setup translation stream. Compression depends on artifact
contents. HTTP/2 framing and compression give no sendfile or zero-copy
guarantee.

Both blob client and server allow receive frames of up to 1 MiB. The server
allows 256 concurrent streams and receive windows of `4 MiB - 1` per stream and
connection. Blob HTTP clients send idle pings after 30 s and wait 15 s for a
response. The blob server's header-read timeout is 10 s.

## 11. Logging and observability

The worker and the stub use `internal/logutil.Setup` for text records.
Each record has these fields.

* `time`: RFC 3339 timestamp with millisecond precision (slog default)
* `level`: `DEBUG`, `INFO`, `WARN` or `ERROR`
* `msg`: short operation name (for example `"assigned"`, `"run done"`)
* `component`: `worker` or `stub`
* operation-specific key=value attributes

Levels: the `LAKE_DIST_LOG_LEVEL` variable (stub) or the `-v` flag (worker,
sets DEBUG). The default is INFO. `cuenca-build` writes the coordinator's
text records at INFO, without a `component`, to `coordinator.log` in its result
directory.

File sink:

* The worker's `--log-file PATH` flag. `cuenca-build` and `cuenca-host` do not
  pass it; they write the worker's standard streams to a log file of their own
  ([BUILDS.md](BUILDS.md#result-directory)).
* The stub's `LAKE_DIST_LOG_FILE` variable (no flag, because Lake invokes the
  stub with a fixed argv). Lake shows the stub's stderr as the compiler's
  output and keeps it in the trace of the module. Thus the stub keeps its own
  stderr records in memory (at most 64 KiB) and writes them to stderr only
  when the job ends with an executor error. With a file, it keeps only the
  records at ERROR for stderr. A stub that cannot open the file keeps all its
  records for stderr and runs the job.
* The file is a bounded diagnostic log (`internal/diaglog`, at most 16 MiB of
  content) with a lock file that serializes writers, also separate stub
  processes. [BUILDS.md](BUILDS.md#result-directory) describes its parts.

Headline events of each process:

| Process       | Events at INFO                                                            |
| ------------- | ------------------------------------------------------------------------- |
| Coordinator   | `coordinator listening`, `registered worker`, `shutting down` (with counts and uptime) |
| Worker        | `starting`, `worker listening`, `registered with coordinator`, `run`, `run done`, `shutting down` (cumulative counters and uptime), `worker exited cleanly` |
| Stub (per job)| `assigned`; on a separate worker `missing list complete`, `materialized inputs`, `run done`, `job complete` (exit, byte and timing fields, plus `schema`, `manifest_bytes`, `setup_bytes`, `expanded_inputs`, `closure_rounds`, `closure_fetched`, `closure_fetched_bytes`, `t_precheck_s`, `t_locate_s`); on the head worker `head worker` and `run done`. |

The runner records `peak_rss_bytes` from wait statistics. On Linux this
can include the highest RSS of a child the launcher reaped. Use
`memory_peak_bytes` for the entire job. A failed executor has no valid
compiler outcome, even if the reported exit code is zero.

The whole process tree of a try is `memory_peak_bytes` of its
`ExecutionTry` (§5.5). The worker logs `run try` for each try (`try`,
`exclusive`, `exit`, `signal`, `own_cgroup`, `memory_peak_bytes`,
`oom_kills`, `oom_killed`, `memory_limit_bytes`, `peak_rss_bytes`,
`compute_s`) and adds `tries` and the largest `memory_peak_bytes` to `run
done` and `run failed`. The stub logs `run try` for each try it receives,
also for executor failures, adds `tries` and `memory_peak_bytes` to its `run
done`, and sends the tries in `JobReport.tries` (§4.6).

Workers that page the missing list log `missing list page` with the cursor,
next cursor, missing count, packed bytes, expanded path bytes and continuation
flag. The stub's `missing list complete` records `pages`, `packed_bytes`,
`missing`, `expanded` and `closure_rounds` for the whole try.

Recovery events use WARN: `evicted worker: missed heartbeats` and
`reclaimed leaked slots: no Release within TTL` (coordinator),
`coordinator registration failed; retrying` (worker, first failure of an
outage), `try failed; will retry on a fresh assignment` and `peer-fetch failed;
falling back to head-upload` (stub). The stub logs a runner error as
`worker executor failure` and a gRPC error of `Run` as `run rpc`, both at
ERROR. Heartbeat refreshes log at DEBUG only.

The stub disables the standard Go logger and the gRPC logger. It reports
transfer and RPC failures through its own logger. Cuenca clears `GODEBUG`
for wrapped Lake builds because the Go runtime can write to stderr before
`main` starts.

## 12. Failure mode reference

The coordinator runs inside `cuenca-build`. Local workers run as child
processes. Each remote host service supervises its workers under an
execution lease that the build renews. [BUILDS.md](BUILDS.md#outcome)
defines how the build turns these events into `result.json`.

| Scenario | Behavior |
| --- | --- |
| The coordinator fails or a local worker exits during a build | The build cancels the frontend and reports `lost`. |
| A remote worker exits or loses its execution lease | The host stops a worker when its lease expires (default 30 s). The build continues while it has capacity or another initial worker in preparation. See [worker loss](BUILDS.md#start). |
| The head worker fails to return a valid `Run` reply | The job fails with 71. The command may still be writing on the head. |
| `AcceptOutputs` fails | The head keeps the result. The stub does not retry the job. |
| Another worker execution RPC or transfer fails | The stub retries infrastructure failures, excludes the failed address, and makes at most three tries. After the third, the job fails with 71 and the build reports an `executor` fault. |
| A worker sends no heartbeat and no announcement for 30 s | The coordinator evicts it with its reservations and artifact locations. `Renew` for its assignments then fails, so their stubs cancel those tries and retry elsewhere. The worker's next heartbeat registers it again under a new ID. |
| A process registers at a known address with another instance ID | The coordinator gives it a new worker ID and clears the old entry's reservations and artifact locations. |
| A stub is killed while Lake continues | Its release does not run; assignment expiry frees the slot. |
| One renewal of an assignment fails or takes longer than TTL/3 | The stub cancels the try; the retry policy applies. |
| Peer pull fails | The stub uploads that input from the head in the same try. |
| Announcement fails | Output bytes stay valid. A later job can upload the head's copy if no usable peer is known. |
| Compiler fails, is cancelled, or misses a declared output | The shared runner tries to remove declared outputs on the worker. A returned compiler exit is definitive; runner errors permit a retry on another worker. |
| Compiler ends by a signal | The worker returns the signal and bounded diagnostics in `RunResp`, with exit 128+signal and no outputs. The stub forwards this observed outcome without a retry. Cancellation stays separate. |
| Diagnostics exceed 8 MiB on either stream | The worker returns an executor error, bounded prefixes, and truncation flags. The stub retries. If the last try exceeds the limit, the stub forwards the annotated diagnostics and the build reports `executor`. |
| Local diagnostic delivery fails | The stub fails with 71 and records an executor fault, removes head outputs, and does not retry the compiler. |
| Artifact transfer fails | Temporary-file publication keeps the previous file intact. Completed transfers stay available. |
| Upload exceeds an encoded or decoded limit | HTTP 413; the previous artifact stays intact. |
| Setup upload lacks `X-Head-Lake-Dir` | HTTP 400; the stub treats the upload as an infrastructure failure. |
| A registration fails | Worker listeners stay active. Registration retries use a 5 s RPC timeout and a 1 s delay after failure. The worker becomes assignable after registration succeeds. |
| Required startup participants fail to register within `--ready-timeout` (default 30 s) | The build fails with the reason `lost` before Lake starts. |
| An attempt has no registered workers | [Assignment](#42-assignassignreq--assignresp) defines the default timeout and the exceptions for worker preparation and retries. |
| All eligible workers are busy | `Assign` waits for capacity or caller cancellation, without the empty-pool timeout. |
| Retry excludes all remaining workers | `Assign` uses all workers of the build again. |
| Attempt ID mismatch | `Precheck`, `PeerFetch`, `Run` and `AcceptOutputs` reject the request; artifact requests return HTTP 412. The stub rejects a mismatched assignment before transfer or execution. |
