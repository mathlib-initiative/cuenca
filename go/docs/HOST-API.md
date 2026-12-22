# Host API

The [controller](CONTROLLER.md) asks a host to prepare sources and run an
attempt. The head also calls other hosts to start workers. Both use the
same HTTPS service with different [permissions](#authentication).
See [attempt execution](#attempts-on-a-machine), the [attempt result](#attempt-and-result)
and [trust boundaries](#trust).

## Authentication

The host service of a machine owns that machine's workspaces, workers,
attempts and source preparations. It serves mutual TLS (package
`servicetls`) with TLS 1.3 and HTTP/1.1 only. It takes its key and certificate
from `cuenca-host --identity-key` and `--identity-certificate`. The trust file
(`--trust`) lists the callers' certificates and their roles. A caller whose
certificate is not in the trust file gets no connection.

The service reads the trust file again when its inode, modification time or
size changes. A writer must replace the file atomically: a new file, then a
rename. When the file cannot be read or is not valid, the service refuses
every new connection and logs a warning once for each change of the file.

A certificate outside its validity period affects only its own caller or
receiver:

- The service logs a warning when it reads the trust file, and refuses only
  that caller.
- A caller logs a warning for such a receiver certificate, or for one that is
  not a certificate of the receiver's service. Only its calls to that receiver
  fail. The receiver is a machine of the controller, a peer of a head, or a
  host of the cache service.

The role selects the routes; another route gets 403:

| Role | Routes |
|---|---|
| `controller` | the control API, `PUT /v1/update` and `PUT /v1/topology` |
| `head` | the routes that a head calls on its worker hosts: `GET /v1/info`, `GET /v1/status`, `/v1/sources/`, and `/v1/workspaces` and `/v1/workers` with their subpaths. The activation of an owner-managed worker reads `GET /v1/status` from a head |
| `cache` | `/v1/cache-outbox/` and `/v1/cache-store/` |
| `observer` | `/v1/observation/` |
| `admin` | every route except `PUT /v1/update` and `PUT /v1/topology` (the machine's own certificate, for root programs on the machine); only a caller on the same machine (a loopback address, or the local address of the connection) |

The control API is every route that is not in the rows of `cache` and
`observer`. A new route of the control API is for the role `controller` only,
until it is added to the routes of `head`. During host maintenance a request that changes something gets
HTTP 503 and `Retry-After`; a request that only reads is served
([maintenance lock](WORKSPACE-MANAGER.md#host-maintenance-lock)).

## Status and updates

| Resource | Operation |
|---|---|
| `GET /v1/info` | `version` (`InfoVersion`), the source format, the full toolchain table, the Cuenca revision and `update_pin`, the ID of the installed update pin (absent on a host without one). On an owner-managed worker, `invitation`: the `sha256`, `generation` and `peer_revision` of the invitation that the owner installed. The host reads them from its invitation file (`cuenca-host --invitation`), which also has `complete`; the field is present only when `complete` is true. The operator's activation probe compares it with the last exported invitation. Worker-only hosts also report `topology` with `revision`, `sha256` and `complete` from the local installer's receipt. |
| `PUT /v1/topology` | Only the role `controller`. Stage a full snapshot with a positive `revision`, hex `sha256` and base64 `data` and `signature`. Maximum request size is 8 MiB. Success means staged. The controller waits for the corresponding complete receipt in `GET /v1/status`. The local installer verifies the operator signature over the decoded data and rejects rollback or conflicting revisions. A host without `--topology` answers 404. |
| `PUT /v1/update` | Only the role `controller`. Give the host the update pin of the configuration. The service keeps a pin of other software than the installed one in memory. When no worker, attempt or preparation is active and the service has run for 10 minutes (`UpdateRetry`), it takes the maintenance lock, writes the pin file (`cuenca-host --update-pin`) and ends; it installs the pin at its next start. A host without `--update-pin` answers 404. |
| `GET /v1/status` | The information of `/v1/info` and the state of the machine ([Status fields](#status-fields)). It names no path. |

### Status fields

| Field | Contents |
|---|---|
| `info` | The reply of `GET /v1/info`. |
| `workers`, `max_workers`, `max_slots` | The workers that have not ended, each with its attempt and its slots, and the admission limits. |
| `attempts`, `max_running_attempts` | The attempts that have not ended, and their limit. |
| `head_worker_slots` | The compiler slots of each attempt's head worker (`cuenca-host --head-worker-slots`), absent when unknown. |
| `preparations`, `max_preparations` | The source preparations that have not ended, and their limit. |
| `free_bytes`, `total_bytes` | The free and total space of the state filesystem. |
| `min_free_bytes` | The free space below which the machine takes no attempt (`cuenca-host --min-free-bytes`); zero for no check. |
| `unallocated_bytes` | The Btrfs unallocated space of the state filesystem, absent when the filesystem is not Btrfs. Metadata grows only into this space, so a low value can fail file creation while `free_bytes` is high. |
| `templates`, `templates_omitted` | At most 64 sealed [workspace templates](WORKSPACE-MANAGER.md#templates), newest first, each with `id`, `key` and `sealed_at`, and the count of the rest. |
| `seal_reserve_bytes` | The unallocated space that a template seal needs. |
| `system_free_bytes`, `system_total_bytes` | The filesystem that holds `/var/lib` and the data image. |
| `disk` | The free-space loop of the state filesystem ([operations](../../docs/operators/operations.md#cleanup-and-recovery)): `free_bytes`, `total_bytes`, `target_bytes`, `last_pass`, `last_complete`, `error`, and `tasks`, each with `name`, `removed`, `removed_bytes`, `skip`, `consecutive_skips` and `kept`. |
| `cleanup` | The cleanup tasks outside the loop: `sources`, `workspaces`, `worker-records`, `retired-stores` and `outbox-cleanup/<cache key>`. Each has `name`, `last_run`, `last_complete`, `removed`, `removed_bytes`, `skip`, `consecutive_skips`, `error` and `counts` (`stale` and `unreadable` workspaces, `invalid_receipts`). |
| `oom_retries`, `memory_waits` | Counts of exclusive retries after a memory kill and of waits for memory, across the builds of this machine. |

## Sources, workspaces and workers

| Resource | Operation |
|---|---|
| `HEAD`, `PUT /v1/sources/{sha256}` | Ask for, or store, a source object. The host verifies the digest. An object leaves the host when nothing has used it for the retention time ([Retention](REQUEST-STORE.md#retention)). |
| `PUT`, `GET`, `DELETE /v1/preparations/{name}`, `POST .../cancel`, `GET .../log` | Start, inspect, cancel and release a source preparation; read the tail of its sandbox log. The same spec again gives the same answer. A release of an unknown name answers 204. |
| `POST /v1/workspaces`, `GET` and `DELETE /v1/workspaces/{handle}` | Prepare, inspect and release a workspace. |
| `POST /v1/workers`, `GET` and `DELETE /v1/workers/{handle}`, `POST .../renew`, `GET .../log` | Start, inspect, stop and renew a worker; read its log. The release of the worker's workspace deletes the log of a worker that has ended; the log of such a worker then answers 404, as for an unknown worker. |

## Attempts

| Resource | Operation |
|---|---|
| `PUT /v1/attempts/{name}` | Take an attempt: run one build on this machine as its head. A second call with the same content changes nothing. |
| `GET /v1/attempts/{name}` | The attempt: `starting`, `running` or `ended`, and for an ended attempt the build's `result.json` when there is one: a regular file of at most 1 MiB with valid JSON. |
| `PUT /v1/attempts/{name}/workers` | Record the late workers of the attempt: the whole list of `{"name", "slots"}`, in admission order. The stored list must be its prefix; the same list again changes nothing. New names must be peers of this machine and fit the attempt's `max_late_workers` and `max_late_slots`. An ended attempt takes no new worker. The build reads the list and the peers file while Lake runs. |
| `POST /v1/attempts/{name}/cancel` | Ask the attempt to stop as a cancellation. An attempt that has not started does not start. |
| `GET /v1/attempts/{name}/log` | The build log. A link or a special file in its place is no build log (404). Without a query, all retained diagnostics, with `Cuenca-Log-Segments`, which places the answer in the stream that the build wrote. `?view=bounded` gives at most 64 MiB, with segments only when the log fits; the controller copies this view and stores the segments beside its copy as `build.log.segments`. `?from=N` gives a range of at most 1 MiB from stream position `N`, with `Cuenca-Log-Start` and `Cuenca-Log-Total`. Another `view` or an invalid `from` gets 400. |
| `GET /v1/attempts/{name}/runtime-logs` | The other logs of an ended attempt's build (each `*.log` file other than `build.log`), as a tar stream: at most 128 regular files, by name. A log above 64 MiB gives its end. |

## Cache and observation

| Resource | Operation |
|---|---|
| `GET /v1/attempts/{name}/cache/outputs`, `.../cache/profile` | The pinned native cache evidence of an ended attempt ([Native cache finalization](FINALIZATION.md#native-cache-finalization)). |
| `POST /v1/cache-store/{describe,upload,hints}` | Publisher operations on the head's shared native artifact store and a running attempt's pack hints ([NATIVE_CACHE.md](NATIVE_CACHE.md#worker-outbox-operations)). Only a head with `--lake-cache-profiles`, one store and `--publisher-config` serves them; only the roles `cache` and `admin`. |
| `POST /v1/cache-outbox/{locate,upload,cleanup}` | Publisher operations on the cache outbox ([NATIVE_CACHE.md](NATIVE_CACHE.md#worker-outbox-operations)). Only the roles `cache` and `admin`. |
| `POST /v1/attempts/{name}/outbox-release` | The controller's release of an abandoned attempt's outbox: `{cache_key, authority_sha256, ack_sha256, instance_id}`. A control API route. It runs one bounded step of the outbox cleanup under the outbox lock; root maintenance defers it (503). 404: no outbox, or a binding of another installation. |
| `GET /v1/observation/status`, `GET /v1/observation/attempts/{name}/log` | Read-only views for the observer. Only the roles `observer` and `admin`. |

## Cleanup

| Resource | Operation |
|---|---|
| `DELETE /v1/sessions/{id}` | Remove what a build session keeps on this machine: the templates of its scope and their live workspaces. 204. |
| `DELETE /v1/attempts/{name}` | Release what the build of this name left on this machine: its workers, its workspaces, the logs of its workers, and the attempt's record with its result and log. The host refuses an attempt that has not ended. A machine that only gave the build a worker host is released the same way. 204, or 200 with a [seal](#seal-at-the-release). |

### Seal at the release

With the query `seal=1`, `DELETE /v1/attempts/{name}` first seals the head
workspace of the attempt as a template, when the host's own record of the
attempt allows it ([seal owners](WORKSPACE-MANAGER.md#templates)). The
controller sends `seal=1` in two cases:

- to the head of a publishing attempt, after the cache service accepted its
  publication
- to the head of an attempt of a build session that is still open

The reply is 200 with the outcome: `{"template": {"id", "key", "sealed_at"}}`,
or `{"reason": TEXT}` when the host sealed none. The host logs a failed seal
and continues with the release. A repeated release answers the same template.
The controller writes the outcome into its record of the attempt
(`template_seal`).

## Refusals

For a refused start, the controller abandons the attempt on 400, 404 or
409. Otherwise it retries the start within the controller's grace period.

| HTTP status | Meaning for an attempt |
| --- | --- |
| 400 | Invalid attempt specification |
| 404 | Unknown attempt or a host that cannot run attempts |
| 409 | Incompatible environment or source format, missing source, unknown worker host, excessive deadline, low disk space, conflicting or released name |
| 429 | At capacity. Check `Retry-After`. |
| 500 | Host fault. The attempt's state remains unknown. |

Other resources return 404 for a missing object and 409 for other
resource errors. Authorization and maintenance checks apply separately.

## Attempts on a machine

Each build machine runs the host service. The installer enables attempts
on operator-managed workers with `max_running_attempts` from 1 to 64 and a
`preparation` block. The control node and owner-managed workers take no
attempts. A head uses one workspace manager for both roles
(`go/internal/attempt`, `go/internal/attemptrun`).

The attempt specifies the source, environment, Lake arguments, `publish`,
deadline, worker hosts and compiler slots per host. Publication and session
reuse have separate [retention rules](BUILDS.md#when-a-workspace-can-be-reused).
The deployment supplies a peers file with each machine's name, URL and
certificate. Attempts carry neither addresses nor credentials. The build
uses the head's certificate (role `head`) to contact workers.

The host service does not run the attempt inside its own process. It writes
the attempt's record and leaves a start file. A systemd unit of the host then
starts the build in a control group of its own
(`cuenca-build --attempt NAME --host-state DIR`). The reasons:

- An attempt must outlive an update of the host service. A worker does not: it
  ends with its supervisor, through its lifetime pipe.
- Each attempt needs its own memory limit.
- The memory of a head's Lake must not count against the workers that the
  same machine gives to other builds.

The build opens the workspace manager of the host service. The manager
guards its state with file locks, so the two processes use it together.

The two processes agree through files in the attempt's directory. The
build's process holds a lock while it lives. Whoever holds the lock
decides. The build takes the lock before it marks the attempt as started.
Anyone who finds the lock free knows that no process runs the attempt, and
can mark it as ended. A process that takes the lock and finds the attempt
ended, started before, or cancelled does not run. This protocol gives these
rules:

- An attempt runs at most once. A second start of its unit runs nothing.
- A release uses the attempt's name up, even on a machine that never held
  the attempt. The machine refuses a start that arrives after the release. The
  store keeps the name's tombstone for two days.
- A machine takes no attempt whose caller has stopped waiting for the
  answer. It takes two attempts that arrive at the same moment one after the
  other, so its limit holds.
- The machine answers a repeated start from the attempt's record, even when
  the machine's state has changed since the first one.
- An attempt that the machine reported as ended does not run later.
- An attempt that no process took within the time to start (two minutes by
  default) is ended; a unit that comes later runs nothing. The caller can
  place the request elsewhere, and the first attempt cannot run beside it.
- After a restart of the machine, an attempt that started and did not end is
  reported as ended. A build that was killed leaves the state it last
  wrote; the caller counts only a final state.
- The deadline counts from the acceptance, on the machine's clock, so it
  ends no later than the caller assumes. The build ends itself at the
  deadline; the host's unit ends a build that does not.
- A cancellation is a mark that the build's process sees within a second.
  It stops the build, which then reports `cancelled`. A stop of the unit
  without that mark gives `interrupted`.
- The log and the result stay until the attempt is released.
- The attempt's Lake build runs as the user that owns the attempt's
  directory, so it can change every file there. The host service therefore
  reads the record, `result.json` and the logs only when they are regular
  files, and follows no link. It reads at most 1 MiB of a record and of
  `result.json`; a larger result counts as no result.
- An attempt whose record cannot be read starts no process. It counts as
  active while a process holds it, and it is over when none does, so its
  release removes it. A cancel of it writes the cancel mark.
- The attempt store has a `version` file (`StoreVersion` 1) with the same
  rules as the controller's store ([Store](REQUEST-STORE.md#store)). The host service and the
  build both open it.

The unprivileged host service can cause only the start of the unit of a
validly named attempt. The program that starts units trusts nothing else in
the start directory. The host service writes nothing else there: it makes a
start file in the root of the attempt store and renames it into the start
directory.

The workers that the host service starts for other machines' builds and
the head worker of an attempt on this machine take their compiler slots
from one directory, so the machine's slot count bounds both together. Memory
is not divided that way. Each unit has a limit, and the machine's budget
bounds their sum. When the units pass that budget, the kernel chooses the
process to end among all of them. A deployment can give an attempt a
smaller limit of its own (`attempt_memory_mb`).

Limits: the host's clock decides the time to start and the deadline, so a
step of that clock moves them. A host service that is started again without
attempts (`--max-running-attempts 0`) while attempts run does not answer for
them.

## Attempt and result

One attempt is one `cuenca-build` run with an attempt name that is used only
once. [BUILDS.md](BUILDS.md) describes the run: its options, its steps, how it
decides its outcome, and its cleanup.

`result.json`:

| Field | Meaning |
|---|---|
| `frontend` | The build frontend selected for this attempt. |
| `state` | `preparing`, `building`, then `succeeded`, `failed` or `cancelled`. `succeeded` means that Lake built the targets and that every requested output exists. |
| `failure` | For `failed`: `build`, `infrastructure` or `outputs` ([below](#failures-and-reasons)). |
| `reason` | For an infrastructure failure: `lost`, `executor`, `interrupted`, `setup`, `killed` or `deadline` ([below](#failures-and-reasons)). |
| `build_exit_code` | Lake's exit status, when Lake ran to its end. |
| `error` | The text of the failure. |
| `handles`, `worker_hosts` | The workspace handles of the participants (the head first) and the worker host URLs. |
| `remote_jobs`, `hosts` | Released assignments on registered workers and separate [per-participant reports](SPEC.md#48-status--metrics), respectively. |
| `cleanup`, `cleanup_error` | Whether every worker stopped and every workspace is released, and what was not. They do not change `state`. The caller releases the workspaces in `handles` without a new build. |
| `logging_error` | Logs that are incomplete. It does not change `state`. |
| `cuenca_revision` | The Cuenca revision that ran the attempt. |
| `head_retained`, `artifacts` | The outputs: the kept head workspace, or the archive. |
| `head_recovery_required` | The build asked to retain the head and the retention failed ([recovery holds](FINALIZATION.md#pending-cache-admission-and-recovery-holds)). |
| `template`, `template_start`, `template_miss` | How the head workspace started ([templates](WORKSPACE-MANAGER.md#templates)). `template` is the attempt whose sealed head workspace the build started from, and `template_start` is `live` or `snapshot`. `template_miss` is the reason for an empty start: `not_btrfs`, `no_match`, `snapshot_error` or `sync_error`. All are absent when the build asked for no template: a build without a project, or with `clean_project`. |
| `head_cache_preparation`, `cache_preparations` | The head's and the workers' native cache preparation ([NATIVE_CACHE.md](NATIVE_CACHE.md)). |
| `critical_path_slots` | The `LAKE_CRITICAL_PATH_SLOTS` value of a build with the critical-path scheduler. |
| `preparation` | Diagnostic durations in seconds, from the start of the build to the start of the coordinator: `setup_seconds`, `head_workspace_seconds` with `head_workspace_steps`, `workers_seconds`, and `head_dependencies_seconds` with `head_dependencies_steps`. Each step has a `name`, the summed `seconds` and a `count`. Steps can nest: `git_fetch` is within `git_mirror`, which is within `materialize`; do not add them together. The field is absent when the build ended before the head's preparation. No decision reads it. |

### Failures and reasons

| `failure` | Meaning |
|---|---|
| `build` | Lake ran to its end and reported a failure, and every failed job ended with a result of the compiler. |
| `infrastructure` | No build result can be trusted: a participant was lost, a signal ended Lake, or a job ended with an executor error, which the stubs record in `faults.log`. The request can run again. |
| `outputs` | The build passed and a requested output was not captured. |

An infrastructure failure also has a `reason`. `lost`, `executor` and
`interrupted` can pass on another try. `setup`, `killed` and `deadline` end the
same way again.

| `reason` | Meaning |
|---|---|
| `lost` | A worker, a worker host or the coordinator was lost, was not reached, or did not do what the build asked. The host API answers a full disk like a wrong request, so every refusal of a worker host counts here. |
| `executor` | Compiler jobs ended with an executor error. |
| `interrupted` | A signal stopped the build and no cancellation was asked. |
| `setup` | The build could not run as asked, for a cause on the head: an option, the head's workspace, or a project that this kind of build cannot build. |
| `killed` | A signal ended Lake; the memory limit is the usual cause. |
| `deadline` | The build passed its deadline. |

A cancelled request has a `reason` when the controller cancelled it:
`superseded` or `session_closed` ([Record and states](REQUEST-STORE.md#record-and-states)).

The request controller copies the result and the log to its own store
before it ends a request ([Result copies](REQUEST-STORE.md#result-copies)). A build that the
controller did not place leaves its result and its log on the head until an
operator fetches them.

## Trust

One fleet is one trust domain. Lean elaboration runs code from the sources
it compiles, and every build of a machine uses the same user and the same
state directory. Projects that do not trust each other need separate fleets.

A head calls its worker hosts with its own certificate, which they trust
with the role `head`. With it, a compromised head can prepare workspaces
and start workers there, which compile in the offline sandbox. It cannot
start an attempt there or give a worker other software: the role `head`
reaches only the routes of its row ([Authentication](#authentication)), and
only the controller can call `PUT /v1/update` and `PUT /v1/topology`.
The operator keeps the topology signing key. The privileged installer
reads a bounded inbox, verifies each new snapshot against the pinned public
key and updates only the network and caller configuration.
A sandbox escape into the host unit of a worker needs no
certificate: that unit runs as UID 10001, and it can read `/config` and write
the software folder.
