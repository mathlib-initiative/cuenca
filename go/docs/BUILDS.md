# Builds

A build is the run of one attempt: one run of `cuenca-build` with an attempt
ID that is used once. The build prepares a workspace for the head and for each
worker, runs a coordinator inside its own process, starts the workers, runs
the selected build frontend on the head, writes `result.json`, and releases
what it prepared. The coordinator ends with the build. The package
`internal/buildrun` implements it; `cmd/cuenca-build` reads the options.

An attempt ID identifies one prepared build. It does not identify a branch,
project, Git commit, or reusable cache entry. Two concurrent builds of the
same source object still need separate builds and writable directories.

The source digest identifies source contents; the attempt ID identifies
execution ownership; the assignment ID identifies one coordinator reservation
([SPEC.md](SPEC.md#42-assignassignreq--assignresp)). A later editor change
needs a new source object and a new build, even without a commit.

The worker checks the attempt ID on execution requests and artifact transfers.
The coordinator scopes assignment and artifact discovery by attempt ID. Neither
compares source digests. The build compares the workspace descriptions of all
participants (see [Start](#start)). The worker's ownership marker does not hash
or freeze files.

## Two ways to run a build

The deployed service runs only attempts. The host service of a machine accepts
attempts from the request controller, and a unit of the deployment runs each
one as `cuenca-build --attempt NAME --host-state DIR --peers FILE
--identity-key FILE --identity-certificate FILE`
([attempts on a machine](HOST-API.md#attempts-on-a-machine)). The
attempt gives the build its name, source object, Lake arguments, output,
project, worker hosts, worker slots, late worker ceilings, scheduler and
deadline. The result directory and the cancel file lie in the attempt store,
and the build uses the workspace manager of the host service.

- `--attempt` refuses `--state`, `--result`, `--bundle`, `--digest`,
  `--attempt-id`, `--hosts`, `--worker-cache`, `--output`,
  `--keep-failed-head`, `--deadline`, `--cancel-file`, `--lake-cache-profile`
  and Lake arguments. It requires `--host-state`, `--toolchains`,
  `--identity-key` and `--identity-certificate`; without them the process
  ends before it takes the attempt. The attempt selects its archive from that
  host table.
- When the attempt names no worker host, the build starts `--workers` local
  workers.
- When `LEAN_NUM_THREADS` is unset, the attempt sets it to the slots that the
  build can use (`attemptrun.LakeThreads`).
- The controller requests a slot budget for every attempt. Standalone
  builds also pass the slot budget. Both replace inherited scheduler settings.
- An attempt that neither publishes nor builds clean starts its remote workers
  on demand, and an attempt can receive late workers while Lake runs
  ([placement](CONTROLLER.md#placement)).

Without `--attempt`, a build runs standalone with its options on a local
workspace manager. The local harnesses in `local_sim/` and the container tests
use this mode; no deployment starts it. [The workspace manager
guide](WORKSPACE-MANAGER.md#supervised-build-on-one-host) shows examples.
Positional arguments after the options are the arguments of `lake build`.

## Options

| Option | Default | Meaning |
| --- | --- | --- |
| `--state DIR` | | State directory of the local workspace manager. Required without `--attempt`. `git-recipe-v2` keeps its Git mirrors in `DIR/git-mirrors`. |
| `--result DIR` | | New directory for the result and the logs, outside the manager's state. Required without `--attempt`. |
| `--bundle FILE`, `--digest SHA256` | | The frozen source object and its SHA-256. |
| `--attempt-id ID` | | The attempt ID. |
| `--source-format` | `git-recipe-v2` | The only supported format ([PREPARATION.md](PREPARATION.md)). |
| `--toolchain-root DIR` | | The installed bundle directory containing `default/`. Required for standalone builds. |
| `--frontend ID` | `default` | Installed frontend ID for a standalone build. An attempt supplies its own selection. |
| `--cache-key KEY` | | Stable toolchain and architecture namespace for a standalone build. |
| `--toolchain-sha256 SHA256` | | Archive digest for a standalone build. |
| `--toolchains FILE` | | Installed host table for attempt mode. |
| `--bin-dir DIR` | directory of `cuenca-build` | Holds `worker` and `stub`. |
| `--workers N` | 2 | Local worker processes. With `--hosts`, one worker on each listed host instead. At most 64. |
| `--hosts FILE` | | JSON array of worker host endpoints (`url`, and `certificate`, the PEM of the host service's certificate). Needs `--identity-key` and `--identity-certificate`. |
| `--identity-key FILE`, `--identity-certificate FILE` | | The key and certificate with which the build calls its worker hosts (mutual TLS). On a head, those of its host service. Required with `--attempt`. Others must not be able to read the key file. |
| `--slots N` | 1 | Job slots of each worker. |
| `--head-worker-slots N` | 0 | Job slots of the head worker, a worker on the head's own files. A build needs a worker or head worker slots. |
| `--host-slots N` | 0 | Bounds the compilers of the head worker together with those of every worker that uses the slot directory of the same workspace manager state (`host-slots/`; the host service's workers use it too). Local workers use it too. 0 for no bound. |
| `--coordinator-listen ADDR` | `127.0.0.1:0` | The coordinator's listen address. |
| `--coordinator-host HOST` | | The host name that workers and stubs use for the coordinator and the head worker. Required with worker hosts. |
| `--ready-timeout D` | 30s | How long the build waits for its workers to register. |
| `--assign-ttl D` | 30m | The coordinator's assignment lifetime ([SPEC.md](SPEC.md#47-liveness-heartbeats-eviction-assignment-ttl)); 0 means 30m, a negative value disables expiry. The stub renews each assignment every TTL/3, so the TTL bounds how long a dead stub holds a slot, not the job length. |
| `--output O` | `archive` | `archive` (`artifacts.tar`), `none`, or `head` (keep the head workspace of a build that succeeded, for native cache publication). |
| `--keep-failed-head` | off | With `--output head`: keep the head workspace also when Lake ran to its end with failed jobs. A build whose Lake was stopped or killed keeps nothing ([why](#when-a-workspace-can-be-reused)). |
| `--output-timeout D` | 2m | Deadline of the archive capture. Large builds need a larger value. |
| `--release-timeout D` | 2m | Deadline of the release of one workspace at the end. |
| `--deadline D` | 0 | Longest time of the build; 0 for none. |
| `--cancel-file FILE` | | A signal is a cancellation only when this file exists. Without the option, every signal is a cancellation. |
| `--drop-setup` | off | Delete setup files after a successful job. The Lake adapter retains setups for deferred IR. |
| `--worker-cache` | off | Fresh worker workspaces; workers fetch the inputs that each job needs ([NATIVE_CACHE.md](NATIVE_CACHE.md)). |
| `--lake-cache-profile FILE` | | Operator-owned native Lake cache profile of a standalone build ([NATIVE_CACHE.md](NATIVE_CACHE.md)). |
| `--lake-cache-profiles DIR` | | With `--attempt`: the installed per-project profiles, `DIR/<cache key>/<project>/profile.json`. Needs the offline executor and the worker cache; it does not combine with `--lake-cache-profile`. |
| `--cache-outbox DIR` | | Keep successful native pack archives of local workers. |
| `--executor-mode`, `--executor-rootfs`, `--executor-bubblewrap` | `trusted` | The execution profile that the build passes to its local workers ([offline execution](SERVICE-CONTRACTS.md#offline-compiler-execution)). |
| `--attempt NAME`, `--host-state DIR`, `--peers FILE` | | Run an attempt of the machine's host service (above). |

## Start

1. The build refuses a result directory inside the workspace manager's
   state, then creates the result directory. From here, every end of the
   build writes `result.json`, also one that refuses its options. An error
   before step 4 ends the build as `failed`, `infrastructure`, `setup`, with
   nothing to clean up.
2. It checks the options, creates `tmp/` in the result directory, and starts
   the deadline timer.
3. It derives the handle of the head and of `worker-1` to `worker-N` from the
   attempt name.
4. It writes `result.json` with the state `preparing` and every handle, before
   it changes any workspace.
5. It prepares the workspaces.
   - The local workspace manager prepares the head and the local workers in
     turn. The worker hosts prepare in parallel with each other and with the
     head.
   - For a worker host the build first reads `/v1/info`. The host must have
     the same host API version, Cuenca revision, cache key, archive digest
     and source format. The build then uploads the source object and asks the
     host to prepare.
   - When one preparation fails, the build waits for the other hosts, so that
     the cleanup releases every workspace that a host made.
   - The build checks each workspace description against the attempt ID, the
     source digest, the cache key, the archive digest, the toolchain of the
     head and the head's root layout.
   - The build holds the use lock of each local workspace until the cleanup.
   - With `--worker-cache` or workers on demand, remote workers prepare while
     the build runs, and Lake starts without them.
6. It prepares the head's dependency cache: the Mathlib cache or the native
   cache imports ([NATIVE_CACHE.md](NATIVE_CACHE.md)).
7. It starts the coordinator, which writes `coordinator.log`. With head worker
   slots, it picks the head worker's port first, because the stubs must know
   that address.
8. It starts the workers: local workers as child processes in their own process
   groups, remote workers in parallel through their host services, and then
   the head worker. For each remote worker it renews the execution lease
   every `min(2 s, lease/6)`, each renewal with a timeout of `min(5 s, lease/4)`.
   When a host answers a start with a lease outside 100 ms to 30 min, the
   build stops that worker, and the start fails.
9. It waits until the workers that it starts with have registered with the
   coordinator, within `--ready-timeout`. When remote workers prepare while
   the build runs, it waits only for the head worker.
10. It writes the state `building` and runs the selected frontend in the
    head workspace with the stub as `LAKE_WRAPPED_EXEC`.

The [Lake driver](../../lake/README.md) uses the selected toolchain's Lake libraries.
The controller selects an installed ID from `projects.<id>.build.frontend`.
The standalone CLI accepts `--frontend`. Both resolve the same ID on
every host. `internal/frontend` checks the protocol marker and constructs
the final command, including package overrides and the output map.
`internal/buildcontext` runs that command with the same locks, sandbox and
process supervision as the other head commands. Dependency preparation and
cache imports call the selected installation's Lake directly. The
archive digest covers every included installation. Workspace templates and prepared
recipes distinguish frontends. Native artifact maps keep the same namespace.
The Lake driver uses the compiler slot budget for named targets too.

A local worker that exits, or a coordinator that stops with an error, cancels
the build.

A remote worker is lost when it ends. It is also lost when renewals fail and
the next one could not finish within the lease. The build then stops the
renewals, asks the host to stop the worker, and writes
`builder lost: participant=… host=… error=…` to the build log (to its standard
error before Lake starts). The build continues while it has a head worker,
another started remote worker, or an initial remote worker that still prepares. The loss of
the last such capacity cancels the build with the reason `lost`. The build
releases a lost worker's workspace at the end like the others. If the host is
still unreachable then, `cleanup_error` names the release
([SPEC.md](SPEC.md#12-failure-mode-reference)).

### Environment of Lake and the stubs

The build removes every inherited `LAKE_DIST_*`, `LAKE_STUB_*` and
`LAKE_WRAPPED_EXEC` variable, then sets `LAKE_DIST_COORDINATOR`,
`LAKE_WRAPPED_EXEC`, `LAKE_DIST_HEAD_WORKER`, `LAKE_DIST_SCHEMA=2`,
`LAKE_DIST_TOKEN` (the build capability), `LAKE_DIST_PRODUCED_LOG`,
`LAKE_DIST_FAULT_LOG`, `LAKE_DIST_LOG_FILE` and
`TMPDIR`. It clears `GODEBUG`, whose diagnostics would enter Lake's module
traces. With their options it also sets `LAKE_DIST_DROP_SETUP`, `HOME`
(for the sandboxed Lake of a native cache head) and `LAKE_CRITICAL_PATH_SLOTS`
(the critical-path scheduler). `buildcontext.Build` adds `LAKE_DIST_ATTEMPT`,
`LAKE_DIST_HEAD_WORKSPACE`, `LAKE_DIST_HEAD_LAKE_DIR`, the toolchain policy of
the workspace description and, with a remote-pack cache profile,
`LAKE_DIST_PACK_LOG`. It runs Lake in its own process group. The
[Go guide](../README.md#stub) describes the stub environment.

### Temporary files

The tool adapter writes each temporary manifest under `TMPDIR`, which is
`tmp/` in the result directory. The result directory is on the state
filesystem, so a build with many concurrent jobs cannot fill a small `/tmp`
filesystem. The build removes `tmp/` at every end. A measurement harness that
copies manifests must use the supplied manifest path and not copy into `/tmp`.

### Manifest schema

Every build uses manifest schema 2 with closure node schema 1
([LAKE-CONTRACT.md](LAKE-CONTRACT.md)). The frontend publishes the node
before dispatch. The Lake driver sends the complete setup that Lake
produces. The worker translates its paths.
Missing inputs use bounded missing lists ([SPEC.md](SPEC.md#53-precheckprecheckreq--precheckresp)).

## Outcome

When Lake exits, the build decides its own outcome:

- A signal ended Lake: the reason is `killed`.
- Lake exited with a status other than 0 and `faults.log` names at least one
  job, or cannot be read: the reason is `executor`, not a build failure.
- With cached workers, a build file that changed on the head after Lake
  started and that the produced log does not name fails the build with the
  reason `setup`, also after a failed build. Lake's traces, hashes and setup
  files do not count.
- With `--output head`, a produced output outside the declared build
  directories prevents workspace retention, and the build fails with
  `outputs`.

The end of the build then sets `result.json` in this order of precedence:

1. Lake ran to its end and nothing above failed: `failed` with `build` for a
   status other than 0; `failed` with `outputs` when a requested output (the
   archive, the retained head) was not captured; otherwise `succeeded`.
2. The deadline passed: `failed`, `infrastructure`, `deadline`.
3. A signal stopped the build and it is a cancellation (see `--cancel-file`):
   `cancelled`.
4. A signal stopped the build otherwise: `failed`, `infrastructure`,
   `interrupted`.
5. Every other end is `failed`, `infrastructure` with the reason that the
   build found (`killed`, `executor`, `setup`). Without one, the reason is
   `lost` when a worker or the coordinator was lost, a worker host was not
   reached or refused a request, or the workers did not register in time.
   Otherwise it is `setup`. A worker host with another Cuenca revision,
   environment or source format counts as `setup`.

`template`, `template_start` and `template_miss` say how the head workspace
started ([templates](WORKSPACE-MANAGER.md#templates)). They do not change the
outcome: Lake decides what is up to date in each case, and its log shows the
restored and compiled modules.

[The host API](HOST-API.md#attempt-and-result) defines the
fields of `result.json` and the meaning of each state and reason. Errors of the
cleanup do not change the state. The exit status of `cuenca-build` is 0 for
`succeeded`, Lake's status for a build failure, and 1 otherwise; the command
also prints the result as JSON on its standard error. An attempt that has
already run, was cancelled before its start or comes too late runs nothing and
exits with 1.

## Cleanup

The build reads why it ended before the cleanup, so a signal during the
cleanup does not change the outcome. Then it:

1. Cancels Lake and the stubs, stops admitting late workers, reads the
   coordinator's status for `remote_jobs` and `progress.json`, records the job
   sums of each participant in `hosts`, and writes `metrics.json`.
2. Sends SIGTERM to the local workers and the head worker, and asks each
   worker host to stop its worker and send its log, with 20 s for both. The
   hosts do this at the same time as the next steps.
3. Waits 10 s for each local worker, then kills its process group.
4. Writes `artifacts.tar` from the head's Lake directory with `--output
   archive`, also after a failed build, unless the head output audit
   failed. The capture has `--output-timeout`.
5. Closes its use locks. With `--output head`, it asks the workspace manager
   to keep a reusable workspace after success or, with `--keep-failed-head`,
   after a compiler failure. If the manager cannot record retention, the
   build keeps the workspace and sets `head_recovery_required`.
6. Decides the state ([Outcome](#outcome)) and writes `result.json`, with
   each workspace still to release as a cleanup line.
7. Waits for the remote workers' stops and logs and for the coordinator,
   closes the logs and removes `tmp/`.
8. Releases the workspaces, each within `--release-timeout`: the worker hosts
   at the same time, then the local workspaces in reverse order, the head
   last. It leaves the head workspace in place if archiving or retention
   failed, or if a later step needs the workspace.
9. Writes the final `result.json` with `cleanup`, `cleanup_error` and
   `logging_error`.

### When a workspace can be reused

`buildrun.headReusable` requires a Lake directory, a complete `produced.log`
and a Lake process that ran to completion. A compiler error is acceptable.
A missing log entry can prevent the audit of declared outputs.
Publishing attempts and session attempts both keep the head, also after a
compiler failure, as `--output head --keep-failed-head` does.

A killed or cancelled Lake process leaves the workspace unsafe for reuse.
The order of writes differs between compilation and cache restoration.

- A compile job is safe at any stop. Lake deletes the trace of a module before
  it builds the module and writes the trace after the outputs. A stopped job
  leaves outputs without a trace, and Lake builds the module again.
- A cache restore is not safe. Lake writes the trace first and restores the
  outputs after it. It keeps an output file that exists and checks only that
  the files exist. A copy of an artifact is not atomic, and `leantar` writes
  the outputs and the trace of an unpacked archive itself. A Lake that stopped
  inside a restore can leave a missing or truncated output under a trace that says
  that the module is up to date. A later Lake restores a missing file, but it
  accepts a truncated file.

### Incomplete cleanup

`cleanup` is false, and `cleanup_error` says why, in these cases:

- A worker did not stop, or its log was not fetched.
- `tmp/` was not removed.
- A workspace was not released, or a failed preparation may have left a
  workspace on its host.

A busy release leaves that workspace intact, and the build still releases the
other handles. A successful build can therefore have a cleanup error.

After an abrupt end of `cuenca-build`, read the handles in `result.json`, stop
surviving processes, and release the workspaces through the workspace manager.
`cuenca-build` does not resume a build or reconnect to its workers. Remote
workers stop when their leases run out.

## Result directory

| File | Content |
| --- | --- |
| `result.json` | The result. Written atomically through `result.json.tmp` at each change of state and at the end. |
| `progress.json` | Job progress of a running build, for observation. |
| `build.log` | Lake's standard output and error. `cuenca-build` also writes them to its own. |
| `coordinator.log` | The coordinator's records. |
| `stub.log` | The records of every stub. |
| `worker-N.log` | The standard streams of local worker N, or the log of remote worker N that its host kept. |
| `worker-head.log` | The standard streams of the head worker. |
| `metrics.json` | The coordinator's job reports, chooser cost and each worker's counters, as protobuf JSON. Absent when the coordinator did not answer. |
| `produced.log` | Head outputs declared by jobs and cache restores. The Lake driver includes unchanged module artifacts. |
| `faults.log` | One line for each job that ended with an executor error: the exit status and the manifest path. |
| `lake-outputs.jsonl` | The native output map of a native cache build ([NATIVE_CACHE.md](NATIVE_CACHE.md)). |
| `cache-packs.jsonl` | Hints of finished native packs ([early uploads](NATIVE_CACHE.md#early-uploads)). |
| `head-cache-preparation/` | Logs of the head's dependency cache preparation. |
| `worker-cache-inputs` | The frozen cache inputs of the workers, with `--worker-cache`. |
| `artifacts.tar` | The head's Lake directory, with `--output archive`. Written through `artifacts.tar.tmp`. |
| `tmp/` | `TMPDIR` of Lake and the stubs. Removed at the end. |

A file is absent when the build ended before the step that writes it, or
when no job wrote to it.

Diagnostic logs keep a fixed prefix and recent output (`internal/diaglog`).
The content limits are 32 MiB for `build.log`, 16 MiB for `stub.log`, and
7 MiB for each coordinator, worker, or cache-preparation log; a host's log of
a worker has the same 7 MiB. A bounded state record adds at most 4 KiB;
filesystem allocation adds overhead. These limits do not bound build outputs,
correctness journals, or external container and system logs.

The local `.log` file contains the prefix. `.tail0` and `.tail1` contain fixed
tail segments; `.state` records their order and committed sizes. `.lock`
serializes writers, including separate stub processes. The host log APIs and
the build archive assemble these pieces into ordinary text, with an
omitted-byte marker. Small logs have identical bytes. A direct read of only the
local `.log` file does not include its tail. A live reader fails explicitly if
rotation replaces a tail that it has not read; it can request a fresh view.
Finished logs are stable.

After a diagnostic write failure, the runtime still drains the child's output,
and the compiler outcome does not change. The build and worker status report
`logging_error`; a stub reports its first file failure with its other stderr
records. A stub that cannot open `stub.log` keeps all its records for stderr
and runs the job. A stub writes these records to stderr only when the job ends
with an executor error.

The runtime keeps `produced.log`, `cache-restored.log`, `faults.log`, output
maps, and terminal metadata without rotation. A write failure in these files
affects correctness. For example, a stub that cannot write `faults.log` writes
the error to its standard error, and the build then reports the failure as
`build`.

## Limits

The attempt ID selects routing. A separate random build capability authorizes
runtime RPCs and artifact transfers ([SPEC.md](SPEC.md#2-protocols-and-ports)).
Use trusted hosts and an encrypted network; the capability does not encrypt
traffic. The offline executor and the head Lake sandbox isolate writable build
state. Shared cached content stays one trust domain and gives no
confidentiality between tenants.

Apply CPU, memory and disk budgets through the launcher or containers. The sum
of worker slots must fit the host budget.

Path-based prechecks rely on matching, fixed source objects. The coordinator
finds artifacts only within one build. A build starts warm from a
[native Lake cache](NATIVE_CACHE.md). Workers can also reuse verified inputs
from the [worker input cache](WORKER-INPUT-CACHE.md).

`../../local_sim/native-e2e.sh` runs real Lean jobs through `cuenca-build`,
including concurrent builds with different uncommitted sources and a later
edit in a fresh build ([the Go guide](../README.md#build-and-test)).
