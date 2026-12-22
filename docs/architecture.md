# Architecture

## Design principles

**Let Lake decide what to build.** The [Lake driver](../lake/README.md)
uses the project's Lake libraries to resolve targets and imports, check
traces, restore artifacts and construct commands. It can change the order
of ready work without changing what counts as a valid result. For example,
a cache hit can satisfy an import without a compiler job.

**Separate dependency order from placement.** The controller selects
machines for a build. The build frontend decides which jobs are ready.
The coordinator assigns each job to a worker with capacity. It uses input
locations to reduce transfers. Only the frontend decides when a dependent
job can start.

**Keep the frontend replaceable.** An operator selects a
[build frontend](../go/docs/BUILD-FRONTEND.md) per project with
`build.frontend`. Requests and sessions keep that selection across retries.
The default is the Lake driver. Another frontend can use a different
scheduler or dispatch commands directly to the executor. It must honor the
same target semantics, file declarations and native Lake cache format.
Cuenca uses Lake to prepare dependencies. See
[how to change the frontend](operators/operations.md#change-the-build-frontend).

**Separate execution from publication.** Once the head accepts a result,
its producer can supply the files to peers in that attempt. The controller
decides whether the attempt can publish. The cache service verifies the
artifacts and publishes maps for eligible builds. Patches and session
builds can reuse files without publishing them.

## Components

The **control node** runs the request controller, the cache service and the
observer. It runs no builds. Each **build machine** runs a host service
(`cuenca-host`) that manages its local files, attempts and worker processes.

- A **request** identifies a project, a pushed commit, optional local changes
  and the targets to build. The client follows one request ID across retries.
- An **attempt** is one run of `cuenca-build` for that request. It runs on
  one **head**, the machine that hosts Lake and the coordinator. The installer
  enables this role on operator-managed machines with source preparation and
  a positive `max_running_attempts`.
- A **worker** is a process that runs tool commands for one attempt.
  Its machine is the **worker host**. A worker can run on the
  head itself and share its workspace. A head can also supply workers to
  other builds. A compiler **slot** lets a worker run one job at a time.

An [owner-managed worker](owner-managed-workers.md) contributes compiler
capacity only. Its owner installs the software and retains the WireGuard
private key. The cluster operator
[activates it](operators/workers.md) without SSH access to the machine.

## Topology and networks

Each cluster has one control node. The inventory has no fixed limit on
the number of machines. A single build can use up to 64 remote workers. Other
machines can serve concurrent builds.

The diagram shows a build with one remote worker. The head also runs
a worker when it has local compiler slots. The dashboard observes the
build. It has no role in execution.

```mermaid
flowchart TB
    Client -->|Submit| Controller
    Dashboard -->|Read| Observer
    subgraph Control node
        Observer --> Controller
        Cache[Cache service] -->|Get publication evidence| Controller
    end
    subgraph Head
        Host[Host service] -->|Start attempt| Build[cuenca-build]
        Build --> Frontend[Build frontend]
        Build --> Coord[Coordinator]
        Frontend -->|Dispatch| Stub
        Stub -->|Request assignment| Coord
    end
    subgraph Worker host
        Remote[Host service] -->|Start worker| Worker
    end
    Controller -->|Prepare and run| Host
    Build -->|Prepare workspace| Remote
    Stub <-->|Commands and files| Worker
    Worker -->|Register and announce| Coord
    Cache -->|Authorize uploads| Host
    Cache -->|Authorize uploads| Remote
    Host -->|Artifacts| Store[Object store]
    Remote -->|Archives| Store
    Cache -->|Revision maps| Store
    Lake[Lake client] -->|Read maps and artifacts| Store
```

For public access, operators can use outbound connectors. The client
connector forwards only `/v1/repo-builds`, `/v1/sessions` and `/v1/auth` to
the public listener on loopback (port 8097). The controller has a separate
private listener. The optional dashboard reads the observer on
`127.0.0.1:8099` by default. Operators can serve release files from
their own HTTPS origin.

Cluster traffic uses WireGuard (UDP 51820). Peers use
private addresses where possible. Build machines accept the host API
on TCP 8090 and build traffic on ephemeral TCP ports 32768–60999 inside
the overlay. Keep the kernel's ephemeral range within those bounds.
Use SSH only for installation and maintenance, on a port outside that range.
Only the cache read gateway accepts inbound connections
from the overlay on the control node. See [host setup](operators/install.md#prepare-the-hosts)
and [software updates](operators/install.md#software).

On each topology change the operator signs a full [peer list](operators/workers.md#peer-updates)
for each network. The controller sends the current list to worker-only
hosts over the existing mTLS connection. A local systemd service verifies
the signature, updates WireGuard, routes, firewall and caller trust, then
records the installed revision. No public discovery endpoint is required.

A worker can miss several revisions. The controller checks that its last
confirmed revision covers the head before preparing work that depends on
the worker, assigning it or adding it later.
Two workers on the same build can lack a direct link. The coordinator offers
a transfer only when each knows the other. Otherwise the head can send its
copy of the file. Adding machines requires no cluster-wide acknowledgment.

## Request lifecycle

```text
queued → preparing → queued → running → [finalizing] → succeeded | failed | cancelled
```

The first queue waits for source preparation. The second waits for build
capacity. Publication adds `finalizing`. A failure or cancellation can end
a request before it runs.

1. **Submit.** The controller checks the caller's access and records the
   [request](../go/docs/REQUEST-API.md#request), including its frontend.
   The same caller can repeat the submission with the same ID and content
   to retrieve an existing request.
   The controller checks access again before preparation and placement.
2. **Prepare.** A host fetches the pinned sources in a container, verifies
   Git identities, applies the patch and loads the package offline.
   Project policy controls post-update hooks. The final
   [source recipe](../go/docs/PREPARATION.md) captures dependency edits.
   Its `source_sha256` must match on every subsequent preparation.
3. **Select machines.** The request queues again until the head with the
   prepared source has space and capacity. Remote workers must match the
   head's Cuenca revision and selected toolchain archive. The controller
   can add workers during the build, up to the limits set at
   [placement](../go/docs/CONTROLLER.md#placement).
4. **Run.** The host records the [attempt](../go/docs/HOST-API.md#attempts-on-a-machine).
   A separate systemd unit runs it at most once. The participants reconstruct
   the same source and check the environment before they execute jobs.
5. **Resolve the request.** The controller saves the result and log. A
   compiler failure or missing output ends the build. A lost machine,
   executor failure or interruption can trigger another attempt. The
   controller allows up to two attempts per request. Setup failures, kills and
   deadlines end the request.

The controller records decisions before contacting hosts. It can repeat
those calls after a restart while an existing attempt continues to run.

### One compiler job

In the [Parity example](../examples/lean-library/README.md), `Parity.Add`
and `Parity.Mul` both import `Parity.Basic`. Lake can restore `Basic` from
a cache or compile it. Once Lake has a valid result, the driver can start
both importers. It gives priority to the longest remaining dependency paths.

The diagram follows `Add` when it needs compilation on a remote worker.
The **tool adapter** receives the command through a private copy of Lake's
tool configuration. It writes a [job manifest](../go/docs/LAKE-CONTRACT.md)
that names the command, inputs and outputs. The **stub** runs on the head
and manages that one invocation.

```mermaid
sequenceDiagram
    participant L as Lake driver and Lake
    participant A as Tool adapter
    participant S as Stub on head
    participant C as Coordinator
    participant W as Assigned worker
    participant P as Peer worker
    L->>A: Compile Add with Lake's arguments
    A->>S: Pass the job manifest
    S->>C: Request a slot with import paths as hints
    C-->>S: Assign a worker
    S->>W: Send setup files and check the import graph
    W-->>S: List missing inputs
    opt Basic is missing
        S->>C: Locate a copy of Basic
        C-->>S: Return known peers
        alt A peer can supply Basic
            S->>W: Request a peer transfer
            W->>P: Fetch Basic
            P-->>W: Send file contents
        else No usable peer
            S->>W: Upload Basic from the head
        end
    end
    S->>W: Run the compiler
    W-->>S: Return diagnostics, output paths and a ticket
    S->>W: Fetch the outputs
    W-->>S: Send file contents
    S->>S: Install and record outputs on the head
    S->>C: Report the job and release the slot
    S-->>L: Deliver compiler diagnostics
    S->>W: Confirm the ticket with AcceptOutputs
    W->>C: Announce the accepted paths
    S-->>A: Return success
    A-->>L: Return the tool result
```

The worker checks inherited files against the head's
[content digests](../go/docs/WORKER-INPUT-CACHE.md#first-use-verification).
The head worker shares Lake's files and skips these transfers.
The coordinator handles metadata. File contents move directly between
machines.

The head already has the outputs when it confirms the ticket. If confirmation
fails, the next job can fetch the head's copy. The stub does not rerun the
compiler. See the [execution protocol](../go/docs/SPEC.md#8-stub-lifecycle)
for retries and the [Lake adapter](../lake/SEMANTICS.md) for file declarations.

### Publication and cleanup

The next diagram follows a standalone commit build with revision maps
enabled. Lake can schedule a separate job to pack a module's outputs
into an archive. A worker can keep a copy in its **outbox**, a directory
for uploads. The cache service can arrange uploads while other jobs run.

```mermaid
sequenceDiagram
    participant H as Head
    participant C as Controller
    participant K as Cache service
    participant W as Host with archive
    participant B as Object store
    participant L as Lake client
    H->>H: Record module outputs in a Lake map
    C->>H: Collect the result and output map
    H-->>C: Return the result and publication evidence
    K->>C: Request pending finalizations and evidence
    C-->>K: Return the output map and profile
    opt The ledger lacks an artifact
        K->>H: Request its checksums
        K->>W: Authorize an upload to a signed URL
        W->>B: Upload the archive
        W-->>K: Report the upload result
        K->>K: Record the verified object in the ledger
    end
    K->>B: Publish the revision map for the commit
    K->>K: Update the project's accepted map
    K->>C: Acknowledge publication
    L->>B: Get the revision map and required artifacts
```

The cache service can use the head's copy if a worker lacks the archive.
It checks that the ledger covers every artifact before publishing the
revision map. The map lets Lake find the outputs for a commit.
The accepted map supplies reusable outputs to later Cuenca builds.

Successful modules can enter the cache even if another module fails.
The controller records the compiler outcome and the
[publication result](../go/docs/NATIVE_CACHE.md#publication) separately.
`cuenca-client wait` waits for both to settle. See
[service contracts](../go/docs/SERVICE-CONTRACTS.md#follow-a-request)
for the calls between the controller, hosts and cache service.

The controller tracks each machine's release separately. Reserved capacity
remains in use until the host confirms cleanup. A head can retain its
workspace for publication or for a build session. By default the controller
keeps completed requests for seven days. It can remove logs sooner under
disk pressure. See [retention](../go/docs/REQUEST-STORE.md#retention)
and [build records](../go/docs/REQUEST-STORE.md#build-records).

## Build kinds

For a project with a native cache, an ordinary commit build publishes
outputs whether a person or [CI](users/ci.md) submits it.

- A **patch** changes the root package relative to a pushed commit. It
  can select another supported Lean toolchain. It cannot change dependencies
  or the Lake manifest. Patch builds never publish.
- A **build session** groups successive requests by one user for one project.
  It can include commit and patch builds. Neither publishes. One runs at a
  time. The controller sends builds to the machine that holds
  the workspace until the session moves, for example after a machine failure.

A machine holds up to four sessions. Each session expires after 30 minutes
of inactivity or eight hours in total. See the [client workflow](users/local-changes.md)
and [session rules](../go/docs/REQUEST-API.md#build-sessions).

## Caches

| What can be reused | Where it lives | Work it saves |
| --- | --- | --- |
| Git mirrors | Each build machine | Fetching source and dependency history |
| Live workspace | Session's head | Recreating a compatible working directory between edits |
| [Workspace template](../go/docs/WORKSPACE-MANAGER.md#templates) | Btrfs on a head | Populating a new workspace from scratch |
| [Native Lake artifacts](../go/docs/NATIVE_CACHE.md) | Head and project store | Recompiling modules with valid traces |
| [Optional worker input cache](../go/docs/WORKER-INPUT-CACHE.md) | Worker host | Transferring the same files again |

A cold workspace can still use cached artifacts. A cache profile tells the head
which store and output maps to use for a project and toolchain. Each project
has its own Lake indices. Projects that use the same toolchain cache key share
the head's artifact store. Only one attempt per key can use that store at a
time. Lake reads the shared artifacts from the read-only lower layer of an
overlay and writes to a private upper layer. The build imports verified new
artifacts after Lake exits.

## Persistent state

| State | Location | Owner |
| --- | --- | --- |
| Requests, attempts, results, logs, patch objects, build records, GitHub sessions | Control node, `/var/lib/cuenca-control/controller` | Request controller |
| Ledgers, publication journals, installed profile catalog | Control node, `/var/lib/cuenca-control/cache` and `catalog` | Cache service |
| Published artifacts, revision maps, build record copies | S3-compatible bucket | Cache service |
| Source objects, Git mirrors, workspaces, templates, attempt and preparation records, worker records | Build machine, `/var/lib/cuenca/host` | Host service |
| Native artifact store and Lake indices | Head, `/var/lib/cuenca/native-lake-cache/<cache key>` | Builds and host cleanup |
| Cache outbox, worker input cache | Build machine, under `/var/lib/cuenca/host` | Host service and workers |

The control node uses a separate state volume. Build machines use Btrfs for
their data filesystems. See [cleanup and recovery](operators/operations.md#cleanup-and-recovery).

## Identities and trust

**Use separate clusters for projects that do not trust each other.**
Lean executes project code. Approved worker operators can supply compiler
outputs. An unprivileged [compiler sandbox](../go/docs/SERVICE-CONTRACTS.md#offline-compiler-execution)
blocks network access, mounts sources read-only and permits writes to declared
build directories. Lake on the head runs without host credentials but retains
network access.

The controller authenticates clients with static tokens, [GitHub sessions](../go/docs/AUTH.md)
or GitHub Actions OIDC. Only the owner of a request can read that
request through the client API. Other callers receive 404.

Services use mutual TLS with [pinned certificates and roles](operators/operations.md#trust-files-and-roles).
Only the cache service holds store credentials. Build traffic uses a separate
random capability per attempt and relies on WireGuard for encryption.

## Observation

The observer reads the controller's latest 100 requests and each host's
capacity, resource use, progress and logs. It filters projects by allowlist.
The dashboard has read-only access through an observer token. Its users can
see logs and submitted patches for visible projects. To display a diff the
observer fetches base files from public GitHub without credentials.

For [public results](https://github.com/mathlib-initiative/cuenca-dashboard/blob/main/docs/public-results.md),
the controller marks a request as `standalone_commit` only when it has no
patch and no session. The observer includes this flag in the queue. A
private exporter checks the flag and includes projects whose cache
store is public. Operators can instead select individual revisions.
The exporter writes a single HTML file with results and anonymous work
reports. Before sign-in, the dashboard can serve this file at the root.
The private queue, hosts, logs and patches still require authentication.

Operators can inspect reservations, queues and templates through the
controller's private `GET /v1/status` with the `admin` role.
See [operations](operators/operations.md) and the [Go code map](../go/docs/ARCHITECTURE.md).
