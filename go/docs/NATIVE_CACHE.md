# Native Lake cache

`cuenca-build --attempt NAME --lake-cache-profiles DIR` enables native Lake
cache reads and records a native output map in `lake-outputs.jsonl`. The build
loads `DIR/<cache key>/<project>/profile.json`, where the project is the
controller project of the attempt. It requires the offline executor and the
worker cache.
`--lake-cache-profile FILE` is the single-profile option of a standalone
development build; it has no project and no Lake sandbox, and an attempt
refuses it. The operator supplies every profile. Captured project sources
cannot select its paths or upload credentials. `cuenca-host
--lake-cache-profiles DIR` refuses a native cache attempt without a project or
with a project that has no profile.

The profile contains a `cache_key`, a persistent cache `directory`, the
public Lake system `config` and its `config_sha256`, `service`, `scope`, and
`mappings`. The host installer writes `directory` and the service `cuenca`.
Each mapping has an absolute `path` and a `sha256` pin. The build verifies the
cache key and the pins, freezes the input files, and imports maps with standard
`lake cache add`. One cache key serves one build at a time.

Each installation must implement the [frontend protocol](BUILD-FRONTEND.md)
and share compatible native artifacts for the pin.

## Projects

Every project of a cache key has the same `directory`. Its `artifacts/`
holds the immutable artifact bytes of all projects from the builds that can
publish. Its `unpublished/artifacts/` holds the same for the other builds:
patch builds and session builds. The public and private index generations of a
project are under `projects/<project>/` there, so builds of different projects
do not replace each other's generations. Each project has its own profile,
accepted maps and Mathlib cache directory. The repository sets the `scope`.
Projects for different Lake packages of that repository share the artifact
namespace and the revision maps for matching keys. An input hash names each
Mathlib archive, and a host cannot verify the archive locally, so two projects
do not share a Mathlib directory. Use
`/state/artifact-cache/mathlib-<project>/<cache key>`: the free-space loop of
the host service removes the oldest files from that directory and from
`/state/artifact-cache/mathlib`, each under its own lock.

