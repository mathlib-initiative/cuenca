# Workers

Each worker host runs compiler jobs for one or more builds. There are two
kinds of worker:

- An operator-managed worker is in the inventory. The operator installs it over
  SSH, like every other host of the cluster.
- An owner-managed worker belongs to someone else. Its owner installs it with
  the public tools and an invitation from the operator. The operator has no
  SSH access to it.

Both kinds use the same host programs and the same installation payload.

## Machine requirements

Use a dedicated machine with Debian 13 or Ubuntu 26.04 for the published amd64
release. Debian 13 on arm64 works with an arm64 release. Every worker and head
of a cluster installs the same runtime and complete toolchain set. Shared
personal workstations are not supported.

The installer installs Docker from the distribution. Only a head runs the
runtime image in Docker, for its source preparations. When Docker is already
installed, it must use its classic image store. The runtime download refuses
the containerd image store. To change the store, the machine's administrator
sets `features.containerd-snapshotter=false` in the Docker configuration and
restarts Docker before the installation. The administrator also decides what
to do with the images in the other store.

When Ubuntu restricts unprivileged user namespaces, the installer adds an
AppArmor profile only for the exact path of the pinned sandbox launcher. It
does not change the `kernel.apparmor_restrict_unprivileged_userns` sysctl.

The machine's administrator must approve the root installation, the firewall
rules, the WireGuard interface, the container runtime and the data filesystem.

