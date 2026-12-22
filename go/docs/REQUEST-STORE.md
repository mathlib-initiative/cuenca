# Request state and recovery

The [controller](CONTROLLER.md) stores one request across all its attempts.
After a restart, it resumes work from the recorded decisions and asks
[hosts](HOST-API.md) about attempts already in progress. Clients see a
[stable result](REQUEST-API.md#result) derived from the record.

- [Abandoned attempts](#abandoned-attempts) cover unreachable machines.
- [Releases](#releases) and [result copies](#result-copies) describe cleanup.
- [Retention](#retention) and [free space](#free-space) explain which files
  can disappear. [Build records](#build-records) preserve a separate summary.
- [Cache finalization](FINALIZATION.md) can continue after a terminal result.

## Record and states

A request is `queued` or `preparing` until it has a source, then `queued`,
then `running`, then `succeeded`, `failed` or `cancelled`. A native cache
request can be `finalizing` between its build and its end ([Native cache
finalization](FINALIZATION.md#native-cache-finalization)).

- A failed request has a `failure`: `build`, `outputs` or `infrastructure` as
  for a build, or `preparation` or `authorization`. It can also have a
  `reason`.
- A cancelled request has the `reason` `superseded` or `session_closed` when
  the controller cancelled it for its session, and no reason when its owner
  cancelled it.
- `retryable` is set on a failed request when the same request under a new name
  can pass. The failure then says nothing about the sources, and a caller that
  can build by itself may do so.

An attempt is one build on one head. Its name is the request's name and the
attempt's number, and no later attempt uses it again. The record lists every
attempt with its machine, its times and its build result.

How an attempt's end decides the request:

- `succeeded` ends the request as succeeded, even when a cancellation
  arrived after the build's outcome.
- A `build` or `outputs` failure ends the request: the same sources give the
  same answer.
- The request gets one more attempt, on another machine when one fits, in
  these cases:
  - an infrastructure failure with the reason `lost`, `executor` or
    `interrupted`
  - an attempt that the machine stopped with no cancellation asked
  - an attempt that the controller abandoned as `lost`

  The controller allows at most two attempts. No other attempt follows one
  that the controller cancelled at its [bound](#attempts-past-their-bound),
  because its build may still run.
- An infrastructure failure with the reason `setup`, `killed` or `deadline`
  ends the request. Another attempt would end the same way.
- A request with a cancellation asked ends as cancelled when its attempt
  ends without an outcome of its build. In each step that reaches the
  machine, the controller inspects the attempt first, and sends the cancel
  while the attempt has not ended.
- An attempt that the controller cancelled at its bound and that ends as
  `cancelled` ends a request without a cancellation asked as failed, with the
  failure `infrastructure` and the reason `deadline`. Any other result of
  such an attempt decides as above.

### Abandoned attempts

An attempt whose final result the controller has read and stored is never
abandoned: that result decides the request ([Result copies](#result-copies)).
[Attempts past their bound](#attempts-past-their-bound) have their own rule.
The controller abandons any other attempt (outcome `abandoned`) only in these
cases:

- The machine answers and does not know the attempt, says that the attempt
  ended without a result, or refuses its start.
- The machine does not answer, or does not answer about the attempt, and the
  attempt's bound has passed. Before the bound the controller waits, because a
  second attempt could run beside the first.
- The start was never sent, and the grace has passed since the placement.
  The machine holds nothing.
- The machine did not confirm the start during the grace after the
  placement, and then answers that it does not hold the attempt.

### Attempts past their bound

The bound of an attempt is the sum of the time limit of one start call, the
attempt's deadline and a grace. It counts on the controller's clock from the
last time that the controller sent the start. The machine takes an attempt
before its start call ends or not at all, and counts the deadline from there.
The grace covers the end of a build at its deadline.

When the controller finds the attempt running past its bound, it writes the
time to the attempt's record (`overdue`) and then cancels the attempt. From
there `overdue` governs every decision about the attempt, also after a restart
of the controller:

- In each step that reaches the machine, the controller first inspects the
  attempt, and sends the cancel again while the attempt has not ended.
- It waits ten minutes from `overdue` for a final result, so that the build
  can finish its cleanup. In that time a machine that does not answer, an
  inspection that fails and a machine that does not know the attempt end
  nothing.
- A final result that the controller reads decides the request
  ([Record and states](#record-and-states)).
- The controller abandons the attempt when it ends without a result, or when
  the ten minutes have passed without a final result, whatever the machine
  answers.

The reason of such an abandoned attempt is `deadline`. The request ends as
failed with the failure `infrastructure`, or as cancelled when a cancellation
was asked. The controller places no other attempt.

### Releases

Only the current attempt can end the request. An abandoned attempt may still
run, and may hold workers and workspaces on its head and on its worker hosts.
When an attempt ends, the controller records a pending release for each
machine that can hold something of it. In each step it asks the machines that
answer about these attempts, also after the request has ended. It releases an
attempt that has ended there or that the machine does not know, without a
cancel. It cancels an attempt that may still run there, and releases it after
its end. A pending release stays while its machine is away or out of the
configuration. Only an operator's retirement of the machine removes it
([Retired machines](CONTROLLER.md#retired-machines)).

Every attempt gets a pending release on its head, also one that ended well:
the head keeps the attempt's record, result and log until the release, and
the controller releases them when it has stored the result files. The
controller also releases the worker hosts of an attempt when it abandoned
the attempt or when the build reports `cleanup: false`.

A build's result counts only in a final state and under the attempt's name.
A build that was killed leaves the state it last wrote; that is an attempt
without a result.

### Result copies

The controller ends a request only after it has copied the attempt's result
and log to its own store. When it first reads a final result, it writes the
time to the attempt's record (`seen`) and the result to its store. From then
on that result decides the request, whatever the machine answers. This also
holds with `overdue`, with a later cancellation, and after a restart of the
controller. The controller repeats a failed copy in the next steps while it
reaches the machine, for ten minutes from `seen`. Then the request ends from
the stored result, and its record says what is missing.

The project's `runtime_logs` setting says for which attempts the controller
also copies the runtime logs: `failures` (the default) for every attempt with
a result that is not a success, `always`, or `never`. The machine deletes
these logs at the release. An attempt that ended without a result leaves
none.

The build shapes these files, so the copies have limits. The controller keeps
at most 64 MiB of a build log. It asks the host for a view of that size, which
keeps the beginning and the end of a longer log. If the stream is still
longer, the controller cuts it and adds a line that says so. It keeps the
runtime logs only when their archive is at most 1 GiB; otherwise the record of
the attempt says that they were not kept. A file above its limit does not fail
the request and is not copied again. The runtime logs of an ended request can
go before the end of the retention ([Free space](#free-space)).

### Store

Every decision is written to the store before the controller acts on a
machine, and every action on a machine is safe to repeat. The record of an
attempt exists before the machine hears of it, and the controller sends the
start again until the machine confirms it. A controller that stops at any
point goes on from the store when it starts again.

The store is a file tree. Records are written with a sync and an atomic
rename; the tombstone list grows by appends. The store holds:

- one directory for each request: the request, its record, the result files of
  its attempts and the copied preparation diagnostics
- the session records
- one mark for each request that has not ended
- one mark for each pending attempt release, preparation release, abandoned
  outbox release, pending cache publication and unsent build record
- a tombstone for each removed request

At its start the controller reads the marks and not the history. One process
owns a store; a second one is refused.

The file `version` in the store's root holds the store's format version
(`StoreVersion` 2). The controller refuses a store of another version, and a
directory with content and no version file. An empty directory becomes a new
store. A temporary version file of an interrupted first start does not count as
content. Concurrent first starts agree on one version file: each writes its
own temporary version file, links it to `version`, which fails when `version`
exists, and then reads `version`. A start removes temporary version files only
after it has read `version`. The attempt store of a host follows the same rules
([Attempts on a machine](HOST-API.md#attempts-on-a-machine)).

## Retention

The controller keeps a request for `request_retention_seconds` after its end
(seven days by default, one hour at least): the record, the patch object of
a patch build, the result, the log and the runtime logs of its attempts.
After that the controller answers 404 for it and keeps only its name, in a
list. It refuses a submission under that name with 409, because the names of
a request's attempts come from the request's name, and a machine runs no
attempt name twice. A request stays longer while one of its attempts or
preparations has a pending release, while its cache publication is pending, or
until its build record is written.

### Free space

The controller keeps free space on the filesystem of its store (the control
volume) with the rule of the hosts
([operations](../../docs/operators/operations.md#cleanup-and-recovery)). Each
minute it measures the free space. The target is 60 GiB, or a quarter of the
filesystem when that is less. Below the target, it removes the runtime logs
of ended requests, the oldest first, until the removed bytes cover the
difference. The runtime logs of a request that has not ended stay. No other
file of the store goes for space.

A submission below `reserve_bytes` gets 429 `busy` with the text `the service
is short of disk space and takes no request at the moment`. When the free space
is below the sum of `reserve_bytes` and 1 GiB (the limit of one copy of runtime
logs), the controller also does not copy the runtime logs of an attempt that
ends; the error of the attempt says so. The control installer refuses a
`reserve_bytes` that is not below the target, so the controller removes logs
before it refuses work.

Other data on the volume grows with the publications and goes only with its
owner, not for space: the output maps of the cache evidence (with their
requests), the publication journals of the cache service (with their
requests), and the catalog maps (one hour after an advance replaced them).
Each is about one accepted map for each publication. The status gives their
sizes (`evidence_bytes`, and `journal_bytes` and `catalog.bytes` in the cache
service's report). A pass is complete when no source has more to give, so a
recent `last_complete` does not show that the target holds; on the control
node, compare `free_bytes` with `target_bytes`.

The controller holds no source objects, except the patch object of a patch
build. A machine keeps the source of a preparation until the controller
releases the preparation, and the source of an attempt that has not ended.
Other source objects leave the machine when nothing has used them for one
day.

An attempt that cannot publish leaves an outbox on its machines. The
controller abandoned such an attempt, or it ended without a publishable result,
without pending cache preparation and without a held head. The controller
writes one durable mark for each such machine with an installation identity. It
releases the outbox through the host's
`POST /v1/attempts/{name}/outbox-release`, one call per step, in turn. The
host's outbox cleanup holds the lock of the outbox and also runs on a host with
other builds.

The releases of the attempt on all its machines go first: the head's release
waits for the end of the build, and after it no process of the attempt
starts a worker. A mark outlives its request. When another installation
replaces the machine, the controller drops the mark.

A machine keeps the record of each released workspace and the record of each
ended worker for 48 hours. They are a few kilobytes for each build, and they
keep an attempt name from a second use in that time
([workspace release](WORKSPACE-MANAGER.md#lifecycle-and-ownership)).
The log of an ended worker goes when its workspace is released through the
host API: by the build's own release, or by the release of the attempt. A
build fetches the log of each of its remote workers before it releases the
worker's workspace.

## Build records

When a request's record is final (the request ended and its cache
publication needs nothing more), the controller writes one build record of it:
`<state>/build-records/YYYY/MM/<id>.json`, by the month of the request's end in
UTC. The record has `version` 1, `observation_version`, and `request`: the
request's observation view (the same projection as
`/v1/observation/requests`), with its attempts, hosts and per-host job sums.
It holds names, states, times and counts, and no error text, token, path or
log. The controller removes its local build record when the cache service
confirms the copy; a later change of the request writes it again.

A durable mark (`build-records-pending/<id>`) comes before the record that
makes the request final, and the controller step writes the build record from
it. A later change of a final record writes the build record again. The first
start of a store marks every final request that it keeps.

The cache service copies each written record to its bucket at
`telemetry/builds/v1/YYYY/MM/<id>.json`, which no public reader serves. It
reads at most 32 records from `GET /v1/build-records` (`request_id`, `key`,
`sha256` and `record`, the file's bytes in base64) and confirms each copy with
`POST /v1/build-records/{id}/ack` and the record's `sha256`. The controller
keeps listing a record until an ack names its current digest. Without a cache
service the build records stay on the control node only.