A head Lake process runs in a Bubblewrap sandbox without `/config`
([offline execution](SERVICE-CONTRACTS.md#offline-compiler-execution)). It sees
the shared `artifacts/` as an overlay lower and writes new artifacts into the
private upper `builds/<attempt>/upper/`. After Lake exits, the trusted build
moves an upper file into `artifacts/` only if its name is the Lake hash of its
bytes and the name is absent.

A patch or session build runs sources that nobody accepted for the project, so
no publishing build reads what it writes:

- Its upper is `unpublished/builds/<attempt>/upper/`, and its artifacts go to
  `unpublished/artifacts/`. Its Lake sees both artifact directories. A name in
  both has the bytes of `artifacts/`.
- It reads the index generations of its project and seals none. A head without
  a publishing build of a project imports the maps for each build that does not
  start from a template.
- Its Mathlib archives go to the directory `unpublished/` in the project's
  Mathlib directory.

The store lock and the Mathlib lock cover both parts. The free-space loop
lists the `unpublished/` part of a directory first.

The controller places at most one native attempt per cache key on a head. A
build holds the shared store lock exclusively, and another build waits at most
two minutes for it. Different toolchains can run together up to the host's
configured attempt limit. Every policy project has a profile for every key.
Profiles, stores, outboxes, worker inputs and Mathlib caches are separate
between keys.

A restore of the cache service needs its ledgers
(`projects/<project>/objects.jsonl`) and the installed profile catalog
([cache service state](../../docs/operators/operations.md#cache-service-state)).

## Worker cache and Mathlib

`--worker-cache` prepares fresh head and worker workspaces. The head freezes
the cache configuration and maps for the build. Each worker materializes the
pinned source recipe and verifies those pins before admission. Workers fetch
the artifacts each job needs from peers or the head. Their preparation
receipts record pin validation. Lake on the head determines which targets need
compilation.

Both build units set `LimitSTACK=1G` for the recursive pack work of the rc1
toolchain's leantar. They also set `RUST_MIN_STACK=268435456` for its Rayon
unpack threads, and the Lake sandbox preserves this variable. These settings
apply to all installed toolchains; the explicit leantar thread stack size of
the rc2 toolchain takes precedence.

For Mathlib-based projects, set `mathlib_cache_directory` to the persistent
compressed Mathlib cache on the head. This requires `--worker-cache`. The head
runs the exact checkout's `lake exe mathlib/cache get` before output tracking.
Its normal build performs native restoration. The cache executable can compile
locally. The head records its log and elapsed time (`head_cache_preparation`)
apart from distributed compiler jobs. If the helper completes with a nonzero
exit code, the build continues without the Mathlib cache. Its diagnostics remain
in the log, and Lake validates any partial downloads. Cancellation, deadlines,
signals, sandbox or launch failures, and preparation integrity errors still
prevent the head build from starting.

The head journal records compiler outputs and cache restores. The Lake driver
covers declared artifacts for the head audit, including unchanged ones.
Separate workers
[verify inherited artifacts](WORKER-INPUT-CACHE.md#first-use-verification).
Native pack jobs refresh the finalized trace before execution.

## Templates

On Btrfs, a head workspace can start from a
[template](WORKSPACE-MANAGER.md#templates): the sealed workspace of an earlier
build of the project with the same cache key, the same
[catalog generation](#catalog-generations) and the same dependency
sources. The dependency digest in the template key covers the declared
packages and the path, mode, and content digest or link of every dependency
file, so a dirty dependency file changes it. A change to the root package does
not. A separate root configuration digest in the key covers the root
`lakefile.lean` and `lakefile.toml`, so a configuration that drops a library
never starts from a template that holds the library's outputs. Neither digest
changes the native cache.

A workspace that starts from a template already holds the build directories of
its dependencies. The head then does not run `cache get`, and the result has no
`head_cache_preparation`. Lake checks every trace in the build. Without a
template, the head runs `cache get`. The native cache has no separate store
of dependency build directories.

A successful head build of the default targets records the maps that it
imported: the directory `.cuenca-template-maps` beside the workspace
description holds `maps.json` (cache key, configuration digest, route, and
the digest and route of each map) and a copy of each root-package map of the
profile route. A sandboxed Lake cannot write there. A template is a snapshot of
the workspace, so it holds the record of its build.

A build whose workspace has such a record imports only the difference. The
cache key, configuration, route and the maps of other routes must be equal
to the record. The head then computes the entries that the current maps of the
profile route add or change, as for `tail-delta` below, and imports them with
one stock `lake cache add` into an empty private view. The build log records
`index=template-delta` and the number of entries. With equal maps the build
imports nothing, and the view starts empty. Lake still gets the view and the
store overlay. Such a build neither reads nor publishes the index generations
below.

The record only removes imports. The Lake state of the workspace already
holds the results that the recorded maps gave to its build, and Lake checks
every module against its traces. A module that the workspace does not hold and
that no imported entry covers is compiled. For example, a patch on a base older
than the template's commit compiles the modules of that base that the template
does not hold, where a full import would restore them. This costs time, not
correctness. A record that does not fit, an input hash that left the maps, a
different header, a corrupt copy, or a line in an unexpected form causes the
ordinary import, and the build log records the reason. Only a successful build
of the default targets replaces the record. A failed build and a build of named
targets keep the record before them. They can only have removed or replaced
outputs that the record covers, and Lake compiles those again. An older record
thus gives a larger delta and not a wrong one. In a build session, the build
after a compile error imports only the new entries.

## Catalog generations

Each project's profile in the catalog has a `catalog_generation`: 32
lowercase hexadecimal digits. The control installer gives a project a new
generation when it creates the project's directory in the catalog: at the
first installation and for a new project. The operator's `start-over`
command gives a new generation and keeps the accepted maps
([start a catalog over](../../docs/operators/operations.md#start-a-projects-catalog-over)).
A reinstall and an advance keep it. A profile without the field has the
empty generation. Heads never make a generation. The profile sync copies it
into the head's replica, and the host service removes the templates of
another generation at its next maintenance pass. The reader configuration
of a profile has the name `SHA256.toml`, so the control node and every head
name it the same way. If a profile names `config.toml`, the installer writes
the configuration under its digest name and preserves the accepted maps.

A workspace template holds Lake state whose outputs the accepted maps of its
generation name. The generation is part of the template key, so a build of a
new generation never starts from such a template. Its first build is cold,
and its publication names every module that it builds. A stale replica of the
same generation still selects the template: that is safe, because the
accepted maps of one generation only grow. The cache service refuses the
publication of a build whose profile has another generation than the
installed profile. So a build that read its profile before the catalog
started over cannot advance the new catalog.

## Maps and index generations

The head keeps native artifact bytes in its toolchain-specific cache. Mutable
input and output maps stay private to each request. A map can specify
`package` for a dependency and a paired `service` and `scope` for an upstream
reader. Dependency and upstream maps precede the private root-package map.
Publication keeps those baseline maps apart from new root-package results.

With `isolate_mappings: true`, a build shares the persistent artifacts and
imports its mappings into a private view of the cache directory. On Btrfs, such
isolated builds can reuse the index that stock Lake generates for the
public map prefix. This applies to root-package maps with services declared in
the pinned system configuration and a root `lakefile.toml`, without a
`lakefile.lean`. The identity includes the exact TOML, configuration, ordered
public map digests and routes, cache key, and toolchain. The prefix can be
empty: a project whose profile has only its own root map has no public
generation and uses only the private generation below. Other layouts use
ordinary imports (`index=fallback`).

The head keeps one read-only public index generation under the cache lock.
Each build uses a private writable snapshot, then imports its current private
maps. Private results do not enter the public index. A changed public identity
replaces the generation. The next eligible build reclaims interrupted staging
views. Index failures fall back to ordinary imports. The build log records hit
or miss and separates import and snapshot times.

The head also keeps one read-only private index generation. It holds the public
prefix plus the imported private maps of one route, and copies of those maps.
Its identity is the public identity plus the profile service and scope. The
head seals it after the imports and before `lake build`, so build outputs do
not enter it. A later build with the same identity and the same private maps
imports nothing (`tail-hit`). With changed private maps, the build imports only
the new or changed entries with one stock `lake cache add` (`tail-delta`).
This gives the same outputs tree as a full import, because Lake writes one
file for each input hash. An input hash that leaves the private maps, a
different header, a corrupt stored copy, or a line in an unexpected form
causes the ordinary import. The build log records the reason. A failed import
still fails the build.

A request can set `clean_project: true` to compile without native cache map
imports. This requires fresh captured Git workspaces in worker-cache mode.
Standard Mathlib preparation stays enabled. Output packing and publication stay
enabled, including successful modules from a build with a compiler failure.

## Trust

Like standard Lake, this path trusts existing local artifact files. Fresh maps
do not protect shared bytes against local modification. The ingest check uses
Lake's 64-bit hash, which is not cryptographic, so a repository can still
construct a colliding artifact name. A patch or session build cannot place
such a file where a publishing build reads it ([projects](#projects)). The
builds that can publish share one trust domain. The deployment must enforce its
admission policy; the project sandbox keeps admitted repositories apart but is
not a boundary between mutually untrusted projects. A separate service holds
the publication credentials.

## Output map and remote packs

The output map contains only modules compiled during this invocation, including
regenerated IR. The Lake hook changes which successful outputs the map records;
it does not change compiler decisions, input hashes or archive formats.
Unchanged modules need no archive because a build requests a map. The cache
service merges these partial native maps with earlier accepted maps.

Lake saves the `-o` output map only after it reports the build result. When
Lake stops before that save, the attempt has no output map. Its
`cache_evidence` receipt then records the absent file
([finalization](FINALIZATION.md#native-cache-finalization)), and the
attempt publishes no new maps. Worker outbox receipts and artifact names do not
replace the map.

Lake sends its ordinary `leantar` command through the executor after it
accepts compilation and finalizes traces. A pack job has a `:ltar` suffix and
only its own artifacts and trace as inputs. Count pack jobs apart from compiler
jobs. The archive still returns to the head for standard Lake hashing and map
creation.

`cuenca-host --cache-outbox PATH` keeps successful remote pack archives outside
released workspaces. `cuenca-build --cache-outbox PATH` does the same for its
local workers. Each receipt records attempt ID, job, SHA-256, size, and relative
archive path. A receipt means kept locally, not published. A failure to keep an
archive logs `cache_outbox_failed` and does not turn successful compilation
into a compiler retry.

The outbox is untrusted staging data. The host service uploads only bytes that
match an accepted head result, and it freezes them before upload. Publish
native maps only after the referenced objects have verified durability
receipts. Upload retries reuse kept archives and do not start compilation. The
runtime options alone publish nothing: the cache service (`cuenca-cache`) and
the controller's [native cache
finalization](FINALIZATION.md#native-cache-finalization) do.

## Worker outbox operations

`cuenca-host --publisher-config FILE` serves
`POST /v1/cache-outbox/{locate,upload,cleanup}` to the role `cache` of its
trust file, the cache service. The machine's own role `admin` also reaches
these routes. The host performs these operations in its own process
(`internal/cacheoutbox`) and starts no helper process. The root-owned policy
names the permitted endpoint/bucket pairs and the installation identity. It
contains no credential, and the host refuses a policy with other fields. Each
endpoint is the fixed HTTPS authority of its bucket provider. The request
selects its installed cache key. The publisher requires
`--cache-outbox STATE/cache-outbox/CACHE_KEY`.

A request names archives only by Lake hash and SHA-256. It cannot name a path,
a command or a destination. The host runs one publisher operation at a time,
and a second concurrent call gets 503 with `Retry-After: 1`. An operation is
limited to 1 MiB of request and 180 seconds.

- `locate` takes at most 256 descriptors. An archive is present only as a
  regular file of the expected size. The host follows no symbolic link.
- `upload` takes 1 to 128 grants and at most 1 GiB. Each grant must name the
  permitted HTTPS authority and bucket pair, the key
  `artifacts/<valid scope>/<Lake hash>.art`, and the exact
  signed headers. The host opens each archive without following a link. It
  copies the archive to an unnamed scratch file and checks size, SHA-256 and
  MD5. Then it sends only that copy. At most eight PUT requests run at once.
  They use the standard HTTP client with verified TLS, no proxy and no
  redirect. A pooled connection is reused only after the host reads the
  complete response.
- `cleanup` takes one acknowledged build. Its installation identity must
  match the policy. One call deletes at most 4096 files; the next call with
  the same binding goes on.

  The call holds the outbox lock (`cuenca.lock` of the outbox) exclusively. A
  worker holds that lock shared from the link of an archive to the commit of
  its receipt, so builds can run during a cleanup. An archive that no receipt
  names is thus garbage, and the cleanup removes it.

  The cleanup skips and counts (`invalid_receipts`) a receipt that the reader
  refuses or that is not a regular file of the service user. A cleanup removes
  such a receipt after 48 hours, with the old records of the cleanup journal
  and the temporary files of workers. A receipt that cannot be read stops the
  cleanup. A worker commits only a receipt that the reader accepts, so it
  preserves no empty archive.

  The scan stops at 250,000 receipts, 500,000 entries or 128 MiB of receipts.
  Above these limits the call reads all receipts again and keeps in memory only
  the receipts of the build. It then reads only the receipts of other builds
  whose name has the SHA-256 of an archive of the build. It removes the
  receipts of the build. When no receipt of another build names an archive of
  the build, it removes the archive before the last receipt that names it.
  Thus no archive stays without a receipt that a later call finds. This second scan removes no orphan archive, no invalid receipt and no temporary file.
  It gives the limit as the skip reason of the status. A build with more than
  250,000 receipts blocks the call (`blocked`).

  Known limit: the second scan reads the whole outbox under the outbox lock. The
  cache service and the controller give a call 40 seconds. Cleanup cannot
  progress on an outbox that takes longer to read.

An upload makes at most three attempts for network errors, 429, 500, 502, 503
and 504, with delays of 250 ms and 1 s. Each attempt sends the whole frozen
copy again. A certificate failure is not retried. The PUT is conditional, so a
retry is safe: a 412 answer gets a readback by the cache service.

Project scope changes do not require worker re-enrollment. The cache service
already holds the store credentials and enforces project publication policy.

A head with `--lake-cache-profiles` serves each cache key through
`POST /v1/cache-store/{describe,upload,hints}` to the same roles:

- `describe` takes at most 256 artifact names (`<hash>[.<ext>]`, any Lake
  extension) and returns size, SHA-256 and MD5 of each regular file of
  `<store>/artifacts`, or null for a missing one. A link or a special file is
  an error. One call hashes at most 4 GiB; the caller asks again for names that
  the answer leaves out. With an attempt, a name that the store lacks is read
  from the running attempt's overlay upper, and only bytes whose Lake hash is
  the name are described.
- `upload` is the outbox upload for files of `<store>/artifacts`, with the
  same grant checks, frozen copies and transport.
- `hints` reads at most 1 MiB and 256 lines of a running attempt's pack log
  after an offset.

These routes read; only `upload` takes the shared host maintenance lock. The
store keeps every artifact that a pending publication names: native eviction
needs an attempt store without records, and the controller releases the head
attempt only after the acknowledgment.

## Publication

Only an attempt that the controller lets publish reaches the steps below
([controller decisions](CONTROLLER.md#controller-decisions)). An
attempt of a patch build or a session build runs with the project's profile:
it restores from the accepted maps, writes its output map and packs its
archives as any build, and its new artifacts enter the head's
`unpublished/artifacts/`. Nothing of it reaches the bucket, the ledger, the
accepted maps, `artifacts/` or an index generation. A publishing build seals a
generation before Lake writes outputs, so the generation holds only the
imported maps.

The cache service (`go/cmd/cuenca-cache`, `internal/cacheservice`) is one
process with its own user, configuration and state. Its subcommands are
`serve`, `once` and `check`. It holds the named stores' credentials, uses the
AWS SDK for every signature and conditional request, and reads no build host
file. Each store uses path-style addresses and its own signing `region`
(default `auto`). Direct requests and presigned URLs use the same SDK client.
The signing region does not affect the ledger identity or the upload
destinations allowed on workers. The service owns these resources.

- a ledger per project: the objects that it verified in the bucket, keyed by
  Lake hash, with SHA-256 and size. The ledger is bound to its endpoint, bucket
  and scope. Appends are batched per upload group with one fsync.
- a journal per published attempt, which drives the steps below.
- the advance of the accepted private map in the installed profile catalog,
  under the same advance lock as the operator's baseline tool, and the
  removal of old maps of the catalog.
- the read gateway and client cache exports.

Its configuration names the full `toolchains` table, `platform` and `heads`:
the enrolled hosts that run native attempts. The service accepts a finalization
or an early upload only from a head of that list. It sends every head-side
operation (describe, hints, store uploads) to the attempt's own head. The list
can be empty. Each head has its own native store; the project's bucket is the
shared copy.

Each project selects one named `store`. A store fixes its endpoint, bucket,
credential file and optional `public` flag. Uploads, early uploads, revision
maps, read grants and the project's ledger all use that store. There is no
second copy in another bucket. `build_records_store` selects a private store
for telemetry independently of project destinations.

A public store uses `Cache-Control: public, max-age=31536000, immutable` for
artifact uploads and `public, no-cache` for revision maps. Stock Lake
reads the public bucket directly. The release reader serves no cache
routes. Changing destinations requires a drained
[store cutover](../../docs/operators/operations.md#change-a-projects-cache-store),
including the ledger header. Existing public objects remain public until an
operator removes them.

The read gateway also serves the installed profile catalog to callers inside
`allow_cidr`, so that every head can keep a replica of it:
`GET /profiles/<cache key>/<project>/profile.json` answers the checked profile
with an `ETag` of its SHA-256 and honors `If-None-Match`.
`GET /profiles/<cache key>/<project>/<sha256>.jsonl` answers one map of the
project's catalog directory whose content matches its name. Every other name is
404. A stale replica is safe: a build with an older profile compiles more and
publishes nothing wrong.

A head that does not run the cache service keeps a root-owned replica at
`/etc/cuenca/native-lake-cache`. The installer places the static part of each
project there and then runs `deploy/host/profile_sync.py` once. A drained
`apply --full` updates reader configuration, external maps and the Mathlib
cache directory for each key and preserves private accepted maps. It
refuses changes to the scope, service, private service configuration or native
cache directory. It also refuses missing installed files and removed projects.

The attempt unit runs the sync again as a privileged `ExecStartPre` after the
preflight. This pass selects the attempt's project and cache key from the
installed catalog so that earlier projects cannot consume its timeout. If the
record does not identify an installed entry, it falls back to a full sync. The
gateway address comes from the private service in the reader configuration.

For each project, the sync asks for `profile.json` with `If-None-Match`,
downloads the maps that the replica does not have, and checks each map against
its name. It accepts a new profile only when every field except the private
mappings and the catalog generation equals the installed reader policy. It then
replaces `profile.json` atomically. When the gateway is down or gives a bad
answer, the replica stays and the attempt starts with it. Only a project
without a valid replica keeps the attempt from starting.

After the replica has the gateway's profile, the sync removes each private map
that the profile does not name. It does this only when no attempt of the cache
key runs except the attempt whose start runs the sync (`catalog_maps.py`,
`--attempt`). Only a running attempt reads the maps, when it freezes its cache
inputs, and the starting attempt loads the profile after the sync. The check
and the removal run under the advance lock of the project. An attempt record
that cannot be read keeps every map.

One finalization runs these steps; each is safe to repeat:

1. Freeze the controller's finalization and the installations of its hosts.
2. Plan: fetch the output map and the profile evidence and check their pins;
   check the build's readers, scope and catalog generation against the
   installed profile; merge the build's outputs onto the private maps that
   the installed profile selects now (the accepted map), and compute the rows
   that differ (the delta). The build can have read older maps, for example
   from a stale replica; the accepted map still names every module that the
   catalog names. Classify every delta
   artifact against the ledger. Only unknown artifacts are hashed, by the head
   (`describe`). The plan is sealed last; its digest is `publication_sha256`.
3. Make every delta object available: locate unknown `.ltar` archives in the
   worker outboxes, at most eight hosts at a time; presign each group of at
   most 128 files and 1 GiB just before its call; record 2xx acknowledgments;
   read back a 412 and record it only when size, SHA-256 and MD5 match. The
   rest, and every artifact with another extension, goes from the head's
   store. Known objects need no host call and no signature. If a sibling
   project has a verified entry in the same store and scope, compare its
   size and SHA-256 with the head's descriptor. Record a match in this
   project's ledger without uploading or downloading the object again.
4. With `revision_maps` and a commit that host preparation verified, merge the
   accepted map into the revision map. Every artifact in the accepted map
   must be in this project's ledger. The service finalizes requests in
   sequence. It preserves earlier rows from all packages at the same key
   and retries a conditional write against the latest map on conflict.
   Lake selects outputs by input hash. A later row for the same hash wins.
5. Advance the profile: the current private maps with the delta applied
   become its one private map.
6. Write the acknowledgment and send it to the controller.
7. After the controller confirms it, ask each frozen host installation to
   release the build's outbox copies. A journal goes when its request
   leaves the controller. One release pass runs at least 15 seconds after the
   previous one ended. It makes at most four host calls, starts none after
   15 seconds, and reads the controller at most eight times. It starts at the
   first journal that the previous pass could not serve, so every journal is
   reached. Every unsettled host of a journal is asked, so a busy head does
   not hide its workers; a host whose call fails is not asked again in that
   pass.

After each release pass the service removes old maps of the catalog and
sends its status to the controller. A private map that an advance replaced
stays for one hour after the advance, so that the profile sync of a head that
read an earlier profile can still download it. The advance sets the
modification time of the private maps that it replaces. Every other map that
no installed profile selects (a map of an earlier installation, an external
map that the operator's baseline tool replaced) has its write time. The
removal holds the project's advance lock, and reads only the profile
directories that exist. A plan reads only the current selection. A build
whose profile has another catalog generation than the installed profile is
refused (`status: refused`); the request then ends without publication.

A failed build whose Lake ran publishes its successful artifacts. After a
transient error, the next pass resumes from the journal. The service refuses
a publication if the catalog generation changed, a verified object has
different bytes or a merged map exceeds 128 MiB. If the repository map is
full, the previous map stays available. If only the private map overflows
at step 5, the completed repository update stays in place.

The log line of each publication reports the seconds of plan, describe,
classify, locate, upload, store, revision and advance.

The read gateway listens on the address that the profiles' reader
configuration pins. It serves `GET /artifacts/<scope>/<hash>.art` to the
private network. At startup the service indexes ledgers by scope. It
redirects to a signed read for an object verified by any ledger in that
scope and returns 404 for unknown objects. A single-package repository
requires one ledger lookup. A caller outside `allow_cidr` gets 403.

The export API (`/v1/publications/<attempt>`, `/map`, `/read`, and
`/v1/retries/<attempt>` of [retry maps](#retry-maps)) has its own listener on a
loopback address (`export_listen`), with mutual TLS: only the role
`controller` of its trust file (`export_trust`) reaches it. A publication call
takes the record's `request_id` and `accepted_map_sha256` as query values, with
a body of at most 16 KiB; a read names at most 16 artifacts of the accepted
map. Each listener runs at most 32 requests at once and answers 503 with
`Retry-After: 1` above that.

### Status

The cache service sends this JSON document to the controller
(`POST /v1/cache-status`), which gives it as `control.cache.status` in its
status:

- `journals` and `journal_bytes`: the count and the size of the publication
  journals;
- `max_ledger_entries`, `max_ledger_bytes` and `max_map_bytes`: the bounds of
  a ledger and of an accepted map; at a bound, publication of the project
  stops;
- `projects`: for each project `name`, `ledger_entries`, `ledger_bytes`, and
  `accepted_map_bytes`, the size of the private map that its profile of each
  cache key selects;
- `catalog`: the last removal of old maps: `last_run`, `bytes` (the maps that
  stay), `removed`, `removed_bytes`, `kept` (maps that no profile selects and
  that are too recent to go) and `error`.

## Early uploads

A successful pack job also appends one hint to
`cache-packs.jsonl` beside the output map: `{"h":"<hash>","n":<bytes>}`, at
most 160 bytes a line. When every `.trace` input of the pack names the same
16-hex `depHash`, the hint includes that input hash in `d` and the SHA-256
of the completed pack in `s` ([retry maps](#retry-maps)). The append
is not synchronized to disk, and the log stops growing at 64 MiB.

The cache service uploads finished packs while the build runs, when no
finalization waits. The controller lists the running native cache attempts
(`GET /v1/cache-uploads`, publisher principal). For one attempt at a time, the
service reads its hints from the head (`hints`), skips known hashes, and asks
the head to describe at most 32 archives and 256 MiB. An archive above 256 MiB
waits for finalization.
The head reads Lake's own entry, first from the store and then from the
attempt's upper, and describes only bytes with the hinted Lake hash. The
service then runs the same upload step as a finalization, from worker outboxes
only. This includes the head worker's outbox even when there are no remote
workers. The service never uploads from the live head store during a build.
If a batch fails, verified hints still count toward the retry map. A missing
entry holds the cursor for up to three passes. Cursors live in memory; a
restart reads the pack log again.
Early work records verified objects and writes no map, profile or
acknowledgment. The outbox copies of an attempt that never finalizes stay until
operator cleanup.

### Retry maps

An infrastructure retry of a trusted publishing request (a lost head, an
executor fault, an interruption) can restore what its interrupted attempt
finished, also on a replacement head. The interrupted output map is never
read or published.

- The cache service learns one row `depHash -> <hash>.ltar` from an early
  batch when the ledger confirms the size and SHA-256 of the original pack.
  The service keeps verified rows even when another pack must wait. The
  producing attempt's frozen catalog generation must be available and match
  the installed generation. The rows stay in memory per request, bound
  to the request, its source, project, cache key, toolchain archive and the
  installed catalog generation, and to the attempts that gave them. Another
  binding drops them; one input hash with two archives gets no row in that
  request. The service keeps at most 16 requests and 524,288 rows, 262,144 per
  request. Rows go when the request ends or leaves the controller, on a
  service restart, or after two hours without confirmation of activity. A
  clean build keeps none.
- The export listener serves `GET /v1/retries/<attempt>` to the controller
  only, with `request_id`, `project`, `cache_key`, `toolchain_sha256` and
  `source_sha256` as query values. It answers the rows only for exactly that
  binding and the current catalog generation, else 404.
- At the placement of an infrastructure retry of a publishing, non-clean
  request, the controller asks for the map of the previous attempt, checks
  its binding and form (`internal/retrymap`), keeps it in the request's store
  and pins its digest in the new attempt before the first send. Each send
  stores it on the head as a source object and the start names it as
  `retry_map_sha256`; a repeated start sends the same digest. A patch build,
  a session build and a clean build never get one.
- The head checks the object against the pin, the attempt's request, source,
  project, cache key and toolchain, and the build profile's catalog
  generation, and needs isolated mappings. It then adds the rows with one
  stock `lake cache add` of the profile route into the build's private view,
  after the index generations are sealed. The rows enter no index
  generation, no workspace map record and no profile. The log says
  `Lake retry map import rows=N from=ATTEMPT`, or why the map was not used.
  Anything missing or wrong is a cache miss.

Lake decides whether each restored archive fits its trace. After a retry
imports its map, Lake records all the outputs it uses, including restores.
Finalization reads only that attempt's Lake output, not the retry map.
A head with a pinned retry map cannot seal a trusted template.

Both early uploads and final publication require an enrolled head and the
current table entry's exact cache key and archive digest. A stale archive
cannot upload new objects. Artifact hashes and remote revision-map names keep
the native Lake format. The verified lock's `fixedToolchain` flag controls the
toolchain segment of the public revision key. The platform policy separately controls
the platform segment. For a fixed toolchain and a platform-specific project,
Lake reads `revisions/OWNER/REPO/pt/TRIPLE/COMMIT.jsonl`. Artifacts remain
under `artifacts/OWNER/REPO/HASH.art`. The package directory and the
internal toolchain archive digest never enter either URL.

To test the public reader locally, run the following in `go/` with
`CUENCA_TEST_LAKE` set to the absolute path of a stock Lake executable.
The test builds two packages, publishes their outputs to an in-memory
store and restores each package from the shared revision with an empty
local cache. Each package defines its own version of the same module.

```sh
go test -count=1 -run '^TestStockLakeMonorepo$' ./internal/cacheservice
```
