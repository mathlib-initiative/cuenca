# Request controller

The controller assigns machines to requests. The [build frontend](BUILD-FRONTEND.md)
and [executor](SPEC.md) handle individual jobs. For the public HTTP
interface, see the [build request API](REQUEST-API.md). For recovery and
cleanup, see [request state](REQUEST-STORE.md).

## Configuration

The installer runs one `cuenca-controller` on the control node.
See [controller limits](../../docs/operators/install.md#request-controller-limits)
for operator settings.

```text
cuenca-controller --config FILE --state DIR [--listen ADDRESS] [--public-listen ADDRESS]
cuenca-controller --config FILE --check
cuenca-controller --config FILE --state DIR retire-machine NAME
cuenca-controller policy views --policy FILE --out DIR
```

- `--listen` is the private listener (default `127.0.0.1:8095`), with
  mutual TLS.
  `--public-listen` is the public listener; without it the controller serves
  no public API.
- `--check` reads the configuration, the identity, the trust file and the
  token files of the policy principals, reports a fault and exits. It needs no
  `--state`.
- `retire-machine` is the offline retirement of a machine
  ([Retired machines](#retired-machines)).
- `policy views` writes the restricted views of a typed project policy for the
  host, the cache service and the observer.
- `SIGHUP` reloads the machines of the configuration ([Machines](#machines)).

The configuration contains limits and references to the following files
and services. The decoder rejects unknown fields.

| Field | Contents |
| --- | --- |
| `policy_file` | Typed project policy (`go/internal/policy`) |
| `toolchains` | Cache key and archive digest of each supported pin |
| `identity`, `trust` | Paths to the controller's key and certificate, and the private API trust file |
| `machines` | Names, HTTPS host URLs, PEM-encoded host certificates and installation identities |
| `credentials` | Token files for principals and the GitHub App secret file for browser login |
| `cache_service` | Export API URL and PEM-encoded certificate |
| `update_pin` | Optional release ID, runtime and toolchain set |
| `topologies` | Signed snapshots by audience. Each worker-only machine names its audience in `topology`. |

Keep keys and tokens in separate files. Tokens must be unique. The names
`cache-publisher` and `observer` are reserved. The controller presents its
own certificate to hosts and the cache service. Restart the controller
after replacing a machine certificate.

### Fixed limits

| Limit | Value |
| --- | --- |
| Controller update | Every 2 seconds and after each API change |
| Active requests | 1,000 |
| Attempts per request | 2 |
| Source preparations | 3 tries per request, 30 minutes each (`preparation.Deadline`) |
| Machine unreachable | No status for 2 minutes |
| Grace period | 2 minutes. The controller repeats an unconfirmed start for this long after placement. It also waits this long past a deadline on an unreachable machine. |

The host rejects a preparation deadline longer than 30 minutes.

## Controller decisions

At submission the controller records the caller's principal, owner, priority
and GitHub authorization evidence where applicable. It stores no GitHub
token in the record. It also records the selected [build frontend](BUILD-FRONTEND.md).
A session fixes its selection when it opens. Restarts and retries preserve
that selection. The controller checks it again in the attempt result before
accepting completion and publication.

The preparing host verifies the pinned Git commit and dependencies,
resolves the package offline and captures dependency edits. Only a verified
commit can identify a cache revision. The controller records `source_sha256`,
the `lean-toolchain` pin, cache key, archive SHA-256 and verified `fixed_toolchain`
setting. Repeating preparation must reproduce the digest. The head and
workers select the same frontend from that archive.

At placement the controller sets `Attempt.Publish` from `Project.publishes`.
A request publishes when the project uses the native cache and the request
has neither a patch nor a session. This decision controls publication order,
the unpublished budget, evidence, early uploads and finalization.
Nonpublishing attempts release worker outboxes and skip early uploads and
finalization.

Publishing attempts and session attempts both retain
[eligible head workspaces](BUILDS.md#when-a-workspace-can-be-reused).
A session can reuse the workspace for its next build. The observation field
`publish` records the publication decision. `native_cache` says whether
the attempt uses the cache.

The controller manages admission, placement, deadlines, retries and
cancellation. It sends the targets and prepared source digest to the head.
The head supplies source objects to workers. The controller does not
interpret the import graph, build traces, setup files or workspace contents.

## Source preparation

A request without a source is `preparing` while a head prepares it. The
controller writes each preparation (`REQUEST-pN`) into the record before the
head hears of it, and every host call is safe to repeat.

- A failure with the reason `source` ends the request (failure `preparation`,
  not retryable): the commit is not a pinned source, or the patch does not
  apply.
- Any other failure, a lost preparation and a lost source take another
  preparation on a machine that did not try first, up to 3 preparations.
- If the host lacks preparation capacity (429), the controller waits up to
  the preparation deadline plus the grace period.
- The controller prepares a source on the head with the shortest queue: its
  preparations, its attempts and the prepared sources that wait there. Only
  that machine can be the request's head.
- The controller prepares the source again on an idle head when the prepared
  machine answers but cannot start the request. An idle head has spare attempt
  capacity, no prepared or waiting source, and no earlier preparation or
  attempt of the request. The move costs no preparation try. A request moves
  at most once more than it has had attempts. A build of a session stays on
  the session's head.
- A cancellation stops the running preparation.
- Before it places an attempt, the controller asks the head whether it still
  holds the source (`HEAD /v1/sources/{sha256}`); it sends no source. A head
  that lost it, or that is unfit or unreachable for 2 minutes, makes
  the request prepare again. An attempt that ends with a retryable
  infrastructure failure also prepares again, on a machine that neither
  prepared the source nor ran an attempt of the request.
- The controller releases a preparation on its host after the request has
  ended and no cache work of the request needs the source.

## Machines

The controller reaches a machine through the host API. It reads the
machine's status and starts, inspects, cancels and releases attempts there.
Each of these calls has its own time limit, so a call that stalls leaves
the next one its whole time. An attempt keeps running when the controller
stops. The machine itself bounds it by its deadline; the controller renews
no lease.

A machine whose status gives another host API version (`InfoVersion`) than
the controller's own does not fit: the controller places no attempt and no
worker host there, and logs why in each step. It still follows the attempts
that run there and releases them.

When configured, `update_pin` specifies `{id, runtime, toolchain_set}`.
The controller compares that ID with `info.update_pin` in the host's
`GET /v1/status` reply. On a mismatch it withholds new work and sends
the pin to `PUT /v1/update` on each check, even if the machine has other
problems. The host installs the release when idle and restarts.
See [host updates](HOST-API.md#status-and-updates).

For each worker-only machine, the controller compares the desired snapshot
with the receipt from `info.topology`. It sends updates asynchronously over
the host API. A worker that misses several revisions receives the latest
complete snapshot. The private status endpoint reports `desired_topology`,
`installed_topology` and, when both revision and digest match a complete
receipt, `topology_current: true`.

A worker still on an earlier revision can serve heads it knows. Each head's
`peer_since` is the first revision with its current address, keys and
identity. A worker's installed revision must cover the head and the
worker's own admission floor (`peer_through`). A missing, conflicting or
incomplete receipt prevents new assignments. The controller polls in
parallel with a three-second deadline per machine.

Only a machine with `"head": true` in the configuration prepares sources
and runs attempts. The deployment sets it for each machine that it gives the
role `head` in the trust files of the other machines. A machine without it
takes no preparation and no attempt, whatever capacity it reports, but it can
be a worker host. After a restart without the mark, a session leaves the
machine, and the controller sends no start again to it: an unconfirmed
preparation ends, and an unconfirmed attempt ends when the machine does not
hold it. A head also needs capacity for attempts, preparation and compilation
([Attempts on a machine](HOST-API.md#attempts-on-a-machine)).

A machine with `"drain": true` in the configuration drains: it takes no new
preparation, attempt or worker host. When a waiting request has its prepared
source on a draining machine, or on a machine that left the configuration,
the controller prepares the source again elsewhere. Running attempts, their
cache publication and every release on the machine continue.

The private `GET /v1/status` reports `draining`, the machine's
`cuenca_revision`, and `work`, which counts:

- its current attempts as head and as worker host
- its current preparations
- the prepared sources that it holds for waiting requests
- its pending releases
- the requests with unpublished cache work whose head it is

`empty` is true when every count is zero. `work_unknown` is set when the
controller cannot count the work.

A reload (`SIGHUP`) accepts new machines, newer topology snapshots and changed
drain marks. It also accepts the removal of a machine that drains in the
running configuration and is empty. It checks every removal before it changes
anything, and refuses the whole reload when one fails. A removal clears a head
recovery hold on the machine as `retire-machine` does. Every other change, for
example a changed `head`, needs a restart.

## Placement

The controller places session requests first. Within each group it orders
requests by descending priority class, then by arrival.

1. Select the head that prepared the source. It needs the matching
   environment and source format, capacity for another attempt, enough
   free space (`free_bytes >= min_free_bytes`) and no disqualifying status.
   Otherwise the request waits or [prepares elsewhere](#source-preparation).
2. Select eligible worker hosts up to the project limit. They must match
   the head's environment, source format and Cuenca revision, have worker
   capacity and meet their disk reserves. Prefer fewer running attempts,
   then more free slots. Late workers must match the same revision.
3. Start with the available hosts. If no remote worker is available,
   the head must advertise positive `head_worker_slots`. A missing or zero
   value leaves the request queued. Record the advertised capacity.

### Reservations

- A running attempt holds its recorded `head_worker_slots` of its head
  machine's compiler slots. The head worker shares the machine's compiler
  bound with the workers that the machine gives to other heads.
- The controller reserves one worker's place and compiler slots on each
  selected worker host. It uses the host's `max_slots` up to the project's
  `worker_slots` ceiling. An omitted or zero ceiling uses the host's full
  capacity up to the limit of 1,024 slots per worker. The attempt sends a
  shared `worker_slots` count to the head when all counts are equal, and
  `worker_slots_by_host` when they differ. The build asks each host for its
  reserved count.
- The reservation lasts from the placement to the attempt's end. When the
  attempt has a pending release on a worker host, the reservation there lasts
  to that release.
- The controller counts its own attempts from its records, not from the
  machine's report. A build starts its workers some time after its own start,
  and a report is older than the step that reads it.
- The workers that a machine reports for other builds take capacity too; a
  machine's status names the attempt of each worker. The controller does not
  choose a machine without free capacity for one more worker with the
  attempt's slots.
- A build that the controller did not place can take a worker host's free
  capacity between a machine's report and an attempt's start. The worker host
  then refuses the attempt's worker. The attempt ends with the reason `lost`,
  and the controller places the request again.

### Workers that join later

At placement the controller sets `max_late_workers` to the shortfall and
`max_late_slots` to that count times `worker_slots` (32 per missing worker
when unspecified). The head sizes Lake's job pool and the frontend's
compiler budget before the build starts.

On each pass the controller checks confirmed running attempts with neither
`overdue` nor `seen` set. It reserves eligible hosts with the most free slots
first, within the remaining limits. It saves `workers`, `worker_slots_by_host`
and `late_workers` in the request record before sending the full list to
`PUT /v1/attempts/{name}/workers`. It repeats the call across errors and
restarts until the head confirms `late_admitted`. Reservations survive
errors and follow the same cleanup rules as initial workers. The original
start specification stays unchanged.

### Workers on demand

A nonpublishing build without `clean_project` can start on the head alone
if the head has local slots. Remote workers prepare only after at least
one job per local slot waits at two consecutive samples (about two seconds).
This applies to initial and late workers. Publishing and clean builds
prepare workers at the start. Both modes use the same reservations and
limits.

## Session placement

Session builds take priority among waiting requests. They do not interrupt
unrelated running builds. The next build waits for the previous attempt
and its releases on the session's machine so the host can save the workspace.

A machine holds up to four sessions, counted from first preparation.
The controller prepares and runs the next build there. If that machine
leaves, drains, becomes ineligible or is unreachable for two minutes, the
controller can move the session without waiting for cleanup on the old host.

The host can retain a [compatible live workspace](WORKSPACE-MANAGER.md#use)
even after a compiler error. After an interruption the next build can use
a saved snapshot. The controller requests `DELETE /v1/sessions/{id}` on
each host after the session closes and releases finish. Hosts also expire
session templates eight hours after the last snapshot.

## Private API

The private listener (`--listen`) serves only the internal callers, with
mutual TLS. The role of the caller's certificate in the trust file selects
the principal:

- `cache` selects the cache publisher (the cache service).
- `observer` selects the observer.
- `admin` has no principal and reaches only `GET /v1/status`. It belongs to the
  controller's own certificate, for the status and membership programs of the
  control node.

A caller whose certificate is not in the trust file gets no connection.

| Resource | Operation |
|---|---|
| `GET /v1/requests/{id}` | The record, for the cache publisher. |
| `GET /v1/status` | The requests, the machines and the disk state of the control machine ([Status fields](#status-fields)). |
| `GET /v1/cache-finalizations`, `GET /v1/cache-uploads`, `GET /v1/requests/{id}/cache/{kind}`, `POST /v1/requests/{id}/cache/ack` | Publisher operations ([Native cache finalization](FINALIZATION.md#native-cache-finalization)). |
| `GET /v1/build-records`, `POST /v1/build-records/{id}/ack` | Build record copies, for the cache publisher ([Build records](REQUEST-STORE.md#build-records)). |
| `POST /v1/cache-status` | The status report of the cache service, for the cache publisher: a JSON document of at most 1 MiB. The controller keeps the last one in memory, as it came, and gives it in `GET /v1/status`. |
| `GET /v1/observation/...` | Observer operations. The request view also names the project's `repository` (the policy's GitHub URL); the build records leave it out. A patch build also has its patch ([Patch builds](REQUEST-API.md#patch-builds)). |

A refusal of the private listener says what the caller can do:

| HTTP status | Meaning |
| --- | --- |
| 400 | The request is invalid. |
| 403 | The caller may not ask for it. |
| 404 | The caller has no such request. |
| 409 | The name is in use. |
| 429 | The controller takes nothing at the moment: the queue is full or the store is short of space. Check `Retry-After`. |

### Status fields

`GET /v1/status` counts the requests that wait and that run. It lists the
machines as the controller sees them, with their attempts, workers, limits,
free space (`free_bytes`, `min_free_bytes`) and work ([Machines](#machines)).
After a reload, `reload` describes it.

A machine that reports them also has `unallocated_bytes` (the Btrfs
unallocated space of its state filesystem) and `templates` (its sealed
workspace templates: `id`, `scope`, `project`, `sealed_at`).

`control` is the disk state of the control machine
([Free space](REQUEST-STORE.md#free-space)):

| Field | Contents |
| --- | --- |
| `disk` | The free-space loop of the store's filesystem, with the fields of the host's `disk`. |
| `reserve_bytes` | The free space below which the controller refuses a submission. |
| `evidence_bytes` | The size of the output maps that the store keeps as cache evidence, measured at each expiry pass. |
| `system_free_bytes`, `system_total_bytes` | The root filesystem. |
| `cache` | The last report of the cache service, absent before the first one. `reported_at` is the time when the controller received it. `status` is the document of the cache service ([status](NATIVE_CACHE.md#status)). |

### Patch visibility

The observer reads the patch through
`GET /v1/observation/requests/{id}/patch` (`controller.ObservedPatch`): the
base commit, each added or replaced file with its mode, its size and its
text, and the deleted files, in path order, without digests. When a file's
text is absent, `content` says why:

- `binary`: the file is not UTF-8, or it has a control character other than
  tab, line feed, form feed and carriage return.
- `large`: the file has more than 256 KiB.
- `omitted`: the text would take the view above 1 MiB.

The route answers 404 for a request without a patch and after the patch
expired.

## Retired machines

A machine that can still finish its work leaves by a drain and a reload
([Machines](#machines)). A machine that will not come back under its name (an
owner-managed worker that left, a destroyed server) still owns its pending
releases and any head recovery hold on it. They hold admission capacity and
keep their requests from expiry. To retire such a machine:

1. Remove the machine from the configuration.
2. Stop the controller. The store's lock refuses the command while a
   controller runs.
3. Run `cuenca-controller --config FILE --state DIR retire-machine NAME`.
4. Start the controller.

The command refuses to run in these cases:

- The machine is still in the configuration.
- An attempt that has not ended names the machine as head or worker host.
- The store has a request record that cannot be read.

Otherwise it drops every pending release on the machine. It clears a head
recovery hold only when the hold's head is the machine, and records
`head_recovery_resolution` on the attempt. The attempt keeps its outcome and
result. The command prints every change. It deletes no data on any machine, and
it changes no hold or pending release on another machine. Unpublished cache
work whose head is the machine stays as it is; the command lists it.

Do not give the name to a new machine before the retirement.
