# Operate a cluster

Run these commands in your [deployment repository](install.md#make-your-deployment-repository).
Replace `production` with your cluster directory. Set `CUENCA_SECRETS` to
the secrets directory. To select the pinned release, run:

```sh
RELEASE=$(cuenca cluster --deployment production release)
```

Commit configuration changes before you run `apply`, which refuses uncommitted
changes. Use `status` to check which commit is installed. Use the client API
for individual requests and the dashboard for the cluster queue and host logs.

- [Change the build frontend](#change-the-build-frontend) or [add a toolchain](#add-a-toolchain).
- [Resolve stalled publication](#publication-does-not-finish) or [check disk pressure](#check-disk-pressure).
- [Manage machines](#add-drain-and-remove-build-machines), [upgrade](#runtime-upgrade) or [recover the control node](#control-node).

## Change the build frontend

Cuenca ships the Lake driver as `default`. Before selecting another
frontend, verify the [frontend protocol](../../go/docs/BUILD-FRONTEND.md)
and test the project's actual targets and cache.
Install matching controller, preparation, host, worker and stub versions.
If the installed archives have no `lean/default/`, drain requests, close
sessions and replace the archives together with the runtime. Check that each
frontend ID in the policy names an installed frontend.

1. Prepare a [verified archive](releases.md#toolchain-archives) for each Lean
   pin that the project uses. Each archive contains both frontend IDs. Keep the
   previous release and archives for recovery.
2. Update `production/toolchains.json` if the archives changed. Set
   `projects.<id>.build.frontend` in `production/policy.json` to the new ID
   and commit the changes.
3. The policy is a service input, so a change to it needs a
   [full apply](#apply-modes). Stop submissions and wait for builds,
   publication and cleanup to finish. When all machines are idle, run these
   commands from the deployment repository:

   ```sh
   RELEASE=$(cuenca cluster --deployment production release)
   cuenca cluster --deployment production check --offline --release "$RELEASE"
   cuenca cluster --deployment production apply "$RELEASE" --full
   cuenca cluster --deployment production status
   ```

4. Submit a new request for a known commit. Check `frontend` and `state` in
   the [attempt result](../../go/docs/HOST-API.md#attempt-and-result).
   Check `lake_arguments` in the attempt specification. Test a clean build,
   a repeat and a [restore with Lake](../users/ci.md#public-native-cache-reads).
   Use a representative library target if the default includes executables.

To return to the Lake driver, remove the field or set it to `default`,
commit and repeat steps 3 and 4. Requests, retries and open sessions keep
their selection. Open a new session for each test. A missing frontend
fails the build. Before removing an installation, finish all requests
and close sessions that still need it.

## Capacity

Set two limits separately. `max_running_attempts` limits simultaneous builds
on a head. Worker slots limit simultaneous compiler jobs. A head can run
only one native cache attempt per cache key at a time, even with spare slots.

You provision the machines and register them with the cluster.
The controller reserves capacity on those machines. A running build can add workers up to
`build.remote_workers`. For a patch or session build with local slots and
without a clean build, the head can start alone. It starts remote workers
when at least one job per local slot waits for two consecutive progress
samples (about two seconds). Publishing builds prepare workers at the start.

The Lake driver prioritizes the critical path for full builds and named targets.
More workers help only when independent jobs can run. Check queue depth,
slot use and job durations. Measure preparation and publication separately
from compilation. Use library targets for full builds.

`cache_publication_wait_seconds` in `controller.json` sets how long a completed
build holds the next build of its project for publication. A short value lets
compilation and publication overlap; the next build can then miss artifacts
that are not published yet. A longer value gives more reuse between queued
commits. Publication can end before this time. Admission still waits until the
head confirms the release of the workspace. The client's `wait` always waits
for the publication or a final recovery outcome. Wait for it before you submit
a repeat that must reuse the cache.

`max_unpublished_attempts` limits outstanding publishing attempts across
projects. Count each attempt once, from the start through publication and
release of all participants. Unresolved workspace recovery also counts.
At the limit, new publishing requests wait with `cache_backpressure`.
Size the limit for retained workspaces plus persistent caches.
See [admission and recovery](../../go/docs/FINALIZATION.md#pending-cache-admission-and-recovery-holds).

Workers can upload their packs directly to the bucket. The cache service uploads
from the head's artifact store when no worker holds an archive. The head still
receives the module outputs for Lake and keeps a full workspace during
publication. Count these files when you size a head. The data filesystem is an
image file, so it also uses space on the filesystem that holds it. Monitor both
free-space values.

## Publication does not finish

1. As the request owner, run `cuenca-client result ID`. Check `state`,
   `cache`, `settled` and `blocked_reason`. A terminal build with
   `settled: false` still has pending work. A queued build with
   `cache_backpressure` is waiting for earlier publications or cleanup.
   Check [which requests publish](../architecture.md#build-kinds) first.
2. From the deployment repository run
   `cuenca cluster --deployment production status`. Check free space,
   unreachable machines and the time of the last cache service report.
   A stopped service leaves its last report in place.
3. On the control node, as root, check the service and read the cache
   report from the private `GET /v1/status` endpoint. The installed helper
   uses the controller's local certificate. Keep the output private.

   ```sh
   systemctl is-active cuenca-cache.service
   cd /opt/cuenca-control/deployment/host
   python3 -B -c 'import control_install, json; print(json.dumps(control_install.admin_status()["control"].get("cache"), indent=2))'
   ```

4. If the service stopped after a configuration refusal, correct the
   configuration and follow [apply modes](#apply-modes). If it is reporting,
   compare `status.projects` with `status.max_ledger_entries`,
   `status.max_ledger_bytes` and `status.max_map_bytes`. A full ledger or
   accepted map stops publication for that project. See
   [cache service state](#cache-service-state).
5. If the limits allow publication, check the head and worker logs for
   failed copies and [outbox cleanup](#pending-uploads). The controller
   retries incomplete evidence without recompiling. An unreachable worker
   can keep a reservation after the [publication deadline](../../go/docs/FINALIZATION.md#worker-hosts-at-the-deadline).
6. Inspect `cuenca-client status ID` for `head_recovery_required` on the
   attempt. This [recovery hold](../../go/docs/FINALIZATION.md#pending-cache-admission-and-recovery-holds)
   preserves a workspace whose retention could not be recorded. It has no
   timeout. Only [retiring the head](#retire-a-lost-machine) clears it.
   Use retirement only for a machine that will never return.

Leave unacknowledged evidence and reservations intact. Once the service
recovers, run `cuenca-client wait ID` and check the final `cache` value.

## Cleanup and recovery

Configure source retention, workspace cleanup and minimum free space as part
of the installation. Check the disk block of the host status, the service logs
and the disk use. Do not delete an active workspace or a publisher outbox to
free space.

### Runtime and disk layout

The build user keeps one runtime and the toolchains of one set in
`/opt/cuenca/software` on the OS disk ([software](install.md#software)). After
a new pin passes its checks, the build user removes the other runtimes and
toolchains. Only a head runs the runtime image in Docker. An idle installation
keeps the head's new image and the image that it replaces, for a rollback, and
removes the other untagged runtime images; on other machines it removes them
all. It leaves tagged Docker images. It removes nothing while an attempt, a
worker or a source preparation is active.

The data image takes 32 GiB less than the free space of its filesystem when
the installation allocates it; the software folder, Docker, the journal and
`/var/tmp` use that margin. A later installation needs 5 GiB free there, the
space that it writes as root, and prints the free space that is left. The
runtime preload removes the archive that it copies to `/var/tmp` of a machine
after Docker loads it; the head that sends it keeps the archive of the
release.

systemd removes the unit of an attempt or a preparation when it ends, also
after a failure. The record of the attempt or the preparation keeps the result.

A host keeps a native cache per toolchain cache key. The head store is
`/var/lib/cuenca/native-lake-cache/<cache key>`. Worker stores are under
`/var/lib/cuenca/host/workspaces/native-cache/<cache key>`. The host service
removes the stores of a key that leaves the toolchain table
([scheduled cleanup](#scheduled-cleanup)) and keeps the stores of the other
keys. A runtime update with the same set keeps all of them.

Btrfs needs unallocated space to grow metadata. Deleted files can leave partly
used chunks, so file creation can fail even with free space. The creation of a
workspace template needs 16 GiB of unallocated space
(`seal_reserve_bytes`). The host checks free space separately.

On hosts with `data_gib`, `cuenca-data-balance.timer` checks unallocated
space every 10 minutes. Its target is the smaller of 32 GiB and one eighth
of the device. Below that target, it balances data chunks with usage filters
0, 10, 25, 50 and 75 in order. It stops once the target is met. If the last
step fails to recover enough space, reduce the amount of stored data.

The worker input cache has bounds and fills again after a loss. Published
artifacts are durable data. Removal of published objects needs a retention
policy that also covers maps and external readers.

### How the host frees space

Every minute the host checks free space against the smaller of 60 GiB
and a quarter of the data filesystem. Below that target it removes
recoverable data, oldest first within each round.

| Data | How the host determines age |
| --- | --- |
| Workspace template | Snapshot creation time |
| Native artifacts on heads and workers, Mathlib cache files | File modification time across all cache keys |
| Workspace Git mirrors (`git-mirrors`) | Last use of each mirror directory |
| Preparation mirrors (`capture-mirrors`) | Most recent use of any entry. Cleanup removes the directory as a unit. |

Each round considers the templates and up to 4,096 names per store.
The host resumes at the previous directory position. Btrfs lists files
in creation order, so each round compares ages only among its candidates.
Cleanup stops once the removed bytes cover the deficit. A pass deletes
at most one template and counts no bytes for it because Btrfs reclaims
subvolume space asynchronously. The next pass measures the result.

After 30 seconds the host finishes the current round and starts no more.
Cleanup can run during builds without a maintenance lock. Each scan finds
new Mathlib directories without a restart of the host service. The host refuses attempts below
`min_free_bytes`, which the installer requires to be below the target.

### What cleanup protects

- Builds hold `cuenca.lock` for the whole time they use a store, including
  through an overlay. They wait up to two minutes to get the lock. Cleanup
  skips locked stores. When it acquires the lock, it holds it through the
  current round of removals. Cleanup can repeatedly skip a busy store.
- Cleanup skips files with an unexpected owner or type and files writable
  by the group or others. The status counts those files as kept.
- If another operation holds the template lock, cleanup skips templates
  for this pass.
- The host skips a cache key's artifact store from acceptance of an attempt
  until it ends. Afterward, the output map protects the files it names
  until the controller releases the attempt. A restored file can predate
  the attempt. Check `consecutive_skips` for `head-native/<cache key>`
  and `worker-native/<cache key>`.
- A scoped template whose live workspace is in use stays.
- A Git mirror stays while a fetch or a reader holds its lease
  (`<mirror>.lock`), and when it was used after the listing.
- The capture mirror directory goes only while no source preparation is
  active: a capture reads its mirror until it ends. The host service then
  replaces it with an empty directory.

### Check disk pressure

Read `disk` in the host status. Compare free bytes with the target across
successive checks. Alert on sustained low space or high `consecutive_skips`.
A complete pass can end below the target if there is nothing left to remove.

- The status reports free, total and target bytes, the last pass, the last
  complete pass and the reserve for new snapshots. Also check
  `system_free_bytes` and `system_total_bytes` for the filesystem that
  contains the data image under `/var/lib`.
- Each cleanup task reports removed files and bytes, entries kept, the skip
  reason and consecutive skips. Inspect `templates`, `git-mirrors`,
  `capture-mirrors` and the `head-native`, `worker-native` and `mathlib`
  tasks for each cache key.
- Each pass below the target writes a `disk space pass` line to the
  `cuenca-host` journal. Lake can fetch evicted artifacts again.

### Scheduled cleanup

Each minute, whatever the free space, the host service also runs these
cleanup tasks:

- `sources`: it removes the source objects that nothing used for one day.
- `workspaces`: it removes the released workspace records that are older
  than 48 hours. A release moves its workspace to `released/`. The status
  counts as `unreadable` a workspace whose record the task cannot read; the
  task continues with the others. The status counts as `stale` the workspaces
  whose record is older than one day and that are neither ready nor released: a
  crash stopped their preparation or release. To release a stale workspace, run
  `python3 /opt/cuenca/deployment/host/workspace.py release HANDLE` as root on
  the machine. `HANDLE` is the name of the workspace directory in
  `/var/lib/cuenca/host/workspaces/`. The release refuses a workspace whose
  worker runs, or that a process uses. Use `inspect` in place of `release`
  to read the record first.
- `worker-records`: it removes the records and logs of ended workers that are
  older than 48 hours.
- `retired-stores`: it removes every store of a cache key that left the
  toolchain table: the head store, the worker native cache, the cache
  outbox, the worker input cache and the Mathlib directories. The stores of
  a key stay while the host keeps an attempt of that key (skip
  `attempt_retained`). The publication of such an attempt cannot succeed,
  so remove a toolchain from the set only after its publications end. On
  a head the task also removes the project index (`projects/<project>` of
  the store) of a project without an installed profile, and every Mathlib
  directory of a live key that no installed profile names, the default
  `mathlib/<cache key>` included. A store that a build holds stays until the
  next run (skip `store_busy`).

### Pending uploads

The cache service asks a host to clean the outbox of each build after its
publication, and the controller asks it for the outbox of an attempt that
cannot publish (`outbox-cleanup/<cache key>`). The cleanup holds the outbox
lock and runs on a busy host too. It also removes the archives that no receipt
names. It skips a receipt that its reader refuses or that is not a regular
file of the service user, counts it (`invalid_receipts`), and removes it
after 48 hours, with the old cleanup records and the temporary files of
workers. A receipt that it cannot read stops the cleanup.

The full scan of one cleanup stops at 250,000 receipts, 500,000 entries or
128 MiB of receipts. Above these limits, the cleanup reads all receipts of the
outbox again, and keeps in memory only the receipts of the build. It removes
the receipts of the build. With the last receipt that names an archive, it
removes the archive when no receipt of another build names it. Each call
removes at most 4096 files, and the next call continues. The status then gives
the limit as the skip reason (`receipt_limit`, `entry_limit` or
`metadata_limit`). The other archives that no receipt names, and the old
invalid receipts and temporary files, stay until the outbox is below the
limits again. A build with more than 250,000 receipts blocks its cleanup.

This second scan has a known limit. It reads the whole outbox under the outbox
lock, and the cache service and the controller give a cleanup call 40
seconds. When the read takes longer, no cleanup call completes, and the outbox
does not get smaller.

The status block `cleanup` covers the outbox cleanups and the tasks of the
[scheduled cleanup](#scheduled-cleanup). For each task it gives:

- the time of the last run, and of the last run without a skip or an error;
- the files and bytes that the last run removed;
- the skip reason, the number of skips or errors in a row, and the last error;
- the counts of the task (`counts`).

A run that removes something or fails writes one `cleanup` line to the journal.
A failed outbox operation writes its cause.

### Recover after an interruption

Each attempt and each source preparation runs as a systemd unit of its own. The
build stops itself at the attempt's deadline (the project's
`deadline_seconds`). If its process does not end within 10 minutes after the
deadline, the process ends itself, and systemd stops the rest of the unit. All
attempt units share one time limit: `RuntimeMaxSec` is the longest deadline
that a host takes (24 hours) plus 10 minutes. This bound stops only a process
that cannot end itself. Every source preparation has a deadline of 30 minutes;
its unit stops after 35 minutes.

The host unit and each attempt unit check before their start that the data
filesystem is mounted at `/var/lib/cuenca`. Without it, the unit does not
start. Only an attempt or a preparation also checks the free-space reserve
before its start.

After a service restart, read the durable request state before you submit
again. A build can be complete while its publication or cleanup is pending. The
controller and the cache service continue these steps. Collect the result after
the client's `wait` ends.

When a worker disappears, the other workers can continue the build. A worker
whose cleanup cannot end stays reserved until its host confirms the release.
Publication can continue from the head. Do not reuse that worker's name, and do not clear its
reservation to skip the cleanup.

### Cache service state

The cache service (`cuenca-cache.service`, user `cuenca-cache`, ID 10003) keeps
its state in `/var/lib/cuenca-control/cache`:

- `projects/PROJECT/objects.jsonl` is the project's ledger of verified objects:
  Lake hash, SHA-256 and size. Its first line binds it to the endpoint, the
  bucket and the scope; the service refuses a ledger of another destination. A
  crash can leave a torn last line, which the next start removes. A ledger holds
  at most 2,000,000 objects.
- `publications/ATTEMPT/` is the journal of one publication: the frozen
  finalization, the accepted and delta maps, the sealed plan, the revision
  receipt and the acknowledgment. The service removes a journal after the hosts
  released their outbox copies and the controller no longer has the request.
  Until then the journal answers client cache exports.

After each release pass, at most every 15 seconds, the cache service sends
its status to the controller. The controller gives it as
`control.cache.status` in its status
([status](../../go/docs/NATIVE_CACHE.md#status)): the count and the size of
the journals, the fill level of each ledger and accepted map, and the result
of the last removal of old catalog maps. At the bound of a ledger or of an
accepted map, publication of that project stops.

The cache service merges revision maps for the exact repository, commit,
toolchain and platform. A targeted build keeps the earlier entries; its newly
accepted entry wins for an input hash that is already present. The service
writes a map only when the earlier map has its own publisher metadata and
checksum, and it writes with the map's ETag. A concurrent update causes a retry
of the publication. A revision map is a cache index, not a proof that a full
build covers the commit.

To add a Lake package to a published repository, keep the existing project
and its ledger. Add a [project and profile](install.md#project-policy) for the
new directory. Submit a build for each project you want to cover. A build
of the new project extends the same revision map when the revision key
matches. Existing artifact URLs and map URLs stay valid. An attempt's cache
export and its accepted map cover only its own project.

### Profile catalog growth

The cache service advances the accepted private map of each project in the
profile catalog, `/var/lib/cuenca-control/catalog` on the control node. Each
head keeps a replica. The catalog gets one map for each publication that
changes a project's selection. Each map is about the size of the project's
current map, at most 128 MiB.

On publication the cache service merges outputs into the selected map. It
updates the modification time of each private map that it replaces. A head that
fetched the earlier profile then has one hour to download that map.

Cleanup holds the project's update lock. It removes maps that no installed
profile selects and whose modification time is more than one hour old.
Other unselected maps retain their write times. The first cleanup after
installation or a baseline change with `apply --full` can therefore remove
old maps immediately. Check `catalog` in the cache service status for map
size and the last cleanup result.

When a head updates its replica, it removes private maps the profile
no longer lists only if no other attempt uses that cache key.

A drained `apply --full` updates each cache key's reader configuration,
external maps and `mathlib_cache_directory`. It keeps the installed private
accepted maps and retains immutable files that earlier profiles name. The
installed profile must use the current schema. A changed scope, service,
private service endpoint or cache directory is refused. A project that the
cluster directory no longer names is retired with its accepted maps. A
missing installed file is refused. The installers check these conditions
before they stop a service. A baseline change that removes or replaces an
external map of the root package also needs a new catalog generation
([start a catalog over](#start-a-projects-catalog-over)).

### Start a project's catalog over

Each project's profile in the catalog has a catalog generation
([native cache](../../go/docs/NATIVE_CACHE.md#catalog-generations)). A head
starts a build only from a workspace template of the same generation, and the
cache service refuses the publication of a build of another generation. So
after a new generation, the next build of the project is cold on every head,
and its publication names every module that it builds. The accepted maps
stay: the build restores what they name and compiles the rest.

Give a project a new generation in these cases:

- After a restore of the catalog from any older copy, before submissions open
  again: a template can hold outputs that the older maps do not name.
- With a baseline change that removes or replaces an external map of the root
  package.
- For a recreated or restored catalog whose profiles have no
  `catalog_generation`. The heads can keep templates of the catalog before it.

For a manual invalidation, see
[invalidate the caches of a toolchain](#invalidate-the-caches-of-a-toolchain).

1. Stop new submissions. Let active requests, publication and cleanup end.
2. On the control node, as root, give the project a new generation in each
   cache key. The command keeps the accepted maps. It holds the project's
   advance lock and replaces each `profile.json` atomically:

   ```sh
   systemctl stop cuenca-cache.service
   python3 /opt/cuenca-control/deployment/host/native_cache_config.py start-over PROJECT
   systemctl start cuenca-cache.service
   ```

3. For a baseline change, run `apply "$RELEASE" --full` after this.

The heads need no manual step. Each head takes the new profile with the profile
sync before its next attempt. Its host service removes the
templates of the earlier generation at its next maintenance pass, within a
minute. The native stores keep their artifacts: their names are content
hashes.

## Apply modes

`apply` has two modes:

- An additive `apply` installs new build machines and gives the existing
  build machines their new peers without restarting their host services.
  The control services restart briefly. It needs the deployed
  release, unchanged service inputs and unchanged configured machines. The
  service inputs are `controller.json`, `policy.json`, `cache-service.json`,
  `observer.json`, `intake.json` and the profiles; `deployed.json` records a
  digest of them. An
  unchanged worker that does not answer keeps its membership; `apply` records
  its peer update as pending and retries it later. `--strict` requires every
  machine to answer.
- `apply --full` reinstalls every managed machine. Every machine must be idle. A
  changed release, a changed service input or a changed machine needs it.

`drain`, `undrain`, `remove`, `owner export`, `owner activate` and the
`services` commands `cache`, `intake-tunnel` and `observer` change a running
service outside an `apply`. They refuse a cluster directory with uncommitted
changes, and one whose service inputs or inventory differ from the installed
ones; run `apply` first.

If `deployed.json` lacks the service input digest, only `check` and
`apply --full` can read the state. If the state contains `worker-input-cache.json`,
copy its limits to `worker_input_cache` on the corresponding nodes in
`cluster.json`, then delete `worker-input-cache.json` before you run
`apply --full`. After installation, `apply --full` removes redundant copies
of the service inputs from the state.

If the new cache binary refuses its installed configuration, `apply` leaves
that service stopped and disabled and reports the refusal. Run `services cache`
to write the current configuration and start it. An execution failure during
the check still stops the installation before services change.

Each `apply` restarts the controller and, if its configuration is valid, the
cache service. For a few seconds, the client API, the dashboard and the read
gateway do not answer. Running attempts continue on their heads.

## Add, drain and remove build machines

To add a build machine, follow the [worker installation procedure](workers.md#operator-managed-workers).
A new head also receives the static catalog and a replica of the current
profiles from the cache service.

To take a machine out of service:

1. Run `cuenca cluster --deployment production drain NAME --wait`. The
   controller places no new preparation, attempt or worker on the machine. Its
   running attempt, the publication of that attempt and its releases continue.
   A waiting request whose source is on the machine is prepared again on
   another head. The command returns when the controller reports the machine
   empty, after at most `--seconds` (default 7200). The wait does not hold the
   operator lock.
2. Remove the node from `cluster.json`, and commit.
3. Run `cuenca cluster --deployment production remove NAME "$RELEASE"`. The
   controller removes the machine and checks again that it is drained and
   empty. The installer updates the heads and control node. The controller
   delivers the signed removal to managed and owner-managed workers. Check
   [peer updates](workers.md#peer-updates) for pending confirmations.
   An offline worker keeps the removed machine's access until it applies the
   update. When the command fails after the controller removed the machine, run
   it again; it continues with the peers.
4. Delete the server at the provider.

`cuenca cluster --deployment production undrain NAME` gives a drained machine
work again. Every `apply` keeps the drain marks (`drained.json` in the state
directory). `drain` refuses a machine that the controller does not know.

`drain`, `undrain` and `remove` change the running controller with a
configuration reload (SIGHUP). The command waits up to 300 seconds for the
reload. When the controller refuses the change, the command puts the earlier
configuration back. When the controller does not answer in time, the command
keeps the new configuration and records no change. Check
`cuenca cluster --deployment production status`, then run the command again.

### Retire a lost machine

A machine that will not come back, for example a destroyed server, can hold
pending releases. The controller then never reports it empty, and `remove`
refuses it. Retire it with the offline `retire-machine` operation
([retired machines](../../go/docs/CONTROLLER.md#retired-machines)):

1. Run `cuenca cluster --deployment production drain NAME` without `--wait`,
   remove the node from `cluster.json`, and commit.
2. On the control node, as root, stop the controller, remove the machine from
   its configuration, run the operation and start the controller:

   ```sh
   systemctl stop cuenca-controller.service
   python3 - NAME <<'PYTHON'
   import json, sys
   from pathlib import Path
   path = Path("/etc/cuenca-controller/controller.json")
   config = json.loads(path.read_text())
   config["machines"] = [m for m in config["machines"] if m["name"] != sys.argv[1]]
   path.write_text(json.dumps(config, indent=2) + "\n")
   PYTHON
   unshare --mount --propagation private -- sh -c '
     mount --bind -o ro /etc/cuenca-controller /config &&
     mount --bind -o ro /var/lib/cuenca-control/identity/controller /config/identity &&
     mount --bind /var/lib/cuenca-control/controller /state &&
     exec setpriv --reuid=10002 --regid=10002 --clear-groups -- \
       /opt/cuenca-control/current/bin/cuenca-controller \
       --config /config/controller.json --state /state retire-machine NAME'
   systemctl start cuenca-controller.service
   ```

3. Run `cuenca cluster --deployment production remove NAME "$RELEASE"`. The
   controller no longer has the machine, so the command only updates the peers.

The operation refuses a machine that an attempt that has not ended names. It
drops the pending releases on the machine and deletes no file. Unpublished work
whose head is the lost machine stays unpublished; the operation lists it. For a
lost owner-managed worker, use `owner remove` and `apply --full`
([workers](workers.md#release-changes-and-removal)) in place of step 3.

## Runtime upgrade

Use `apply --full` to install the runtime and the systemd units required for
per-job memory measurements.

1. Stop new submissions. Let active requests, publication and cleanup end.
2. Install the new tools, as in [install the tools](install.md#install-the-tools).
   Keep the previous tools for a rollback.
3. In the cluster directory, write the URL and the SHA-256 of the new manifest
   in `release.json`, and write the release directory
   ([pin the release](install.md#pin-the-release)). Keep `toolchains.json` and
   the operator profiles unchanged for an executor-only release. Commit the
   deployment changes; CI checks them with the new tools.
4. Apply the release to the idle cluster. `apply` also installs the new
   control artifact and reconciles the cache service:

   ```sh
   RELEASE=$(cuenca cluster --deployment production release)
   cuenca cluster --deployment production check --offline --release "$RELEASE"
   cuenca cluster --deployment production apply "$RELEASE" --full
   ```

5. If an owner-managed worker's [compatibility key](workers.md#release-changes-and-removal)
   changes, `apply --full` takes it out of service. Send the owner a new
   invitation and reactivate the worker after the owner installs it.
6. If a head stored patch or session outputs in the same artifact store as
   publishing builds, [invalidate the caches](#invalidate-the-caches-of-a-toolchain)
   of each affected toolchain once before you resume submissions.
7. On the next build, check the worker log for a compiler job with
   `own_cgroup=true` and a positive `memory_peak_bytes`.
8. When a public project changes its toolchain, verify that Lake can read
   its next publication through the
   [public cache bucket](../../deploy/integrations/cloudflare/releases/README.md#public-native-lake-cache).
   Publications use the new toolchain automatically.

A runtime release does not change cache keys. Archive digests invalidate
workspace templates independently of artifact stores.

## Control node

The control node runs the request controller and the cache service as systemd
services from the control artifact of the release. It also runs WireGuard, the
firewall, the observer, the dashboard and the Cloudflare connectors. It runs no
host service, no Docker and no runtime image. The controller listens
on loopback. From the overlay, the firewall accepts TCP only on the port of the
cache service's read gateway.

These paths hold the installation:

- `/opt/cuenca-control/releases/SHA256/`: one control release with
  `cuenca-source.json`, `bin/cuenca-controller` and `bin/cuenca-cache`. A
  release directory does not change after the installer writes it.
- `/opt/cuenca-control/current`: a link to the active release.
- `/opt/cuenca-control/deployment/host/`: the installer and the modules that
  the operator's programs on the node use.
- `/var/lib/cuenca-control/controller/`: the controller's store (user
  `cuenca-controller`, ID 10002, mode 0700). GitHub logins are in
  `auth/github-sessions.json` there.
- `/var/lib/cuenca-control/cache/`: the cache service's ledgers and
  publication journals (user `cuenca-cache`, ID 10003, mode 0700).
- `/var/lib/cuenca-control/catalog/`: the profile catalog (user
  `cuenca-cache`, mode 0755).
- `/var/lib/cuenca-control/wireguard/`: the WireGuard key.
  `/etc/wireguard/cuenca.key` links to it.
- `/var/lib/cuenca-control/identity/controller/`, `cache/` and `observer/`:
  the key (`key.pem`) and the certificate (`cert.pem`) of each control
  service. `apply` creates them once during its initial checks. Root owns them.
  The group of a key is the user of its service (10002, 10003). Only root reads
  the observer's key (mode 0600), and systemd gives it to the observer.
- `/etc/cuenca-controller/`: the controller's configuration, policy, trust
  file and the tokens of the policy principals (root, group 10002, mode
  0750). The installer writes it.
- `/etc/cuenca-cache/`: the cache service's configuration, the trust file of
  its export API and the bucket credentials. `services cache` writes it.

`/var/lib/cuenca-control` is the state volume. A replaced VM that mounts the
same volume keeps the store, the catalog, the WireGuard key and the
identities.

The controller keeps free space on the state volume with the rule of the hosts
([cleanup and recovery](#cleanup-and-recovery)). Each minute it measures the
free space. The target is 60 GiB, or a quarter of the volume when that is less:
5 GiB on a volume of 20 GiB. Below the target, the controller removes the
runtime logs of ended requests, the oldest first, until the removed bytes cover
the difference. It removes no other file for space, and it keeps the runtime
logs of a request that has not ended. Below `reserve_bytes` the controller
refuses a new request with 429 `busy` and the text `the service is short of
disk space and takes no request at the moment`. When the free space is below
the sum of `reserve_bytes` and 1 GiB (the limit of one copy of runtime logs),
it also does not copy the runtime logs of an attempt that ends, and the error
of the attempt says so. The installer refuses a `reserve_bytes` that is not
below the target of the volume.

Other data on the volume grows with the publications. Each publication keeps
about one accepted map (at most 128 MiB) in three places: the output map of the
cache evidence in the controller's store, until the request expires; the
publication journal of the cache service, until the request expires; and the
catalog map, one hour after an advance replaced it. The requests, the
tombstones of removed requests, the ledgers (at most 256 MiB for each project)
and the build records that no cache service copies also stay. When these fill
the volume, the controller removes every runtime log and then refuses new
requests below `reserve_bytes`; make the volume larger. The status gives
`evidence_bytes`, and `journal_bytes` and `catalog.bytes` in the cache
service's report. A pass is complete when no source has more to give, so on the
control node check that `free_bytes` is not below `target_bytes`; a recent
`last_complete` does not show it.

The controller status (`GET /v1/status` of the private API) has a `control`
block: `disk`, with the fields of the `disk` block of a host and the one
cleanup task `runtime-logs`; `reserve_bytes`; `evidence_bytes`; the free and
total bytes of the root filesystem (`system_free_bytes`,
`system_total_bytes`); and `cache`, the last report of the cache service
(`reported_at` and `status`, [cache service state](#cache-service-state)). A
stopped cache service leaves its last report; compare `reported_at`.

The controller sees `/etc/cuenca-controller` at `/config` (read-only) and its
store at `/state/controller`. Its private API listens on `127.0.0.1:8095`, its
public API on `127.0.0.1:8097`. The cache service sees `/etc/cuenca-cache` at
`/config` (read-only), the catalog at `/config/native-lake-cache` (writable)
and its state at `/state`. Each unit runs as its own static user without
capabilities, with `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome` and
`PrivateTmp`. The controller has 512 MiB of memory and one CPU. The cache
service has 2 GiB and two CPUs. Each has at most 512 tasks. Neither service
can see the configuration or the state of the other.

### Restart, update and rollback

```sh
systemctl restart cuenca-controller.service cuenca-cache.service
```

Both programs continue from their files. For a few seconds, the client API, the
dashboard and the read gateway do not answer. Running attempts continue on
their heads.

An `apply` with a new release updates the control node. To roll back, check out
the commit of the previous release in the deployment repository, and apply the
previous release directory; the installer writes that release again. When the
services of a release are ready, the installer removes every other release
under `/opt/cuenca-control/releases/`. The releases of the observer and of
the intake tunnel stay; remove old ones by hand.

### Replace the control VM

Use this procedure when you can keep the state volume and the public IPv4
address. The control node keeps its WireGuard key and service certificates.
If you lost the volume, follow [Replace a lost state volume](#replace-a-lost-state-volume).

For a planned replacement, pause new submissions, finish running builds and
close open sessions. Stop the old VM before you attach its state volume to
another machine.

1. Create the VM with the same public IPv4 address. Mount the original
   volume at `/var/lib/cuenca-control`. Check that the `controller` and
   `identity` directories are present before you run the installer.
2. In `cluster.json`, give the control node a new `instance_id` and the
   `ssh_host_key` of the new VM. Verify the new SSH host key through the
   provider's console. Commit the inventory change.
3. Apply the deployed release. The command installs the prerequisites,
   WireGuard, the firewall, the control artifact and `/etc/cuenca-controller`
   on the new VM, and reinstalls the build machines with the same keys:

   ```sh
   cuenca cluster --deployment production apply "$RELEASE" --full
   ```

4. Reinstall the [control services](install.md#install-the-control-services)
   you used before the replacement. If you run the dashboard on the control
   VM, reinstall it after the observer.

   ```sh
   cuenca cluster --deployment production services cache
   cuenca cluster --deployment production services intake-tunnel --binary ~/cuenca-releases/cloudflared-linux-amd64
   cuenca cluster --deployment production services observer
   ```

5. Run `cuenca cluster --deployment production status` and check that the
   build machines are reachable. Collect a previously published build with
   `cuenca-client collect REQUEST_ID --output restored --cache`. Check that
   its output map and artifacts match the original export. Submit a new
   commit build and verify cache publication before you resume normal use.

The [cuenca-local recovery test](https://github.com/mathlib-initiative/cuenca-local#replace-the-control-host)
reinstalls the control services on a fresh Debian host with the same local
address and state volume. It checks the service identities, a previous
cache export and a new build. Test the dashboard, public IP transfer and
any external tunnel separately in your deployment.

### Replace a lost state volume

The control node keeps no state that needs a backup. When the state volume is
lost, the control node starts again with an empty store:

1. Let running attempts end, if the build machines still run them.
2. Create a new volume and attach it at `/var/lib/cuenca-control`. On a new VM,
   also do step 2 of [replace the control VM](#replace-the-control-vm).
3. Apply the deployed release. The node makes a new WireGuard key, which is a
   new peer key, and new identities for the controller, the cache service and
   the observer. The command reinstalls every build machine with the new key
   and the new certificates:

   ```sh
   cuenca cluster --deployment production apply "$RELEASE" --full
   ```

4. Install the control services again with the `services` commands, as in
   step 4 of [replace the control VM](#replace-the-control-vm).
5. Give each owner-managed worker a new invitation
   ([peer updates](workers.md#peer-updates)). Until its owner installs it, the
   worker refuses the new certificates of the control services.
6. Run `cuenca cluster --deployment production status`.

The lost volume held these data:

- The request history and the logs of the requests. Running requests fail, and
  clients submit them again.
- The build sessions. Users open new sessions.
- The GitHub logins. Users log in again.
- The ledgers of the cache service. They fill again: an upload of an object
  that is already in the bucket is conditional, and it matches the object.
- The accepted maps of the profile catalog. Each project starts again from its
  pinned profile in the deployment repository, with a new catalog generation.
  So the next build of each project and toolchain is cold, also on a head
  that keeps a template of the project
  ([the heads](#start-a-projects-catalog-over)). Its publication names every
  module again; a `--clean-project` build is not necessary. Then publication
  continues.

## Backups

Back up the operator state and the secrets on the operator machine. The secrets
and the tokens of the policy principals are credentials. The deployment
repository is the backup of the settings. The control node holds no state that
needs a backup ([replace a lost state volume](#replace-a-lost-state-volume)).
Encrypt each archive before it leaves the machine that made it, and keep it out
of Git and release storage. Published artifacts stay in the bucket.

### Operator state

The operator state is `~/.local/state/cuenca/CLUSTER`. `--state-root` or
`$CUENCA_STATE_ROOT` selects another parent directory. It contains:

- `credentials/`: the tokens of the policy principals (`principal-NAME`). They
  are the only credentials in the state.
- `service-certificates.json`: the certificate (public) of each service on
  each managed machine, which `apply` reads from the machine
  ([service identities](#service-identities)). The certificate of an
  owner-managed worker is in its registration record (`owner-workers.json`).
- `deployed.json`: the installed release, commit, path in the repository and
  digest of the service inputs.
- `configured-inventory.json`, `wireguard-public-keys.json`,
  `prepared-hosts.json`, `pending-peers.json`, `drained.json` and
  `known_hosts`: the installed membership and host keys.
- `owner-workers.json`, `owner-network.json` and `owner-invitations.json`: the
  owner-managed workers.
- `topology-key.pem` is the private signing key. Keep it on the operator
  machine. Back it up together with `topology-issued.json` and
  `topology-applied.json`. The first records the last signed revision,
  including an interrupted deployment. The second records the deployed views.
- `services/`: the service receipts.

Make the archive when no `cuenca cluster` command runs. Write it outside the
two directories:

```sh
cd ~
umask 077
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
tar -czf "cuenca-operator-$STAMP.tar.gz" -C ~/.local/state/cuenca cuenca -C ~ cuenca-secrets
```

## Change a project's cache store

For a repository with several packages, move all projects in that scope
together. Copy the shared objects once and follow the ledger steps for
each project.

Do this cutover while the cluster is drained. You copy the objects between the
stores and change the ledger destinations yourself. Keep the
source objects and a private copy of the project's ledger until the destination
passes verification.

1. Stop submissions. Drain attempts, cache publication and outbox cleanup.
   Verify that no publication needs a retry. Stop and disable
   `cuenca-cache.service` on the control node. Copy the project's ledger to a
   private place. Move `/etc/cuenca-cache/cache.json` to that place, outside
   `/etc/cuenca-cache`. Confirm that the service is inactive and the active
   configuration file is absent. Keep it absent until step 7; do not remove
   the credential files, profile catalog or state directory.
2. Copy the project's `artifacts/SCOPE/` objects to the destination at the same
   keys, then its `revisions/SCOPE/` objects for every toolchain and platform.
   Preserve object bytes, custom metadata and HTTP metadata. For a public
   destination, set artifact `Cache-Control` to
   `public, max-age=31536000, immutable` and map `Cache-Control` to
   `public, no-cache`. Keep telemetry in the private build records store.
3. Verify every entry of the project's ledger against the destination:
   `h` names `artifacts/SCOPE/HASH.art`, `n` is its byte length and `s` is its
   SHA-256. Include early uploads that no revision map references. Copy any
   missing objects and verify their bytes. Do not discard ledger rows to make
   an incomplete copy pass. Also verify every copied revision map and the
   artifacts it references.
4. Check the metadata of every revision map. Merges require
   `publisher=native-lake` and `sha256` equal to the SHA-256 of the exact map
   bytes. Verify the bytes against the trusted source before you restore
   missing fields. Preserve the HTTP headers and content type
   `application/vnd.reservoir.outputs+json-lines`. Future updates use the
   destination ETag, which may differ from the source ETag.
5. In `cache-service.json`, define the destination under `stores` and select
   it with the project's `store`. Each store specifies `endpoint`, `bucket`,
   `credentials_file` and optional `public`. Select a private named store for
   `build_records_store`. Add credential names to `secrets.json` and supply
   credentials with read/write access to the selected buckets.
   Each project's store determines its visibility.
6. While the cache service remains stopped and unconfigured, update only the
   first JSON line of
   `/var/lib/cuenca-control/cache/projects/PROJECT/objects.jsonl` on the control
   node. Set `endpoint` and `bucket` to the selected store's values.
   The endpoint has no trailing slash. Keep `version: 1`, `scope` and every
   following `h`/`s`/`n` entry unchanged. Preserve the owner and mode.
   Replace the file atomically and keep the private copy. Leave the
   toolchain profile maps unchanged.
7. Apply the reviewed deployment with `apply --full` and the required secrets.
   With no active `cache.json`, the control installer leaves the cache service
   disabled and automatic reconciliation reports it as uninitialized. Confirm
   that apply records the new deployment inputs and the service stays stopped.
   Then run `services cache` with the required secrets. It installs the new
   configuration and starts the service against the edited ledgers. Do not
   restore the old `cache.json` or start the service between these commands.
   Confirm that it opens every ledger. Reinstall worker invitations if the
   changed upload destinations alter their compatibility key.
8. Verify that read grants use each project's selected store. Run a new
   publication and a repeat that reuses it. Confirm that the maps follow their
   artifacts and that telemetry stays in the private store. For public
   projects, restore with Lake from the public origin of the new store
   and run `lake build --no-build`. Reopen submissions after these checks pass.

Recheck revision-map metadata after publication. Existing artifacts with
verified ledger entries need no bulk rewrite to add `sha256` metadata.
The ledger supplies the size and checksum for known objects. If an unknown
object already exists (HTTP 412 on conditional upload), the service reads
and hashes the bytes. Keep the byte checks in step 3 for all objects.

## Credentials

Each party gets only its own credentials:

- CI jobs and people get their principal token, workload identity or GitHub
  login.
- The dashboard gets the observer's bearer token.
- Each service has its own identity ([service identities](#service-identities)):
  the host service of each build machine, and the controller, the cache service
  and the observer on the control node. A head calls the other build machines
  with the identity of its host service, because it coordinates their work. An
  owner-managed worker is never a head.
- Only the control node holds the store credentials.

To revoke a machine, remove it as described above. Check the installed
revisions of the remaining workers. An offline worker keeps the removed
peer and its permissions until it receives the signed removal.

SSH keys belong to administrators. The hosts accept no public inbound HTTP or
HTTPS. The client API reaches the controller only through the outbound
connector, which forwards only `/v1/repo-builds`, `/v1/sessions` and `/v1/auth`.
The dashboard has its own connector. Administrative and peer traffic uses SSH
and WireGuard.

## Service identities

Each service has one identity: an ML-DSA-87 key and a self-signed certificate,
valid for ten years. The services call each other with mutual TLS. There is no
certificate authority. `apply` creates each key with OpenSSL
on its machine, once. A key never leaves its machine. `apply` reads the
certificates and records them in `service-certificates.json` in the operator
state. The request of an owner-managed worker gives its certificate, and
`owner approve` records it in `owner-workers.json`.

The keys are in these places:

- A build machine: `/etc/cuenca/identity/key.pem` and `cert.pem`, for the host
  service. Root owns them, and the build user (group 10001) reads the key.
  Only root reads a new key until the installation checks the account of the
  build user. The same rule applies to the keys of the control services.
- The control node: `/var/lib/cuenca-control/identity/controller/`, `cache/`
  and `observer/` ([control node](#control-node)).
- An owner-managed worker: `/etc/cuenca/identity`. `cuenca worker request`
  makes it, and the request holds the certificate.

The certificate of a service has the DNS name `SERVICE.cuenca`: `host.cuenca`,
`controller.cuenca`, `cache.cuenca` or `observer.cuenca`. A caller trusts only
the certificate of its receiver and checks this name. The URLs keep the IP
addresses, so a new address needs no new certificate.

### Trust files and roles

A receiver accepts a caller only when the caller's certificate is in its trust
file. The installer assigns each certificate one role according to the
machine and service where it read the certificate. Worker-only hosts
refresh these roles from signed snapshots and preserve their local admin.

- The host service (`/etc/cuenca/trust.json`): `controller` (the control API
  and the software and topology update routes), `head` (the routes that a head calls on a peer:
  information, sources, workspaces and workers), `cache` (the cache outbox),
  `observer` (the observation routes) and `admin` (the machine's own
  certificate: the root programs on the same machine, every route except the
  two update routes).
- The controller's private API (`/etc/cuenca-controller/trust.json`): `cache`,
  `observer` and `admin` (the controller's own certificate: `status` and the
  membership programs on the control node).
- The export API of the cache service (`/etc/cuenca-cache/export-trust.json`),
  on loopback only: `controller`.

The host service reads its trust file again for each new connection, so a new
or removed peer needs no restart. A trust file that is missing or not valid
refuses every caller.

A certificate that is not valid now (expired, or not yet valid) makes only its
own service unavailable: the other services refuse the connections with it and
log a warning. `apply` and `status` print a warning for each recorded
certificate that has expired or that has less than one year left. Rotate such
an identity.

### Rotate an identity

1. Stop new submissions. Let active requests, publication and cleanup end.
2. On a build machine, as root, stop the host service:

   ```sh
   systemctl stop cuenca-attempts.path cuenca-host.service
   ```

   The installation checks that the machine is idle. A running host service
   does not trust the new key, so it refuses that check. A stopped host service
   passes it.
3. Remove the identity directory on its machine, for example
   `/etc/cuenca/identity` on a build machine.
4. Run `apply --full`. The machine makes a new key, and every caller and
   receiver of the service gets the new certificate. The installation starts
   the host service again.
5. Check [peer updates](workers.md#peer-updates). Workers learn new head,
   cache and observer certificates automatically. A worker that no longer
   trusts the controller cannot receive its replacement identity over that
   connection. Export a new invitation for that owner and activate it.

To rotate the identity of an owner-managed worker, remove the worker, and let
its owner make a new request ([workers](workers.md#release-changes-and-removal)).

### Post-quantum settings

The certificates have ML-DSA-87 keys and signatures. The services use TLS 1.3
only. A receiver accepts only the hybrid key exchange groups with ML-KEM:
`SecP384r1MLKEM1024` and `X25519MLKEM768`. A Go caller offers only
`SecP384r1MLKEM1024`. A Python caller uses `X25519MLKEM768`, the OpenSSL
default. The machines need OpenSSL 3.5 or later. Known limit: Go has no setting
for the TLS 1.3 cipher suite, so two Go services use AES-128-GCM. CNSA 2.0
names AES-256.

## Add a toolchain

1. Select a prebuilt [toolchain bundle](install.md#toolchain-set) or
   [build and publish one](releases.md#toolchain-archives) for the new Lean
   version. Record the bundle URL, SHA-256, size and upstream Lean commit in
   `toolchains.json`.
2. Add optional start maps under each project's `<toolchain key>/` directory.
   Without maps, that toolchain starts cold. Keep maps of other toolchains.
3. Commit the deployment changes. Stop submissions and drain requests,
   publication and cleanup. Apply the deployment with `--full`.
   Owner-managed workers fetch the new bundle
   automatically. Changing only the toolchain set keeps
   [existing invitations valid](workers.md#release-changes-and-removal).
4. Verify that every host reports the complete set with equal digests. Run a
   build for the new toolchain, then a repeat that runs no compiler job. Check
   that Lake reuses the published artifacts.

Public projects publish each toolchain to the public bucket automatically. The
reader bindings need no change.

## Run different toolchains at the same time

The controller places one running native attempt per cache key on each head.
`max_running_attempts` also limits its total attempts. Set it to at least 2 for
concurrent builds of two toolchains, with an `attempt_memory_mb` budget that
fits both attempts and the host services. An installed toolchain set does not
change these resource limits.

For both builds to share a worker, set the worker's `max_workers` to at least 2
and set each project's `build.worker_slots` so their sum fits the worker's
`slots`. A build can otherwise occupy every slot. Check these limits on
owner-managed workers too. Apply the capacity settings with the new toolchain,
before you test concurrent builds.

## Retire a toolchain

Stop submissions and drain all work, including cache publication. Remove the
pin from `toolchains.json` and its start-map directories, then apply with
`--full`. Verify removal of its archives, templates, catalog subtree, outboxes,
worker inputs, native caches and Mathlib caches. Other toolchains keep their
caches. Published revision maps can stay readable until you delete them from the
public bucket.

## Invalidate the caches of a toolchain

There is no automatic command for this operation. Confirm each path first.

1. Stop submissions and drain requests, cache publication and cleanup.
2. Remove the toolchain's start maps from each project profile and its
   `native-cache-profiles/<project>/<toolchain key>/` directory.
3. On every host, remove only that cache key's native stores, outboxes, worker
   inputs, Mathlib caches and installed catalog subtree. Also remove the
   cache key's subtree of the catalog on the control node. Then run
   `apply "$RELEASE" --full`: it installs the profiles from the empty start
   maps, each with a new catalog generation. The heads remove the templates
   of the earlier generation themselves
   ([the heads](#start-a-projects-catalog-over)). Keep unrelated keys.
4. If published outputs were wrong, remove the affected repositories'
   `revisions/<repo>[/pt/<platform>]/tc/<toolchain key>/` maps. Remove the
   affected artifact objects and cache-service ledger entries as needed;
   artifact names are content hashes shared across toolchains. A new archive
   digest alone does not invalidate them.
5. Run a clean build and verify a restore with Lake before you accept
   submissions again.
