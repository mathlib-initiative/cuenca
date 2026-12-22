# Code architecture

The [cluster architecture](../../docs/architecture.md) follows a request
across machines. The [service contracts](SERVICE-CONTRACTS.md#ownership)
identify which service owns each decision.

## Programs

The programs are in `go/cmd`. Each is a thin entry point over the packages
that the table names. All packages are under `go/internal`.

| Program | Role | Packages |
| --- | --- | --- |
| `cuenca-controller` | The request controller. Takes requests, prepares sources and places attempts through the host API, follows each attempt, keeps its result, and drives native cache finalization. `policy views` writes the restricted views of the project policy; `retire-machine` is an offline repair. | `controller`, `identity`, `policy` |
| `cuenca-cache` | The cache service. `serve` publishes accepted native artifacts and maps, serves the read gateway and client exports, and releases outbox copies. `once` runs one pass of that work and exits; `check` reads the configuration and its credentials. | `cacheservice`, `objectstore`, `lakemap` |
| `cuenca-host` | One per build machine. Serves the host API: source objects, workspaces, workers for other machines' builds, the attempts that this machine runs as a head, source preparations, and cache outbox and store operations. | `hostservice`, `hostexec`, `workspace`, `attempt`, `preparation`, `cacheoutbox`, `hoststate` |
| `cuenca-build` | One build. With `--attempt` it runs an attempt that the machine's host service accepted. Without it, it runs a standalone build on a local workspace manager for the harnesses in `local_sim/`. | `attemptrun`, `buildrun`, `coord`, `workspace`, `buildcontext` |
| `cuenca-prep` | `capture`: a `git-recipe-v2` recipe of a Lake project. `checkout`: a private checkout from shared Git mirrors. `pinned`: the capture of one pinned commit in the preparation sandbox. `build`: Lake on a prepared head workspace. | `prep`, `preparation`, `buildcontext` |
| `cuenca-workspace` | One operation of a local workspace manager: prepare, inspect or release a workspace. | `workspace` |
| `cuenca-client` | The user client. It uses no third-party module. | `client` |
| `cuenca-lake-tool` | Translate a Lake tool invocation to a manifest. | [stub](../internal/stub/) |
| `stub` | Dispatch a job, install the outputs and confirm the winning execution. | [stub](../internal/stub/) |
| `worker` | Run compiler jobs on one prepared workspace and serve its artifacts. | `worker`, `execution` |
| `manifest-capture` | A benchmark tool: records a digest of each Lake manifest, then runs the real stub. | none |

Only `cuenca-build` runs a coordinator. The stub runs one job on the build's
workers and exits; it does not run a job on the head by itself.

## Composition

```text
caller ──HTTP──> cuenca-controller ──host API──> cuenca-host (head)
                     ▲     │                         │ writes the attempt record and a start file;
                     │     │                         │ a unit of the machine starts the build
  cuenca-cache ──────┘     │                         ▼
   │ finalizations,        │            cuenca-build --attempt NAME
   │ evidence, acks        │              ├─ coordinator (in process)
   │                       │              ├─ head worker (on the head's files)
   │ host API: outbox,     │              ├─ frontend ────> stub ──gRPC──> coordinator
   │ store, describe       │              │                 └──gRPC, HTTP/2──> workers
   ▼                       │              └─ host API ──> cuenca-host (worker host) ──> worker
 cuenca-host (each)        │
                           └─ host API: source preparation ──> cuenca-prep pinned
```

The controller reaches every machine through `hostservice.Client`. It never
reads a machine's files. The cache service reads the controller's private API
and calls the cache outbox routes of the host API with its own certificate
(role `cache`).

An attempt is one `cuenca-build` run. The host service writes the attempt's
record and a start file; a unit of the deployment starts the build with its
own limits ([attempts on a machine](HOST-API.md#attempts-on-a-machine)).
The build and the host service open the same workspace manager state, which
file locks guard, so a machine has one set of workspaces for both roles.
`hoststate` names the shared paths. A source preparation follows the same
pattern with its own record store (`preparation`) and runs `cuenca-prep
pinned`.

Within one build, `cuenca-build` prepares workspaces, starts its in-process
coordinator and launches workers. Remote workers can prepare while the
frontend starts. The [frontend package](../internal/frontend/frontend.go)
constructs the command. The frontend passes each job to the stub.
At the end, the build stops the workers, collects outputs, writes
`result.json` and releases workspaces. See [startup](BUILDS.md#start)
and [one compiler job](../../docs/architecture.md#one-compiler-job).

A head workspace can start from a [template](WORKSPACE-MANAGER.md#templates):
a sealed, read-only snapshot of an earlier head workspace on a Btrfs state
directory. The head workspace starts as a writable snapshot of the newest
matching template, and the materializer brings its sources to the build's own
source. Lake then checks every module and builds what changed. The controller
asks the head for a seal after an accepted cache publication or a session
build; the host decides from its own record of the attempt whether the head
becomes a template. Workers always start empty.

## Packages

| Package | Owns |
| --- | --- |
| `controller` | The request controller: requests, source preparations, placement, attempts on machines, sessions, late admission, native cache finalization, observation views, build records, and its file store. |
| `identity` | Authentication of public callers (static tokens, GitHub user sessions, GitHub Actions OIDC tokens) and the GitHub login routes ([AUTH.md](AUTH.md)). |
| `policy` | The typed project policy and its restricted views for the host, the cache service and the observer. |
| `cacheservice` | The cache service: ledgers, publication journals, upload grants, revision maps, the accepted-map advance, the read gateway, client exports, early uploads and outbox release. |
| `objectstore` | The cache service's only view of the S3-compatible bucket, and the only user of the AWS SDK. |
| `lakemap`, `lakehash` | Lake's output map format, and Lake's content hash that names artifact files. |
| `cacheprofiles` | Selection of a project's installed native cache profile. |
| `retrymap` | The format of the private [retry map](NATIVE_CACHE.md#retry-maps) of a publishing request. |
| `cacheoutbox` | The publisher operations on a machine's cache outbox: locate, upload of frozen copies to signed URLs, cleanup. |
| `hostservice` | The HTTP API of one machine and its client. |
| `hostexec` | Admission and supervision of the workers that a machine runs for builds, their execution leases and their records. |
| `hostslots` | The slot locks and memory reservations that bound the compilers of one machine. |
| `diskspace` | Removal of old data below the free-space target of a filesystem, and the status of cleanup tasks. |
| `hoststate` | The directory layout of a machine's state, which the host service and its attempts share. |
| `attempt`, `attemptrun` | The attempt store of one machine, and the build run of one attempt. |
| `preparation` | The pinned source preparations of one machine: records, the sandbox job and verification. |
| `frontend` | The command that runs the selected build frontend, and the check of its installation. |
| `buildrun` | One build: participants, coordinator, workers, Lake, outcome, output capture and release. `Run` is a sequence over one `run` value: the options (`config.go`), the participants with one admit path for initial, on-demand and late workers (`fleet.go`), the head with its coordinator and Lake (`head.go`), outcome and workspace reuse (`outcome.go`), and the end as settle, decide and clean (`end.go`). |
| `workspace` | The workspace manager: prepare, inspect, release and retain a workspace; the recipe materializer; the template store (select, seal, prune, delete). |
| `prep` | Capture of a `git-recipe-v2` recipe, patch objects, and the materialization of a recipe as a private workspace. |
| `buildcontext` | The workspace description: its format, loading and validation, the environment policy, the use lock, the run of Lake on the head (`Build`), native cache preparation and the head Lake sandbox. |
| `attemptid` | Attempt IDs, the root ownership markers and the attempt header. |
| [coord](../internal/coord/) | The coordinator: worker registry, assignments, artifact locations and expiry. |
| [stub](../internal/stub/) | One job: manifest parsing, assignment, transfers, retries, the produced log and the fault log. |
| [worker](../internal/worker/) | The worker: job execution, root ownership, the artifact server, registration, the closure cache, input verification and output acceptance. |
| `execution` | The command runner and its fixed execution context, including the offline sandbox profile. It does not depend on Lake or the network protocols. |
| `closure` | Parse closure nodes, cache expansions and fill setup files when the manifest requests it. |
| `missing` | Bounded pages of the missing list (the inputs that a worker lacks), their prefix coding, and the readiness key. |
| [pathmap](../internal/pathmap/) | Translation between head and worker roots. |
| `artifactio`, [setupjson](../internal/setupjson/) | Atomic artifact publication, transfer limits, and the streaming path translation of setup JSON. `setupjson` only transforms content; `inputcache` installs the result under the worker's Lake directory. |
| `peer` | The configured network links between participants, from the installed WireGuard rosters. |
| `servicetls` | Mutual TLS of the control services: keys, certificates, trust files and roles. |
| `supervision` | The worker's lifetime pipe to its host supervisor. |
| `buildinfo` | The Cuenca revision: the name of the build of the Cuenca programs. |
| `inputcache`, `inputdigest` | The worker input cache and the input digests that the stub computes for it. |
| `btrfs` | Btrfs subvolume operations. |
| `client` | The user client: commands, credentials, the GitHub device flow, results and cache exports. |
| `diaglog` | Bounded diagnostic logs with a fixed prefix and a rotating tail. |
| `envutil`, `grpcutil`, `h2cutil`, `logutil`, `zstdpool` | Shared environment, transport, logging and compression helpers. |

The protocol source `cuenca.proto` and its generated Go bindings are in
`go/proto`.

## Builds and ownership

An attempt ID identifies one build, not a project, branch or commit. Several
builds can use one machine. Each has separate worker processes, private
writable roots and listen addresses, and its own coordinator.

```text
head A: Lake and build A stubs <──assign──> coordinator A (in build A's cuenca-build)
head B: Lake and build B stubs <──assign──> coordinator B (in build B's cuenca-build)

worker host 1: worker A1 (build A, private A1 roots), worker B1 (build B, private B1 roots)
worker host 2: worker A2 (build A, private A2 roots)

head A sends A jobs to A1 and A2; head B sends B jobs to B1.
```

The build requests the same frozen source object, cache key and archive digest
for all participants. Each workspace manager verifies its spec. The build
compares the workspace descriptions before it starts the workers. The
coordinator routes by attempt ID; it does not compare source digests. A later
edit needs a new source object, attempt ID and writable directories.

A worker locks `.lake-cuenca-attempt` files in its workspace and Lake root.
These markers prevent another worker from claiming the same roots at the same
time or with a different attempt ID. The head's Lake takes the same root
locks. Both also hold the use lock of the workspace, which prevents its
release. Child commands inherit these descriptors. The locks coordinate
trusted processes; they do not freeze source files.

Worker slots limit the commands that run at the same time; more `Run`
requests wait. The workers that a host service runs take host slots, a set of
file locks that bounds the compilers of the whole machine; with `cuenca-build
--host-slots`, the head worker takes them too. Slots do not divide CPU or
memory between builds. The default of `worker --slots` is `runtime.NumCPU()`,
a logical CPU count, not a container CPU quota.

## Execution within one build

The stub and each worker capture a host-local execution context at startup:
the workspace and a copy of its base environment. Jobs overlay their manifest
variables. The stub resolves an omitted or relative job directory against the
package directory ([path roots](SPEC.md#3-path-roots)). `PWD` reflects the
selected job directory. The head's
Lake and the workers apply the same toolchain environment policy from
`buildcontext`. Lake's artifact cache is off on workers. On the head it is off
unless the build has a native cache profile ([NATIVE_CACHE.md](NATIVE_CACHE.md)).

Follow [one compiler job](../../docs/architecture.md#one-compiler-job)
from assignment through output acceptance.
See [RPCs and retry rules](SPEC.md), [input verification](WORKER-INPUT-CACHE.md)
and the [manifest format](LAKE-CONTRACT.md).

## Head capacity

The head runs one Lake process per build. Lean's task manager adds a pool
thread for every task that blocks on an unfinished task, with no upper bound.
The Lake driver limits active modules to the attempt's slot budget. It
submits a dependent module only after its imports have finished, so a
wide import graph need not block a thread per waiting module.

## Execution assumptions

Each frontend supplies the command and its declared inputs and outputs. The
prepared workspace makes captured assets available, including an `include_str`
file. Arbitrary metaprogram I/O and environment-dependent reads need the
workspace manager's layout and environment to match the job's expectations.

The execution context supplies path roots, a default job directory and a fixed
base environment. It does not freeze external files or make environments equal
across hosts. Workspace managers supply compatible external tools and
variables. A workspace description supports a common artifact root that
contains the root package and sibling dependencies.

Toolchain checks compare the platform and the exact `lean` and `lake` version
output. They do not hash the whole installation or external C tools. The
archive digest (`toolchain_sha256`) pins the installation. The stable cache
namespace (`cache_key`) names the toolchain and architecture
([identities](SERVICE-CONTRACTS.md#identities)).

The code trusts its workspace managers, workers and network. RPCs and
artifact transfers use cleartext connections, and attempt IDs supply routing,
not authentication. Each build has its own random runtime capability: its
coordinator, workers and artifact endpoints refuse a call that does not carry
it ([SPEC §2](SPEC.md#2-protocols-and-ports)). The host API uses mutual TLS
with a role for each caller certificate ([host API](HOST-API.md#host-api)). The
cluster installer carries this traffic over WireGuard
([topology](../../docs/architecture.md#topology-and-networks)).