Root installs the host programs, systemd units, build user (UID 10001),
sandbox launcher, settings, peers, trust file and firewall. The build user
installs and owns the runtime and toolchains in `/opt/cuenca/software`.
The [installer](install.md#software) never reads, runs or removes files
in that directory as root.

A worker runs code of the policy's projects only. The offline sandbox covers
the compiler and pack processes. Lake configuration, dependency cache
preparation and the worker's RPC handlers run on the machine as trusted
operations.

The machine needs a public IPv4 address that the other hosts reach, and UDP
port 51820 for WireGuard. Cuenca installs its own nftables table. Remove or
adjust existing input rules that would reject this traffic: an accept rule in
Cuenca's table does not override a drop in another table.

## Operator-managed workers

If the project has `remote_workers` set to `0`, all compiler jobs stay on the
head after you add a machine. To change the policy and add the
machine together, use the [distributed build example](../../examples/distributed-build.md).
The commands below assume the policy already requests workers.

Add the machine to `cluster.json` of the cluster directory
([inventory](install.md#inventory)) with `role` `worker`. Get its
`ssh-ed25519` host key through a trusted channel first. Each entry has a
stable UUID, the public and overlay addresses, the host key and SSH port, the
capacity (`cpus`, `memory_mb`, `slots`, `data_gib`) and the other settings
that the inventory section lists. Commit the change.

Slots limit the concurrent compiler jobs on a worker. Choose them within the
CPU and memory budget. Different machines can have different slot counts.

Each worker reports its effective unit memory limit to the coordinator.
Host slots count estimated job peaks across all builds against the memory
limit of `cuenca.slice`. Workers in the same build unit also share that
unit's limit. A job that needs the whole slice runs alone, even when another
job has no estimate.

To add the host to a running cluster, leave existing machines and service
inputs unchanged. In the deployment repository, with `CUENCA_SECRETS` and
SSH [configured](install.md#check-and-apply), review and commit your inventory
change. Replace `production` with your cluster directory.

```sh
git add production/cluster.json
git commit -m "Add a build machine"
RELEASE=$(cuenca cluster --deployment production release)
cuenca cluster --deployment production check --release "$RELEASE"
cuenca cluster --deployment production apply "$RELEASE"
cuenca cluster --deployment production status
```

This [additive apply](operations.md#apply-modes) checks the OS, architecture,
capacity, disk space and installation identity before installing the runtime.
Existing build machines receive peer updates without restarting their host
services. Control services restart briefly. Running builds continue.

A new machine can take work while other machines catch up.
Check `missing_peers` for the links that a [peer update](#peer-updates)
would enable.

A worker needs no copy of the project cache. It synchronizes the source and
fetches the inputs of its jobs. With the worker input cache, those inputs stay
in a bounded cache on the data filesystem. A later job uses a cached input after
it checks the input's SHA-256.

An unchanged worker that is offline does not stop another worker from joining
in an additive `apply`. It stays in the controller and the cache service. The
controller delivers its pending peer update when the worker returns.
Use `--strict` to require every host to answer. A change to the SSH source
networks of a managed worker-only host needs a drained `apply --full`.
Automatic updates preserve local SSH policy.

To remove a worker, drain it and remove it
([operations](operations.md#add-drain-and-remove-build-machines)). Removal does
not delete the provider's VM.

A head is an operator-managed worker with a `preparation` block and
`max_running_attempts` from 1 to 64. A head calls the host service of every
other build machine with its own identity (role `head`). It decides the source
of a request and the output map that the cache publishes. It also needs
operator access for recovery, so an owner-managed worker cannot be a head.

## Owner-managed workers

The operator never sees the WireGuard private key of an owner-managed worker or
the key of its host service. `cuenca worker request` makes both keys on the
machine. The request holds the certificate of the host service, and the
invitation holds the certificates of the callers. Neither file holds a secret.
The machine has the requirements above. The `check`, `status`, `apply` and
`services` commands open no SSH connection to it.

The machine owner follows [Lend a machine to a Cuenca cluster](../owner-managed-workers.md).
This section gives the operator's steps.

### Enrollment

1. Give the machine owner the URL and the SHA-256 of the manifest of the tools
   release. The owner installs the tools, runs `cuenca worker request`, and
   sends `request.json`. This file is public. It holds the name, the UUID, the
   WireGuard public key, the certificate of the host service, the public IPv4
   address, the architecture and the capacity, and optionally the free-space
   reserve (`--min-free-bytes`) and the worker input cache. Without
   `--min-free-bytes`, the worker takes the cluster's `execution`
   `min_free_bytes`. The reserve must be below the free-space target of the
   data filesystem: one quarter of `--data-gib`, at most 60 GiB.

   Two checks apply. `cuenca worker request` checks `--min-free-bytes`, or the
   default of 10 GiB without it, so a data image of 40 GiB or less needs
   `--min-free-bytes`. `owner approve` checks the reserve that the worker gets.
   When a check refuses, the owner makes a new request with a smaller
   `--min-free-bytes`.

2. Approve the request and apply:

   ```sh
   cuenca cluster --deployment production owner approve request.json
   cuenca cluster --deployment production apply "$RELEASE"
   ```

   `approve` records the request in `owner-workers.json` in the state directory.
   It assigns the first free overlay address from `.100` in the control node's
   /24; `--overlay-ipv4` selects another one. The additive `apply` adds the
   WireGuard peer and the firewall rules to the managed hosts. The worker is
   then pending. A pending worker is not in the controller, the heads' host
   lists, the cache service or the observer.

   Also allow UDP port 51820 from the worker's public address in the provider
   firewall of the managed hosts.

3. Export the invitation and give it to the machine owner through a private
   channel:

   ```sh
   cuenca cluster --deployment production owner export NAME --output invitation.json
   ```

   The command prints the SHA-256 and the generation of the invitation. Each
   export has a higher generation. The invitation holds no secret: its trust
   list gives the certificates of the control services and the build heads,
   and the worker's own certificate from its request. The invitation also holds
   the pinned tools release, the public runtime fields, the host settings, the
   public cache destination and the public WireGuard configuration of every
   peer. It holds no controller, principal or bucket credential and no operator
   path.

   Give the SHA-256 to the owner through a channel that the owner trusts. You
   can also put the file at a presigned HTTPS URL. `cuenca worker install
   --invitation-url` follows no redirect, limits the size and does not print
   the URL.

4. The machine owner runs `cuenca worker install --auto-peers`. The installer
   checks the SHA-256, every field, the UUID, the WireGuard key and the tools
   release before it changes the machine. It refuses an invitation with a lower
   generation than the installed one. It renders the WireGuard and firewall
   files from the checked fields, and runs no hook, script or file from the
   invitation. The installer records the invitation in
   `/etc/cuenca/invitation.json`, and marks it complete at the end of the
   installation. Only then does the worker's host service report the SHA-256,
   the generation and the peer revision of the invitation in the `info` of
   `/v1/status`.

5. The operator activates the worker:

   ```sh
   cuenca cluster --deployment production owner activate NAME "$RELEASE"
   ```

   A build head from the invitation checks the worker over WireGuard.
   If the head cannot connect to the worker, the tool tries another
   head from the invitation. The `apply` that follows needs SSH access to every
   head. Machines that you add after the export do not invalidate the
   invitation.

   The head checks the registered WireGuard key and overlay address and
   requires a recent handshake.
   It calls `GET /v1/status` of the worker's host service over mutual TLS with
   its own identity (role `head`) and the worker's recorded certificate, and
   checks these items:

   - The installed invitation must be the last exported one (the same SHA-256,
     generation and peer revision).
   - The worker runs no attempts, and it has the registered slots, workers and
     free-space reserve.

   The controller checks the host API, the software, the revision and the
   toolchains (see [release changes](#release-changes-and-removal)).

   The admission has a fixed order. First the cache service enrolls the new
   membership; the cache service must be installed. Then an additive `apply`
   adds the worker to the controller, the heads' host lists and the observer.
   The worker is active only after the `apply` status check confirms that the
   controller has the new membership. When the cache service step fails, the
   worker stays out of service; run `owner activate` again. When the `apply` or
   its status check fails after the cache service step, run `apply` again.
   `owner list` reports `in_service` only for an admitted worker.

### Peer updates

Run `apply` after a change to the inventory. The operator tool signs
a complete snapshot of the new membership. The control node and heads get
their configuration from the installer. The controller sends each worker-only
host its signed snapshot over the existing host API. It retries until the
worker confirms the revision and digest. The operator machine can go offline.

The first installation pins the public signing key. A cluster without this key
needs one `apply --full`, and one new invitation and activation for each owner.
Later peer changes need no owner action. Owners get public endpoints only.
Managed peers on a shared private network use their private endpoints.

Check the installed and desired revisions with these commands.

```sh
cuenca cluster --deployment production status
cuenca cluster --deployment production owner list
```

`missing_peers` lists links that a worker has yet to confirm. For example, if
`owner-x` lacks `head-2` and `worker-d`, the new head can start builds with its
own slots or other workers. A head that both workers know can use them and
supply inputs that they cannot fetch directly. After the update completes, the
controller can schedule `owner-x` on `head-2`. The next build sees the new
transfer link.

An offline worker keeps its previous permissions, including those of removed
peers, until it applies an update. Check `owner_updates_pending` after removals.
If the controller's identity or WireGuard path changes and the old connection
no longer works, export a fresh invitation and repeat installation and activation.
A change to the signing key requires a new enrollment.

### Offline owner-managed workers

An active owner-managed worker can be offline. `status` and `apply` report it
as not reached. The cache service installer probes the reachable managed hosts
and every new or changed member. Unchanged owner-managed workers stay in the
cache service. To take an offline worker out of service, remove it.

### Release changes and removal

A release change uses a drained `apply --full`. The controller configuration
holds the update pin of the release: the URL, SHA-256 and size of the root
filesystem archive of the runtime, and the toolchain set. Each machine reports
the pin of its installed software in `/v1/info` (`software`). When a machine
reports another pin, the controller sends it the configured pin and gives it
no new work. The machine's host service ends when it is idle. At its next
start, the build user downloads and checks the archives, runs the sandbox
checks, and moves to the new software. A failed step keeps the installed
software, and the machine gets no new work. It tries the pin again after 10
minutes. When a release changes only the software, an owner-managed worker
stays active and its owner does nothing.

Only the controller can send an update pin: the route takes only the role
`controller`. A compromised head has the role `head` on the worker: it can
read the status, prepare workspaces and start workers there, but it cannot
start an attempt or install other software on the worker.

The owner installs again only when the root part changes. Before an `apply`
changes any host, it compares the compatibility key of each owner-managed
worker with the current one. The key covers the files of `deploy/host` that
root runs on a worker, the execution settings, the native outbox and the cache
service destination. These files are the root programs (`topology.py`,
`prerequisites.py`, `configure.py`, `precheck.py`, `attempts.py`,
`data_balance.py` and `profile_sync.py`), the modules that they import, and the
unit files of `systemd/` (`owner_workers.root_files`). The key includes the
SHA-256 of each file, so even a comment edit in one of them changes the key.
Files used only by the build user or the control node, such as `software.py`
and `toolchain_fetch.py`, do not count. A signed peer update leaves the key
unchanged.

A drained `apply --full` takes a worker with another key out of
service. The worker stays pending until its owner installs a new invitation
and the operator activates it again. An additive `apply` refuses such a
change. Install the new tools release before the export. An invitation from
before the change has a lower generation, so the owner's installer refuses it,
and the worker cannot report it as installed.

A worker stays active after changes to head attempt limits, policy users,
reader profiles or the project list. The upload policy fixes the HTTPS
authority and bucket; it accepts valid artifact scopes within that bucket.
A changed upload policy selects a normal owner install without `--full`.
The machine must still be idle for that install.

The owner declares the worker input cache in the request.

To remove an owner-managed worker, let its requests end. Then run the
commands below. After that, the machine owner runs `cuenca worker remove`.

```sh
cuenca cluster --deployment production owner remove NAME
cuenca cluster --deployment production apply "$RELEASE" --full
```

The full `apply` contacts only managed hosts. It removes the worker's
certificate, peer and firewall rules from them, the cache service and the
observer. The removed worker does not need to answer. Until the full `apply`
ends, `owner approve` refuses a new registration with the same name, so that no
new registration gets the old peer.

After removal, check [peer updates](#peer-updates) for workers that have
yet to confirm the change. An offline worker keeps the old peer until it
receives the signed update.
