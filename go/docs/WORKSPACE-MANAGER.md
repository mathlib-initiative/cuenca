# Workspace manager and build runner

The workspace manager (`go/internal/workspace`) prepares private files for one
build participant. Its interface has three operations: `Prepare`, `Inspect`
and `Release`. The local manager persists workspace records on the host. It also
keeps retained head workspaces until their release, and the
[templates](#templates). Build targets, job scheduling, compiler outcomes and
artifact publication belong to Cuenca and its Lake integration.

`cuenca-build` supervises local workers or workers on remote `cuenca-host`
services. Each worker participant has a separate process and private workspace.
Each run starts its own coordinator ([BUILDS.md](BUILDS.md)). `cuenca-host`
composes the persistent workspace manager with a worker supervisor and the
attempts of its machine ([the host API](HOST-API.md#host-api)).

The manager prepares [repository recipes](PREPARATION.md) (`git-recipe-v2`, the
only source format). It owns retained Git mirrors and reconstructs private
workspaces before publication.

Every preparation declares the packages of the workspace: the root package and
each entry of the packages file. The workspace description lists their build
directories (`build_directories`). See [the service
contracts](SERVICE-CONTRACTS.md#build-directories).

## Lifecycle and ownership

```mermaid
sequenceDiagram
    participant Caller
    participant Runner as cuenca-build
    participant Manager as Workspace manager
    participant Workers as Worker processes
    participant Lake as Head Lake and stub
    Caller->>Runner: Frozen source and cache and archive identities
    Runner->>Runner: Record intended participant handles
    loop Head and each worker
        Runner->>Manager: Prepare(spec)
        Manager->>Manager: Persist preparing; verify sources; write workspace description
        Manager-->>Runner: Ready record and workspace handle
        Runner->>Runner: Validate participant identities; acquire use lock
    end
    Runner->>Workers: Start through local or remote supervisor
    Workers-->>Runner: Register with the private coordinator
    Runner->>Lake: Start build after registration
    Lake->>Workers: Execute compiler jobs through the stub
    Lake-->>Runner: Exit status and diagnostics
    Runner->>Workers: Stop and wait
    Runner->>Runner: Capture head artifacts
    Runner->>Manager: Release each workspace handle
    Manager->>Manager: Hold the use lock exclusively; delete private data
    Manager-->>Runner: Released record
    Runner-->>Caller: Result, logs, artifacts and cleanup status
```

The manager persists these states:

```mermaid
stateDiagram-v2
    [*] --> preparing: Persist spec
    preparing --> preparing: Retry interrupted preparation
    preparing --> ready: Verify and publish
    preparing --> releasing: Abandon preparation
    ready --> ready: Retry unchanged spec
    ready --> releasing: Release with exclusive use lock
    releasing --> releasing: Retry interrupted deletion
    releasing --> released: Confirm data removal
```

The handle is the lowercase SHA-256 of `attempt_id`, one NUL byte, then
`participant_id`. It is scoped to one state directory of the manager. The
manager freezes the complete spec at that handle. A changed spec fails. A
released handle stays a tombstone and cannot prepare another workspace.

`Prepare` returns only after the workspace is ready. `Inspect` returns the
latest atomic record, also during preparation. A failed preparation keeps a
`preparing` record. The same spec can retry after a restart; the manager
removes its abandoned staging data first. Source format and transport location
are part of the frozen spec, so retries use the same immutable source object
and location.

Each handle has a persistent use lock, `use.lock`. Preparation, release and
retention hold it exclusively. Execution holds it shared. A ready preparation
retry can return its record while execution holds the use lock shared. A busy
exclusive operation fails; the caller can inspect and retry it.

Workers and head builds also lock their `.lake-cuenca-attempt` root markers.
They pass ownership and use lock descriptors to compiler processes, so a
surviving compiler continues to block release after its parent exits. These
locks coordinate trusted processes. Build commands must keep the inherited
descriptors and must not detach persistent writers from supervision.

Release refuses a handle directory that holds files but no `use.lock`, and a
record of another format version: such a directory has another format, and the
operator removes it. A handle without a directory, or with an empty one, holds
nothing (`ENOENT`).

Release works without the toolchain or a valid workspace description. It
records `releasing`, removes only the handle's `data/` directory, then records
`released`. On Btrfs, `data/` is one subvolume, and the release deletes it with
one call. On another filesystem, `data/` is an ordinary directory, and the
release deletes each file. An interrupted release resumes with the same handle.

A release moves the workspace to `released/<handle>` below the state directory
under its use lock. A preparation that made the directory of that handle at
the same time removes it again. The host's periodic maintenance removes
released records after 48 hours. Until then the handle stays used. Do not
remove record and lock files by hand: that can permit reuse of an old identity
or lock inode.

## Templates

A template is a read-only snapshot of a head workspace's `data/` directory.
The manager can reuse it to start a compatible workspace. Lake checks each
module against the new sources.

Templates need Btrfs. The manager keeps them in `templates/` below its state
directory:

| Path | Content |
|---|---|
| `templates/lock` | One lock for selection, sealing and removal. |
| `templates/<handle>/record.json` | The template record. |
| `templates/<handle>/data` | The read-only snapshot. |
| `templates/.stage-<handle>` | A seal that did not finish. It is not used; the next selection, seal or prune removes it. |

`<handle>` is the handle of the head workspace that the template came from.
The record has `version` 1, `id` (the attempt that produced the template),
`key`, `source_sha256` and `sealed_at`. The key has these fields:

- `frontend` identifies the selected build frontend.
- `scope` controls who can reuse a template. The trusted scope (empty,
  omitted from the record) contains snapshots from eligible publishing builds.
  Each session can also select templates in its own scope.
- `project`: the project of the attempt.
- `cache_key`: the stable toolchain and architecture namespace.
- `toolchain_sha256`: the selected archive digest, also part of template identity.
- `catalog_generation`: the generation of the project's catalog of accepted
  maps ([native cache](NATIVE_CACHE.md#catalog-generations)). The record
  leaves an empty generation out.
- `dependency_sources_sha256`: the dependency packages of the recipe
  ([reconstruction](PREPARATION.md#reconstruction)).
- `root_config_sha256`: the Lake configuration of the root package. It
  digests the recipe entries `lakefile.lean` and `lakefile.toml` in the root
  package directory. A removed library can leave importable outputs in
  the template. A change to the root configuration must therefore select a
  different template. For a regular `lakefile.toml`, the key covers its path,
  mode and content. A `lakefile.lean` can read any source file. For that file
  or a linked configuration, reuse requires identical root sources and the same
  root Git pin. This digest does not affect the identities of the dependencies
  and the native cache.
- `format`: the layout version of a workspace (`workspace.TemplateFormat`). A
  change of the layout raises it.

Selection and seal use the same digest from the recipe. A template without
the digest cannot match and is removed at the next seal or prune.

A workspace asks for a template with `template_project` in its spec. Only a
head workspace can have this field. The build runner sets it to the attempt's
project. A build with `clean_project` and each worker leave it empty.
`template_scopes` lists the scopes that the workspace selects from, the
preferred scope first. An empty list selects from the trusted scope only.
`catalog_generation` is the catalog generation of the build's native cache
profile; the build runner sets it from that profile, and a worker leaves it
empty. The workspace selects only templates of that generation, and a seal
records it. Host maintenance removes a template whose generation differs
from the installed profile of its project.

Lake trusts an output with a matching trace. The decision to save a template
therefore depends on which build wrote it.

| Component | Responsibility |
|---|---|
| Controller | Request a snapshot after the cache service accepts publication or after a session attempt. The host API calls this operation `seal`. |
| Host service | Check eligibility. A trusted template requires a successful publishing build of named or default targets without a clean build or a private retry map. The host accepts `--wfail` and rejects other flags, including `--no-build`. Sessions can keep their own templates after compiler errors and clean builds. |
| Workspace manager | Check that the build retained a ready workspace with a key. Create the snapshot and record, then enforce storage limits. Retention alone confers no trust. |

### Use

Before writing sources, `Prepare` computes the key from the recipe. Under
the template lock it finds the first scope with a matching key and selects
the newest match in that scope. It has two ways to start the workspace.

- `snapshot` creates a writable snapshot of the template.
- `live` reuses the session workspace from which the manager made the
  template. The workspace must be ready, retained, from the same attempt
  and idle. Its data stays unchanged until reuse. `Prepare` renames the
  `data/` subvolume to the new handle and marks the old workspace `released`.
  This preserves the inodes and cached file pages. A new snapshot has
  different inodes.

A crash after the rename can leave a ready record without data. The manager
does not prepare that handle again. Before it deletes a template, the manager
releases the template's live workspace. A repeated removal completes an
interrupted release.

The materializer [updates the files to match the recipe](PREPARATION.md#an-earlier-workspace).
The manager removes the old description and attempt markers and publishes
the new workspace.

The snapshot also holds `work/.cuenca-template-maps`, the record of the cache
maps that the template's build imported. The materializer keeps it. The head
build reads it and imports only the map entries that are new since then
([native cache](NATIVE_CACHE.md#templates)). The manager does not read the
record; a template without one gives the ordinary import.

The workspace record identifies the template in `template`. The
`template_start` field shows how the workspace started (`live` or
`snapshot`). For a fresh workspace, `template_miss` explains why the
manager could not reuse a template.

| `template_miss` | Meaning |
|---|---|
| `not_btrfs` | The state directory is not on Btrfs. |
| `no_match` | No template has the key, or the source gives no dependency digest. |
| `snapshot_error` | The template lock, the list of templates, the snapshot or live take of the selected template, or the cleanup of the taken tree failed. |
| `sync_error` | The snapshot could not be brought to the recipe. |

After each miss the manager prepares the workspace from an empty `data/`, as
it does without templates. A source that cannot be materialized fails there.
The fields are empty when the spec has no `template_project`.

### Seal

`Seal(handle, scope)` makes a template from a ready, retained head workspace,
under the key of the workspace in the given scope. The host calls it before
the release of an attempt when the controller asks for it
([host API](HOST-API.md#host-api)) and its own record of the attempt
allows it (the table above). The manager holds the use lock of
the workspace and the template lock. It does these steps:

1. It prunes the store (see [Prune and delete](#prune-and-delete)).
2. It checks the space. A seal needs 16 GiB of unallocated Btrfs space
   (`--template-min-unallocated-bytes` of `cuenca-host`). If the filesystem
   has less, the manager seals nothing.
3. It makes a snapshot of `data/` in a stage directory. In the snapshot, it
   writes `.cuenca-template-files.json`, the list of the head's sources that
   did not change since the manager published the workspace. Then it makes the
   snapshot read-only, and writes and synchronizes the record.

   The list contains a file of the recipe when its type, mode and size are
   equal to the recipe. Its change time, and that of each directory from its
   package root down to it, must not be later than that of `workspace.json`
   (the last file that publication writes). The check reads no file content.
   A rename of a directory changes the times of the directory and its parent,
   so a file that arrives with a renamed directory is not listed. A list that
   cannot be made is empty; a build then hashes each source.

   The template also keeps the head's `.lake` directory as the build left
   it, and Lake trusts the outputs whose traces match. This is why only a
   trusted build of a pushed commit enters the trusted scope.
4. It renames the stage directory to `templates/<handle>`. The rename
   publishes the template.
5. It writes the same list of sources into the workspace's own tree, for a
   later take of the workspace.
6. It prunes the store again.

A second seal of the same workspace returns the same template. A seal that
fails leaves the workspace as it is; the prune can still have removed
templates. The host logs the cause and continues with the
release.

### Prune and delete

A prune removes:

- unfinished seals, and entries without a valid record and snapshot
- templates with an obsolete format
- templates outside the trusted scope that were sealed more than 8 hours ago
  (the lifetime of a build session)
- templates over the count limits

The manager keeps the newest 2 templates of each key and the newest 6
templates of each scope and cache key. The templates of one scope or toolchain
therefore do not evict those of another.

Each seal prunes. The host's periodic maintenance also calls `PruneTemplates`
once a minute, so the store shrinks when no build seals. That call also
removes templates of retired cache keys, obsolete archive digests and
[other catalog generations](#templates).

Templates are a cache. `TemplateSource` gives the templates of every scope,
the trusted scope included, to the free-space loop of the host (package
`diskspace`), each with its seal time. The loop orders them by time with the
cache files
([operations](../../docs/operators/operations.md#cleanup-and-recovery)). The
source keeps a template whose live workspace a process uses, and it does not
wait for the template lock. A pass removes at most one template: Btrfs frees
the space of a deleted subvolume later, and the next pass measures it. Low
unallocated space does not cause a removal, because only a balance returns it.
When metadata cannot grow, Btrfs reports no free space. The manager logs each
removal with its cause.

`DeleteTemplate(id)` removes one template. `DeleteScope(scope, keep)` removes
every template of a scope other than the trusted one, except `keep`. The host
calls it after a session's seal, for the older states of the session, and when
the session ends. The removal of a template outside the trusted scope also
releases its live workspace, when one remains and no process uses it. A
workspace that started from the template keeps its own data. `Templates()`
lists the records, newest first, without a lock.

Btrfs metadata can grow only into unallocated space. A host with a Btrfs data
filesystem runs a filtered balance every 10 minutes when its unallocated space is
below the reserve ([operations](../../docs/operators/operations.md#cleanup-and-recovery)).

## Manager commands

Build the tools from `go/` with `go build -o /opt/cuenca/ ./cmd/...`. Capture
a [repository recipe](PREPARATION.md#commands) with `cuenca-prep`. Create a
spec file with the returned source digest:

```json
{
  "version": 1,
  "attempt_id": "edit-attempt-1",
  "participant_id": "worker-1",
  "source": {
    "format": "git-recipe-v2",
    "location": "/tmp/recipe.tar",
    "sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  },
  "cache_key": "leanprover--lean4---v4.37.0-rc1_arm64",
  "toolchain_sha256": "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
  "toolchain_root": "/opt/lean/default",
  "environment": {"LANG": "C.UTF-8"}
}
```

A workspace spec uses the selected sysroot as `toolchain_root`. The
standalone `cuenca-build --toolchain-root` flag takes its parent, the
bundle directory. The service passes the selected `frontend` ID with
the spec so each host can check the path against its own installation.

`cache_key` names the toolchain and architecture. `toolchain_sha256` identifies
its exact archive. Compatible participants must agree on both. The manager
also compares Lean and Lake version output. It does not hash installed tools.
The optional environment map contains host-local overrides. Execution applies the
prepared toolchain policy afterward ([SPEC.md](SPEC.md#3-path-roots)). These
overrides cannot set `LEAN_*`, `LAKE_*`, `ELAN_*` or `PWD`.

```sh
cuenca-workspace prepare --state /srv/workspaces --request spec.json
cuenca-workspace inspect --state /srv/workspaces --handle HANDLE
cuenca-workspace release --state /srv/workspaces --handle HANDLE
```

These operations print the workspace record as JSON with `version`, `handle`,
`state`, `spec`, and, when ready, `description_file`. The spec has format
version 1 and the record format version 2. The manager refuses a record of
another version. The error names the file, its version and the version that
the manager reads; a record without a version field has version 0. Errors go
to stderr and return exit code 1. Use `--request -` to read a spec from stdin.
The manager reads a local archive; source transport is separate. Preparation
verifies the root `lean-toolchain` and the controller selects the installed
toolchain before it places an attempt. The materializer uses that selection.

The manager stores `record.json`, `use.lock` and `data/work/` under each
handle, and [templates](#templates) in `templates/`. It synchronizes record
writes before it replaces them atomically. This supports recovery after a
process restart. It does not replace filesystem snapshots or backups for
machine or disk failure.

## Workspace description

The manager writes the workspace description, `workspace.json`, in the work
directory of a ready workspace. Its format version is 4 (`FlexibleVersion`).
Workers and head builds refuse a description of another version. The error
names the file, its version and the version that they read; a description
without a version field has version 0. A description has the identities of the
participant, the cache and the archive, environment overrides, a use lock, the
declared build directories and relative paths.

For a native checkout `workspace` names the repository and `lake_dir` names
the selected package's `.lake` directory. An empty `packages_file` selects
normal Lake resolution. The head and workers must agree on relative package
and build paths.

In this example, the root package is at the repository root. The recipe
uses `packages.json` to override the path of one dependency, `Cli`.

```json
{
  "version": 4,
  "attempt_id": "edit-attempt-1",
  "participant_id": "worker-1",
  "source_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "cache_key": "leanprover--lean4---v4.37.0-rc1_arm64",
  "toolchain_sha256": "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
  "workspace": "workspace",
  "lake_dir": "workspace/.lake",
  "packages_file": "packages.json",
  "build_directories": [
    "workspace/.lake/build",
    "workspace/.lake/packages/Cli/.lake/build"
  ],
  "use_lock": "/srv/workspaces/HANDLE/use.lock",
  "environment": {"LANG": "C.UTF-8"},
  "toolchain_root": "/opt/lean/default",
  "toolchain": {
    "platform": "linux/arm64",
    "lean": "exact output of lean --version",
    "lake": "exact output of lake --version"
  }
}
```

`workspace`, `lake_dir` and `packages_file` resolve below the directory of the
workspace description. Paths must be clean and relative; `.` is allowed.
Redirected paths are rejected. Both writable roots need matching attempt
markers. `lake_dir` is the package's `.lake` directory. It names the artifact
transfer root. The recipe puts dependency checkouts under its `packages/`
directory.
`source_sha256` is the digest of the source object. The toolchain and the use
lock use absolute host-local paths. The optional `dependency_sources_sha256`
identifies the dependency packages of a Git recipe without the root package.
The optional `root_config_sha256` identifies the root package's configuration
inputs. Both are parts of the key of a [template](#templates), and a workspace
has a key only with both.

The manager must keep corresponding root relationships and dependency layouts
compatible across participants. Path translation uses four roots: workspace,
artifact root, toolchain bin and toolchain root ([SPEC.md](SPEC.md#3-path-roots)).

A consumer holds the use lock before it loads and validates the workspace
description. It holds the use lock for execution and passes it to child
processes. The manager must keep the use lock at the same path, outside the
data it removes during release. A ready record alone does not grant permanent
access to files; the use lock can fail once release has begun.

## Supervised build on one host

These standalone examples are for local development. A deployed build is an
attempt that the request controller places. [BUILDS.md](BUILDS.md) describes
the options, the result directory and the cleanup.

```sh
cuenca-build --state /srv/workspaces --result /tmp/build-result \
  --attempt-id edit-attempt-1 --bundle /tmp/source.tar --digest SOURCE_SHA256 \
  --toolchain-root /opt/lean --cache-key CACHE_KEY --toolchain-sha256 TOOLCHAIN_SHA256 \
  --workers 2 --slots 2 -- Main
```

Use a new result directory outside the manager's state. The worker and stub
binaries default to the runner's directory; override with `--bin-dir`. The
runner prepares `head` and `worker-1` through `worker-N`, validates source,
cache and toolchain archive identities, then starts the workers on OS-assigned
loopback ports. With `--output archive` (the default), `artifacts.tar` holds
the head's complete artifact root, including dependency sources under that
root.

## Remote hosts

Provision the same runtime and installed toolchain set on the head and workers.
The runtime contains external tools. Each toolchain archive supplies Lean and
Lake with an installed frontend. Paths may differ.

Make an ML-DSA-87 key and a certificate for the head and for each host (the
`openssl` commands of the installer). On each host, make a trust file that
gives the head's certificate the role `head` (package `servicetls`). Start this
service on each worker host:

```sh
cuenca-host --state /srv/cuenca --listen 0.0.0.0:8090 \
  --advertise-host worker-1 --identity-key /etc/cuenca/identity/key.pem \
  --identity-certificate /etc/cuenca/identity/cert.pem --trust /etc/cuenca/trust.json \
  --toolchains /opt/cuenca/software/toolchains.json \
  --worker /opt/cuenca/worker \
  --max-workers 8 --max-slots 8
```

`--max-running-attempts` (default 0) lets the machine also run attempts as a
head ([attempts on a machine](HOST-API.md#attempts-on-a-machine)).
Set `--head-worker-slots` to the same value as the build launcher. Zero means
that attempts need a remote worker; the default `-1` reports unknown capacity.
The controller permits a head-only attempt only with positive advertised
capacity.

`--worker-lease` (default 30 s, from 10 s to 30 min) is how long a start or a
renewal keeps a build's worker alive. Use a longer lease for a worker host on
a slow or unstable path to the head, so that a short network gap does not end
its worker. When a build ends without a stop, its worker stays for the length
of the lease. A read of the worker's state does not extend its lifetime.

Create a JSON file on the head. Each entry requests one worker process. Repeat a
host URL to request several participants on the same host:

```json
[
  {"url": "https://worker-1:8090", "certificate": "-----BEGIN CERTIFICATE-----\n..."},
  {"url": "https://worker-2:8090", "certificate": "-----BEGIN CERTIFICATE-----\n..."}
]
```

```sh
cuenca-prep capture --format git-recipe-v2 \
  --source /src/project --output /tmp/source.tar
cuenca-build --state /srv/head-workspaces --result /tmp/build-result \
  --attempt-id edit-attempt-1 --bundle /tmp/source.tar --digest SOURCE_SHA256 \
  --toolchain-root /opt/lean --cache-key CACHE_KEY --toolchain-sha256 TOOLCHAIN_SHA256 \
  --hosts hosts.json --identity-key head-key.pem --identity-certificate head-cert.pem --slots 2 \
  --coordinator-listen 0.0.0.0:0 --coordinator-host head -- Main
```

`SOURCE_SHA256` is the digest that capture prints. Remote mode uses the number
of host entries and ignores `--workers`. The head stays on the runner's host.
The coordinator, worker gRPC ports and worker artifact ports must be mutually
reachable. Workers bind OS-assigned ports and advertise the configured host
name.

The host control API uses mutual TLS. Each build also creates a
separate capability for its coordinator, worker RPCs, and artifact transfers
([SPEC.md](SPEC.md#2-protocols-and-ports)). These transports need an encrypted
network, such as the deployment's WireGuard overlay.

Workspace ownership is not an OS sandbox. Use the offline executor on all
compiler workers and the project-profile route for head Lake isolation
([offline execution](SERVICE-CONTRACTS.md#offline-compiler-execution)). The
shared cache stays one trust domain for approved repositories and hosts.

[The host API](HOST-API.md#host-api) lists the resources. An uploaded
source object is limited to 8 GiB. Network preparation requests identify blob
locations as `sha256:DIGEST`. The service maps these to its private store. It
accepts only a cache key and archive digest from its installed table, with
the configured source format and no environment overrides. Persistent workspace
records contain the resolved host-local blob paths. Unknown JSON fields fail.

Worker start is idempotent for the same active request. Changed requests and
completed attempts fail. The host limits the active process count and the total
requested slots; the defaults are eight workers and the Go runtime's CPU count.
These admission limits complement the worker's job slots. Configure container or
host memory and CPU limits separately.

A closed lifetime pipe stops workers after host supervisor death, including
`SIGKILL`. Shutdown requests a graceful exit, then kills the worker process
group after ten seconds. Inherited use locks protect any surviving compiler
files from release. A restarted supervisor marks unfinished process records
`interrupted`; it keeps workspace records and does not replay execution. A
worker log keeps at most 7 MiB ([BUILDS.md](BUILDS.md#result-directory)).
Source objects expire one day after their last use
([retention](REQUEST-STORE.md#retention)); tombstones stay. The host has no
aggregate quota and releases an orphaned workspace only on request. Results
record host URLs and handles, but no bearer credentials.

## Lake's artifact cache

The workspace description's environment policy sets `LAKE_ARTIFACT_CACHE=false`
and clears `LAKE_CACHE_DIR`. A build with a native cache profile turns the
cache on for the head's Lake only ([NATIVE_CACHE.md](NATIVE_CACHE.md)).

## Host maintenance lock

`cuenca-host --maintenance-lock PATH` names the maintenance lock. The
deployment's maintenance mode takes it so that the host admits nothing. The
default is `maintenance.lock` below the host state directory. Mutating API
requests hold a shared nonblocking file lock on it. Maintenance holds the same
file exclusively, checks active processes, and keeps the lock until the
installation completes. Requests that only read stay available. A blocked
mutation returns HTTP 503 with `Retry-After: 1`. Source expiry removes nothing
during maintenance. The host service and the maintenance mode must use the same
lock file. Do not replace or remove the lock file while either service runs.
