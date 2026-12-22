# Native cache finalization

The [controller](CONTROLLER.md#controller-decisions) decides whether an
attempt can publish. The head provides the files that describe its results.
The [cache service](NATIVE_CACHE.md#publication) verifies and stores the
artifacts, updates the maps and acknowledges publication. The controller
can then release the retained workspace.

| Question | Read |
| --- | --- |
| Which files must survive the attempt? | [Publication evidence](#publication-evidence) |
| Can another build start before publication ends? | [Deadline](#deadline-and-deferred-publication) and [worker cleanup](#worker-hosts-at-the-deadline) |
| How do the services exchange files and acknowledgments? | [Publisher operations](#publisher-operations) |
| Why does the next request wait? | [Admission and recovery](#pending-cache-admission-and-recovery-holds) |

## Publication evidence

The controller enables the native cache for projects loaded from policy.
The attempt's `native_cache` field reports cache use. Only `publish`
authorizes publication. A compiler failure can still publish successful
modules when cleanup succeeds and the head retains the workspace.
Infrastructure failures and cancellations skip publication. Publishing
those modules leaves the compiler outcome unchanged.

After an eligible compiler outcome and cleanup, the request enters
`finalizing`. Its `cache` record holds the accepted attempt, head and worker
names, the captured source SHA-256, the environment, the toolchain, the
compiler result, and SHA-256 pins of two files: `lake-outputs.jsonl` and
`lake-cache-profile.json`. The controller copies these files whole, with
limits of 128 MiB and 1 MiB; the log limits do not apply. The host exposes
them through `GET /v1/attempts/{name}/cache/outputs` and
`GET /v1/attempts/{name}/cache/profile`, only after the attempt ends.

For attempts marked `publish` the controller preserves evidence before
release, even after infrastructure failure or cancellation. A
[recovery hold](#pending-cache-admission-and-recovery-holds) prevents this
step. The `cache_evidence` receipt records hashes, sizes and missing files.
If copying fails, the controller retains the reservations and retries the
copy without recompiling. Evidence alone cannot authorize publication.

## Deadline and deferred publication

The controller holds the attempt's reservations during finalization, and
later requests of the project wait. `cache_publication_wait_seconds` bounds
evidence preparation and publication after the controller observes a retained
compiler result. The default is 900 seconds; the range is 1 to 86,400. The
attempt stores its deadline, so a restart or a configuration change does not
extend it.

At the deadline, the request ends with its compiler outcome and either
`cache.state: pending` or an attempt with `cache_preparation_pending: true`.
This needs confirmed cleanup. The controller releases the scheduling
reservations and keeps the head workspace, the copied evidence, the source and
the publication work. The next request uses the last accepted cache profile.
A pending publication does not mean that its artifacts are durable in the
shared cache. A publication failure does not run the compiler again or
change its outcome.

The durable `pending-cache` index keeps this work visible after the request
ends and protects it from request and source retention. A later valid
acknowledgment queues the normal head release. Restarts and repeated
acknowledgments do not repeat compilation or change the result. Pending cache
admission bounds the number of retained attempts
([below](#pending-cache-admission-and-recovery-holds)); their byte use can
vary, and disk admission still applies. An operator restores publication and
does not delete unacknowledged evidence.

Incomplete evidence stays with the controller. Its preparation error appears
on the attempt, and the pending-cache pass tries it again after the request
ends. It becomes a publisher job only after the output map and the profile
pass their checks. Corrupt evidence stays retained and cannot become
publication authority.

## Worker hosts at the deadline

Before the deadline, every worker host must confirm its release. A build that
lost a worker host reports the failed stop, log capture or release of that
remote worker in `cleanup_error`; the controller repairs each of these by the
release of the attempt on every worker host. The same repair covers the line
"a preparation that failed may have left a workspace on its host" when Lake
ended while a worker host still prepared. The controller accepts that line
only when the result has a compiler exit and a retained head workspace and
names a remote host for every worker. A head-local cleanup failure still holds
the request.

At the deadline, a worker host that still does not confirm its release gets
a durable pending release. The attempt names it in
`cleanup_deferred_workers`, and the cleanup receipt then means that every
worker host is released or held by a pending release. The pending release
holds that host's worker place, slots and admission capacity until the host
confirms the release, so no other attempt reuses that worker. The controller
checks the head and retains its workspace. After the receipt, publication
queues a release only on the head, so it does not write a release again for a
machine that an operator retired.

Other unconfirmed cleanup (a head-local failure, an unknown diagnostic) still
holds the reservations after the deadline. A cancellation after compilation
keeps the compiler outcome.

## Publisher operations

The cache service has a separate principal of the private API: the role
`cache` of the controller's trust file, with every project of the policy. No
other caller can use these operations:

- `GET /v1/cache-finalizations?after=0` lists a page of pending finalizations
  in request order. Use the returned `next` sequence as `after` until it is
  zero. A retryable job stays pending for the next pass. Each page holds up
  to 128 jobs and normally up to 1 MiB. A larger job travels alone.
  Omitting `after` starts at the first page. A finalization carries
  the request's `commit` when it has one.
- `GET /v1/cache-uploads`: list the running native cache attempts of the
  permitted projects (attempt, head, workers, environment, `source_sha256`,
  `clean_project`). This is the authority for early object uploads only.
- `GET /v1/requests/{id}/cache/outputs`, `/cache/profile` or `/cache/result`:
  read the pinned evidence.
- `POST /v1/requests/{id}/cache/ack`: acknowledge publication, record a
  retryable publication error, or refuse the publication.

Each acknowledgment repeats `attempt`, `source_sha256`, `cache_key`,
`outputs_sha256` and `profile_sha256`. The other fields depend on `status`:

| `status` | Other fields | Effect |
| --- | --- | --- |
| `published` | `accepted_map_sha256`, `publication_sha256`, `published_profile_sha256` and `accepted_artifacts`, the count of distinct artifacts that the accepted map names | `cache.state` becomes `published`. |
| `retryable` | An optional bounded `error` | The finalization stays pending. |
| `refused` | An optional bounded `error` | `cache.state` becomes `refused`. |

The cache service verifies object durability and advances the installed profile
before it sends `published`. The controller trusts only the publisher principal
to attest those operations. A repeated identical acknowledgment changes
nothing, even after the request ended. Changed pins or receipts get 409.

The cache service refuses a publication in these cases:

- The project's catalog started over after the build read its profile.
- An artifact conflicts with verified bytes at the same key.
- The accepted, repository or selected private map exceeds the 128 MiB limit.

A refusal at the private profile step leaves any completed repository
publication in place. After a refusal the controller releases the attempt
without a seal and releases its outboxes, as for an end without publication.
The compiler outcome does not change.

The cache service selects the policy of the finalization's `project`: its
installed profile, named store, object scope, ledger and revision maps. Each
project uses one store's endpoint, bucket and credential. Build records use
the separate private `build_records_store`. A project without a policy is a
configuration error; no project uses another project's policy. A revision map
needs the finalization's `commit`; a request without one publishes its
artifacts and accepted map without a revision name.

While an attempt that `GET /v1/cache-uploads` lists runs, the cache service
also uploads its finished remote packs
([early uploads](NATIVE_CACHE.md#early-uploads)). Finalization stays the only
publication authority. An infrastructure retry of such a request can restore
the packs that the interrupted attempt finished
([retry maps](NATIVE_CACHE.md#retry-maps)): the controller pins the map's
digest in the retry's start as `retry_map_sha256` and stores the map on the
head as a source object before the start.

After the acknowledgment, the controller ends a request that is still
finalizing and releases the attempt as usual. A deferred request keeps its
terminal state and end time. No bucket credential reaches the controller or a
build container. The cache service owns the profile update sequence; its
journals and ledgers survive restarts, and a pending finalization resumes from
its journal ([publication](NATIVE_CACHE.md#publication)).

## Pending cache admission and recovery holds

`max_unpublished_attempts` limits outstanding publishing attempts across all
projects (default 4, range 1 to 1,024). Size it for the available storage.
The controller reserves capacity before dispatch. Deferred publication,
failed evidence preparation, pending releases on any participant and
recovery holds keep that capacity. Each attempt counts once. The controller
reconstructs the count after restart (`controller/cache_admission.go`).

At the limit, or if the controller cannot read ownership records, new
publishing requests wait with `blocked_reason: cache_backpressure`. Their
failure and reason fields stay unchanged. Cancellation still works.
This check does not block patch or session builds. Unreadable records
never authorize deletion.

If the workspace manager cannot record the requested head retention, the
build reports `head_recovery_required: true`, `head_retained: false` and
`cleanup: false`, with the observed compiler exit. The controller keeps the
original result, source and head workspace, and can release the remote workers.
This recovery hold also uses admission capacity. It gives no publication
authority, starts no automatic compiler retry, and does not expire. The host
API has no retention repair operation, and a request cancellation or a
publication acknowledgment cannot clear the hold. Only the retirement of the
hold's head machine clears it ([Retired machines](CONTROLLER.md#retired-machines)).
