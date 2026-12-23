# Install a cluster

For a small installation from source or a prebuilt release, start with the
[two-host example](../../examples/first-cluster.md). It uses SSH forwarding
for the client API and a private bucket for the cache and build records.

This guide installs a cluster on blank hosts and checks it. You run the
commands on your own operator machine. The tools reach the hosts as root over
SSH.

You keep three things on the operator machine:

- A deployment repository: a private Git repository that holds every setting
  of the cluster, in a cluster directory. It holds no secret. `apply` installs
  what one commit of it says and records that commit.
- The secrets of the cluster, outside the repository: in a private directory,
  or in the environment of each command.
- The state directory: what the installation records, for example the
  certificates of the services, the tokens of the policy principals and the
  installed membership. The tools keep it in `~/.local/state/cuenca/CLUSTER`.

The commands use the repository `~/cuenca-deployment`, the cluster directory
`production` in it, the secrets directory `~/cuenca-secrets/production` and
the cluster name `cuenca`. Replace `API_HOSTNAME` with the public host name of
your client API, for example `cuenca.example.org`.

1. [Prepare the hosts](#prepare-the-hosts) and [install the operator tools](#install-the-tools).
2. [Create a deployment repository](#make-your-deployment-repository) and [pin the release](#pin-the-release).
3. [Configure the cluster](#write-the-cluster-directory) and [prepare the client connector](#publish-the-client-api-with-cloudflare-tunnel).
4. [Check and apply](#check-and-apply), then [install the control services](#install-the-control-services).
5. [Verify a build](#check-the-installation) and [give users access](#give-users-access).

## Topology

A cluster has one control node and one or more build machines. A WireGuard
overlay network connects all of them and carries the private build traffic.

- Use one control node for the request controller, cache service and
  observer. The optional dashboard and connectors also run here. The node
  runs no builds or Docker. Allow at least 2 CPUs, 4 GiB of memory and
  20 GiB free on `/var/lib`.
- Add build machines with the inventory role `worker`.
  A worker process runs compiler jobs. A **head** also prepares sources
  and runs build attempts, including Lake. It can use its own compiler
  slots, remote workers or both.
- For [owner-managed workers](workers.md), the machine owner runs the installer.

The inventory has no fixed machine count limit. Set `build.remote_workers`
per project to limit how many remote workers one build may use (0 to 64).
Allow a distinct overlay address for each machine. Owner-managed workers
use addresses in the control node's overlay `/24`. The installer configures
each machine with a WireGuard peer for every other machine, so doubling the
fleet roughly quadruples the total number of peer entries.

Install OpenSSL 3.5 or later on the operator machine. The first deployment
creates an ML-DSA-87 signing key for [peer updates](workers.md#peer-updates)
in the cluster's private state. Include that state in your backups.

Allow about 10 KiB per machine certificate when sizing configuration files.
The observer installation and cache deployment each accept up to 4 MiB,
including the host certificates. An owner invitation can be up to 1 MiB.
It includes certificates for the heads and control services.

The cluster has these external parts:

- An S3-compatible bucket (required). The cache service writes the native Lake
  artifacts and revision maps there. Use an HTTPS endpoint that accepts
  path-style addresses (`https://ENDPOINT/BUCKET/KEY`). Set the signing
  region for each store in `cache-service.json`. The default is `auto`
  for Cloudflare R2. For AWS S3, use the bucket's region.
  The service uses a static key pair, presigned GET and PUT, Content-MD5,
  object metadata, ETags and conditional writes (`If-None-Match` and `If-Match`).
  Grant object read and write access. With revision maps enabled, a HEAD
  request for a missing map must return 404. On [AWS S3](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html)
  this requires `s3:ListBucket` on the bucket in addition to `s3:GetObject`
  and `s3:PutObject` on the objects. Without it, S3 returns 403 and publication
  cannot create the first map.
- A way to reach the client API (required for clients). The controller serves
  the client API only on `127.0.0.1:8097` of the control node, and the hosts
  accept no public inbound HTTP or HTTPS. The tools install a Cloudflare
  Tunnel connector that forwards the client API from a public host name.
  You can also forward the port over SSH or supply another connector.
- The [release reader](../../deploy/integrations/cloudflare/releases/README.md)
  (optional). This Cloudflare Worker serves release files. A separate public
  bucket serves the native cache of public projects to Lake clients.
- The [dashboard](https://github.com/mathlib-initiative/cuenca-dashboard)
  (optional). It reads the observer.
- A GitHub App (optional), for GitHub login ([GitHub login](github-login.md)).

## Prepare the hosts

Provision dedicated Linux hosts with your provider. Record their addresses
and SSH host keys in the [inventory](#inventory). Each host needs:

- Debian 13 or Ubuntu 26.04 with systemd and cgroup v2.
- The architecture of the release. A release is built for one architecture,
  amd64 or arm64 (the `architecture` of its runtime record), and every host,
  the control node too, must have it. Published releases are for amd64. Ubuntu
  works only on amd64.
- SSH access as root or as a user with noninteractive sudo. Get the
  `ssh-ed25519` host key through a trusted channel.
- An IPv4 address reachable from the operator and the other hosts. The
  `public_ipv4` field can hold a routed private address. Hosts on a shared
  private network can use separate addresses for WireGuard. Keep every
  transport address distinct from the overlay addresses.

A build machine also needs local disk for the data filesystem (`data_gib`).
The installer reserves the full size of `/var/lib/cuenca-data.img`, including
any holes in an existing sparse image, without changing its data. After that
reservation, 32 GiB must stay free on the disk of `/var/lib` for runtimes,
toolchains and logs. When the image still needs space and
this margin is not free, the prerequisites and the
installation stop before any change, and give the largest `data_gib` that fits.
A later installation with a full image needs only 5 GiB free beside the image,
for the runtime archive that it writes and a small margin. A host without a
data image needs 13 GiB free there. If `/opt` is on another disk, that disk
needs 13 GiB for the runtime and 12 GiB for each pinned toolchain. If
`/var/tmp` is on another disk, that disk needs 3 GiB.
The online check reports free space at `hosts.NAME.disk`. On the control
node it checks the state mount or test marker and compares available space
on the state filesystem with `reserve_bytes`. The check does not access the
bucket. Verify publication and collection with the [first build](../../examples/first-cluster.md).
The installer installs Docker from the distribution. If Docker is already
installed, it must use its classic image store, not the containerd image store
([workers](workers.md#machine-requirements)).

The control node needs a separate block volume for its state. Mount it at
`/var/lib/cuenca-control` before the first installation, with an `/etc/fstab`
entry that uses the stable device name of the volume. The control installer
refuses to run when `/var/lib/cuenca-control` is not a mount point. A
replacement VM that mounts the same volume keeps the state and the WireGuard key
of the node ([operations](operations.md#replace-the-control-vm)). For a test
node that keeps its state on the root disk, run this on the node instead:

```sh
mkdir -p /etc/cuenca-control
touch /etc/cuenca-control/state-on-root-disk
```

The tools connect with one SSH key. Make a key on the operator machine and
authorize its public key for the login account on each managed host.

```sh
ssh-keygen -t ed25519 -f ~/.ssh/cuenca -C cuenca-operator
cat ~/.ssh/cuenca.pub
```

The login defaults to `root`. For a cloud image that authorizes another
account, set `"ssh_user": "admin"` (or the image's login name) on that
node in `cluster.json`. Cuenca runs commands with `sudo -n`. The account
needs full root privileges without a password or terminal. Test with
`ssh -T -i ~/.ssh/cuenca admin@HOST sudo -n id -u` and expect `0`.

The installer checks the source address and destination port that the SSH
server sees against the proposed firewall. Account for bastions and NAT.
Keep console access for recovery.

The installer writes an nftables policy on every host. It drops all inbound
traffic except:

- SSH from the inventory's `operator_cidrs`.
- WireGuard (UDP port 51820) from the other cluster hosts.
- TCP on the WireGuard interface from the overlay addresses. On a build
  machine, only port 8090 (the host API) and ports 32768-60999 (the build
  coordinator and the build workers) accept this traffic. On the control node,
  only the port of the cache service's read gateway accepts it.

Set the same inbound rules in the provider firewall. Allow these outbound connections.

- All hosts need their distribution package repositories. Each new build
  host also downloads pinned Bubblewrap directly from `deb.debian.org`
  over HTTPS and fetches the runtime and toolchains from the release origins.
- Heads fetch hosted sources directly from `github.com` over HTTPS at a
  public IPv4 address. This path disables Git proxies and redirects.
- The cache service connects directly to the bucket. Heads and workers
  use signed URLs for uploads. The head can retry a worker upload.
  For cold restores, Lake inside the build runtime must also reach and
  trust the bucket. Install any private CA in the runtime as well as on hosts.
- Clients that run `collect --cache` need HTTPS access to the configured
  cache origin. An SSH tunnel to the API carries only API traffic.
- The controller calls GitHub for login and workload identity. The observer
  reads `raw.githubusercontent.com`. The optional Cloudflare connector uses
  port 7844 (TCP and UDP).

## Install the tools

The operator machine needs Python 3.12 or later, Git, `ssh`, `curl`
and OpenSSL 3.5 or later with ML-DSA-87 support.
Use the manifest URL and SHA-256 from [your own release](releases.md)
or a compatible release from a publisher you trust.
Download and verify the manifest. Then read the URL and the SHA-256 of the
installer from it:

```sh
MANIFEST_URL=REPLACE_WITH_MANIFEST_URL
MANIFEST_SHA256=REPLACE_WITH_MANIFEST_SHA256
curl -fsSLo manifest.json "$MANIFEST_URL"
echo "$MANIFEST_SHA256  manifest.json" | shasum -a 256 -c
python3 -I -c 'import json; a = json.load(open("manifest.json"))["artifacts"]["installer"]; print(a["url"], a["sha256"])'
```

Download the installer from the printed URL to `install.py`, and verify it with
the printed SHA-256 and the same `shasum -a 256 -c` command. Then run it:

```sh
sudo python3 -I install.py --manifest "$MANIFEST_URL" --sha256 "$MANIFEST_SHA256"
export PATH="/opt/cuenca/tools/current/bin:$PATH"
```

The installer downloads the tools bundle, checks its SHA-256 and size, and
writes it to an immutable directory. Then it moves the link
`/opt/cuenca/tools/current` to that directory. Without root, give `--prefix`
with a directory of your own and use its `current/bin`. The installed
`release.json` is the verified manifest.

## Make your deployment repository

The tools contain a template repository in `examples/deployment`. It has a
README, a CI workflow and one cluster directory, `example`, with the example
values. Make your own private repository from it:

```sh
cp -R /opt/cuenca/tools/current/examples/deployment ~/cuenca-deployment
cd ~/cuenca-deployment
mv example production
git init
```

Keep the repository private. It holds no secret, but it holds the addresses,
host keys and projects of your cluster. Push it to a private repository, for
example on GitHub.

The workflow `.github/workflows/check.yml` checks each cluster directory on
every push: each top-level directory with a `cluster.json`. It installs the
tools of the release that the directory's `release.json` pins (next section)
and runs `check --offline` with them. The workflow names no cluster directory
and no release, so it needs no change. The check needs no secret and contacts
no host.

`policy-reference.json` shows every block of a project policy. It is not an
input of the cluster.

## Pin the release

`release.json` of the cluster directory pins the release with the URL and
the SHA-256 of its manifest, the values of [install the tools](#install-the-tools):

```json
{"version": 1, "manifest_url": "MANIFEST_URL", "manifest_sha256": "MANIFEST_SHA256"}
```

The cluster commands read a release directory. It holds the manifest
(`manifest.json`) and the release record (`release.json`): the `runtime` field
of the manifest, with the `control` artifact for the control node. The
`release` command writes it from the pin and prints its path:

```sh
cd ~/cuenca-deployment
RELEASE=$(cuenca cluster --deployment production release)
python3 -I -c 'import json, sys; r = json.load(open(sys.argv[1])); print(r["image"], r["architecture"], sep="\n")' "$RELEASE/release.json"
```

The command downloads the manifest, checks its SHA-256 and writes the release
directory to `~/.cache/cuenca/releases/MANIFEST_SHA256`; `--output DIR`
selects another directory. When the directory already holds the pinned release,
the command uses it without a download. The second command prints the runtime
image and architecture. The toolchain set is a separate cluster input.

Every command that takes a release directory refuses one whose manifest has
another SHA-256, or whose `release.json` differs from its manifest.

The record has two runtime archives. Every build machine downloads the root
filesystem archive (`rootfs_url`, `rootfs_sha256`, `rootfs_bytes`) into its
software folder ([software](#software)). A head also downloads the Docker image
archive (`archive_url`) for its source preparations. Each host checks the
SHA-256 and the size of what it downloads. `apply` downloads the
control artifact once to the operator machine, checks it, and sends it to the
control node.

## Write the cluster directory

A cluster directory has a fixed layout. The tools read these files and ignore
every other file, for example a `README.md` with your notes:

- `cluster.json`: the inventory.
- `toolchains.json`: the [toolchain set](#toolchain-set).
- `policy.json`: the project policy.
- `controller.json`: the request controller limits.
- `cache-service.json`: the cache service settings.
- `native-cache-profiles/PROJECT/`: the native Lake cache profile of each
  project.
- `observer.json`: the observer settings. The observer needs it.
- `intake.json`: the public host name of the client API tunnel. The tunnel
  needs it.
- `release.json`: the release pin.
- `secrets.json`: the names of the secrets that the cluster needs.

Every file states every setting. The tools refuse a file that omits a required
field. A block that turns a feature on is optional, but a block that is present
states all its fields. The example values are the recommended values.

The example directory is one consistent set. It names two public Lean projects
as examples: `rh` (the riemann-hypothesis repository) and `tauceti` (the
TauCeti repository). Replace them with your projects in every file, and make
one profile directory for each project of `policy.json`. The example policy
has no GitHub login and no workload identity, so the first installation needs
no GitHub App. [GitHub login](github-login.md) and
[GitHub workload identity](#github-workload-identity) add them later.

Then replace every `REPLACE_WITH_` value, and every example address, key and
identity:

- `REPLACE_WITH_VERIFIED_SSH_ED25519_HOST_KEY`: the host's `ssh-ed25519`
  public key, without a comment.
- `instance_id` of each node in `cluster.json`: the example UUIDs. Give each
  node a new UUID
  (`python3 -c 'import uuid; print(uuid.uuid4())'`).
- The toolchain placeholders in `toolchains.json`: verified archive URLs,
  SHA-256 values, byte counts and source commits. Follow the
  [archive layout rules](releases.md#toolchain-archives) for each pin.
  Replace the zero byte counts.
- `REPLACE_WITH_MANIFEST_URL` and `REPLACE_WITH_MANIFEST_SHA256` in
  `release.json`: the manifest of the release.
- Set `REPLACE_WITH_R2_ACCOUNT_ID` to the account ID and
  `REPLACE_WITH_R2_BUCKET` to the private bucket for build records.
  Set `REPLACE_WITH_PUBLIC_R2_BUCKET` to a separate public bucket for
  artifacts and revision maps. For another provider, replace each
  `endpoint` and set the corresponding `region`.
- The `scope` and the `mathlib_cache_directory` of each `profile.json`: the
  GitHub repository of that project, as `OWNER/REPO`, and
  `/state/artifact-cache/mathlib-PROJECT`.
- `cuenca.example.org` in `intake.json`: `API_HOSTNAME`.

The examples give the control node the overlay address `10.79.0.10`. The cache
service's read gateway listens there. If you change it, change it in
`cluster.json`, `cache-service.json` and each profile's `config.toml`.

### Toolchain set

The project's `lean-toolchain` selects the Lean version. The operator's
`toolchains.json` tells build machines where to download the corresponding
bundle. The project policy selects a [build frontend](../../go/docs/BUILD-FRONTEND.md)
from that bundle. You can omit `build.frontend` to use Cuenca's Lake driver.

Use a prebuilt Cuenca bundle or [package one](../../lake/README.md#package-a-pin)
from the official Lean release. The bundle contains Lean, Lake, Cuenca's
Lake driver and its tool adapters.

`toolchains.json` is a version 1 object with a `toolchains` map. Each key is an
exact pin, such as `leanprover/lean4:v4.37.0-rc1`. Its value maps architectures
(`amd64` or `arm64`) to `{url, sha256, bytes, source_commit}`. Every pin needs
an archive for the cluster architecture. Set `source_commit` to the upstream
Lean commit. The URL, digest and size describe the complete Cuenca bundle.

Select only the versions your projects need. During installation and updates,
each head and worker downloads missing archives from the specified HTTPS URLs
and verifies the size and SHA-256 before unpacking. Owner-managed workers
install the same set and must also reach these URLs.

Archives install at `/opt/cuenca/software/toolchains/<sha256>`. The host table
at `/opt/cuenca/software/current/toolchains.json` maps each pin to
`{cache_key, sha256, directory}`. The controller and cache service receive the
same table without `directory`. Readiness compares the complete set and its
digests.

### Inventory

`cluster.json` describes the hosts. It holds no service configuration.

The top-level fields are:

- `version`: 1.
- `name`: the cluster name, of lowercase letters, digits and hyphens. It names
  the state directory.
- `operator_cidrs`: the networks from which you connect over SSH. Each one is
  a /24 or narrower.
- `execution`: the settings of every build machine. It has only
  `min_free_bytes`, the free space that a host keeps before it accepts work.
  The example value is 10 GiB.
- `nodes`: the hosts, by name.

Every node has these fields:

- `role`: `control` or `worker`. A head has role `worker`, a positive
  `max_running_attempts` and a `preparation` block.
- `instance_id`: a lowercase UUID for this installation. Generate it once
  (`python3 -c 'import uuid; print(uuid.uuid4())'`) and keep it. A replaced
  machine gets a new UUID. Do not use the UUIDs of the example.
- `public_ipv4`, `overlay_ipv4`, `ssh_host_key` and `ssh_port`.
- Optional: `ssh_user` (defaults to `root`), `operator_cidrs` (overrides the cluster value), and
  `private_ipv4` together with `private_network`. Two hosts with the same
  `private_network` name use their private addresses for WireGuard.

The control node has no other field. A build machine also has:

- `cpus` and `memory_mb`: the CPU and memory budget of the builds.
- `slots`: the compiler slots, at most `cpus`. A large compiler job can need
  more memory than an ordinary module, so choose slots within the memory too.
- `data_gib`: the size of the Btrfs data filesystem, an image file mounted at
  `/var/lib/cuenca`.
- `max_workers`: the active build workers on the host, usually 1.
- `max_running_attempts`: 1 to 64 for a head, 0 for a worker.
- `attempt_head_worker_slots`: the compiler slots of the head's own worker,
  from 0 to `slots`. A worker has 0.
- Optional: `attempt_memory_mb`, the memory limit of one attempt. Without it,
  an attempt has the machine's budget.
- Optional: `min_free_bytes` (instead of the `execution` value) and
  `worker_input_cache`.

A head also has a `preparation` block with `max_preparations` (1 to 8 source
preparations at once). Each capture container has 4 CPUs and
8 GiB of memory, or the machine's `cpus` and `memory_mb` when they are smaller.
A head runs up to `max_running_attempts` attempts at once. Size each
attempt's memory and compiler slots so their combined budgets fit the head.

Below `min_free_bytes` the head refuses new attempts and preparations.
The host service still starts so that it can free space. Set the threshold
above the largest expected allocation during a build, including metadata
and logs. The installer requires a value below the cleanup target, the
smaller of 60 GiB and a quarter of `data_gib`.

Allow space for two workspaces if the next build can start during
publication. Otherwise it waits for cleanup. Reserve root filesystem space
for `/var/lib/cuenca-cache` outside the data image. Measure filesystem free
space directly. Directory totals can count shared Btrfs extents twice.

`worker_input_cache` keeps verified job inputs on a worker's data filesystem
between builds. A job then fetches only the inputs that are not in the cache.
The object has exactly three positive integers:

- `max_bytes`: the largest total size of the cached inputs.
- `max_entries`: the largest number of cached inputs.
- `min_free_bytes`: the free space that the cache keeps. The worker adds no
  input when the free space would go below this value.

`max_bytes` plus `min_free_bytes` must not be more than `data_gib`. Set the
cache's `min_free_bytes` above the host's `min_free_bytes`, so that the cache
leaves the space that workspaces need. Remove the object to disable the cache.

The host service keeps free space on the data filesystem without a setting
([operations](operations.md#cleanup-and-recovery)): its target is 60 GiB, at
most a quarter of the filesystem. `min_free_bytes` must be below that target.

### Project policy

`policy.json` defines project access and build settings. Keep credentials
out of this file. Configure these fields for each project.

- `repository`: `https://github.com/OWNER/REPO`, in GitHub's letter case. The
  cache scope of the project is `OWNER/REPO`, and it compares the case exactly.
- `package_dir` selects the Lake package relative to the Git checkout. Set
  it to `.` for a root package or `lean` for a package in the `lean/` subdirectory.
  The package must have a committed toolchain, manifest and Lake configuration.
  For a repository with several independent Lake packages, give each package
  a project name and a distinct `package_dir`. For example, `core` can select
  `.` and `examples` can select `packages/examples`. Keep the same repository
  spelling and cache flags. Each project has its own access and build limits.
- `prepare` selects `locked` for normal resolution or `post_update` for
  projects that need Lake update hooks. Both use the committed pins. The
  hooks must work offline and may edit dependency files only.
- `cache`: `revision_maps` publishes a standard Lake revision map for each
  built commit. `platform_independent` leaves the platform out of the map's
  key. The project's store in `cache-service.json` selects its bucket and
  whether the published cache is public.
- `build.frontend` selects the program that evaluates the final build.
  Omit it to use `default`, the Lake driver. Install the
  [toolchain bundle](../../lake/README.md) on every participating host.
  The policy checks the ID syntax. Each host checks the selected
  installation. Missing installations fail without fallback.
  A request keeps its selection
  from submission through all retries. A session keeps its selection from
  the time it opens.
- The other `build` fields bound an attempt. `deadline_seconds` (60 to 86400) is its
  deadline. `remote_workers` (0 to 64) is the number of workers that it asks
  for. `worker_slots` caps the slots that it takes on each worker; 0 uses the
  host's capacity. `runtime_logs` selects the attempts whose runtime logs the
  controller keeps: `failures`, `always` or `never`.

A request names only its project, commit, targets and build options. It cannot
change the frontend or these limits.

The `access` object lists the callers:

- `principals`: each static-token caller, with its `projects`, its `priority`
  (0 to 9; a higher value is placed first) and its `patches` permission. A
  principal with `patches` true can build patches and open build sessions with
  its token, for example an agent.
- `github_oidc` (optional): GitHub Actions workflows that submit with their
  OIDC token ([GitHub workload identity](#github-workload-identity)).
- `github_login` (optional): the GitHub users who log in
  ([GitHub login](github-login.md)).
- `observer` (optional): the projects that the observer and the dashboard
  show.

The names `cache-publisher` and `observer` are internal; no principal can take
them.

The [policy reference](../../examples/deployment/policy-reference.json) shows
every access block. It needs a GitHub App and the values of a CI repository, so
do not install it as it is.

#### GitHub workload identity

`github_oidc` lets a GitHub Actions workflow on GitHub.com submit with the OIDC
token of its run. The job stores no Cuenca secret. A workload identity cannot
build patches or open build sessions. The user's side is in
[CI](../users/ci.md#github-workload-identity).

```json
"github_oidc": {
  "audience": "https://cuenca.example.org",
  "projects": {
    "tauceti": {
      "principal": "ci",
      "repository": "TauCetiProject/TauCeti",
      "repository_id": "NUMERIC_REPOSITORY_ID",
      "repository_owner_id": "NUMERIC_OWNER_ID",
      "ref": "refs/heads/main",
      "workflow_ref": "TauCetiProject/TauCeti/.github/workflows/build.yml@refs/heads/main",
      "job_workflow_ref": "OWNER/WORKFLOWS/.github/workflows/cuenca.yml@FULL_COMMIT",
      "revision_mode": "caller_sha"
    }
  }
}
```

- `audience`: the audience that every accepted token must name, 1 to 512
  printable characters. The controller compares it exactly with the token's
  `aud` claim. Use a value of this cluster only, for example its API origin.
  Give it to the CI users: the client requests a token for it with
  `--audience`.
- `projects`: 1 or more projects, each with one workflow. One workflow
  identity can match only one project.
- `principal`: an existing principal that allows the project. It sets the
  priority of the requests.
- `repository`, `repository_id` and `repository_owner_id`: the repository of the
  calling workflow, as `OWNER/REPO`, and the numeric IDs of that repository and
  its owner.
- `ref`: the branch of the calling run, `refs/heads/NAME`.
- `workflow_ref`: the calling workflow,
  `OWNER/REPO/.github/workflows/FILE@REF`, in the repository of `repository`
  and on the branch of `ref`.
- `job_workflow_ref`: the reusable workflow that runs the client, pinned to a
  full commit. A change to the reusable workflow needs a new pin here.
- `revision_mode`: `caller_sha` or `requested_commit`.

With `caller_sha`, the controller accepts only `push` events on the configured
branch, from the exact calling workflow and the pinned reusable workflow. The
calling repository must be the project repository. Each request builds the
commit that GitHub signed in the token (`$GITHUB_SHA`).

With `requested_commit`, the calling repository can be another repository, for
example one CI repository that builds pinned revisions of the project. The
controller accepts `push` and `workflow_dispatch` events on the configured
branch, and the caller names any full commit of the project repository. The
source repository is always the repository of the project. The request records
the signed caller commit and the requested commit.

GitHub does not sign the requested commit. Anyone who can push to the calling
branch or start the calling workflow can then build any commit of the project
repository and publish its outputs in the project cache. This includes a pull
request head that GitHub serves from that repository. Protect the branch and its
workflow files, and limit who can run workflows.

### Request controller limits

`controller.json` holds only the limits of the request controller. It has
exactly these fields:

- `reserve_bytes` (required; example 2147483648, 2 GiB): the free space of the
  state volume below which the controller refuses a new request. Below the sum
  of this value and 1 GiB, the controller also copies no runtime logs. No other
  write checks the value. It must be below the free-space target of the volume:
  60 GiB, at most a quarter of the volume. Below the target the controller
  removes runtime logs
  ([control node](operations.md#control-node)).
- `request_retention_seconds` (example 7 days, at least 3600): how long the
  controller keeps an ended request.
- `cache_publication_wait_seconds` (at most 86400): how long a completed build
  holds the next build of its project for publication.
- `max_unpublished_attempts`: the attempts that can hold unpublished outputs at
  once.

These values are fixed: a request has at most 2 attempts and 3 source
preparations, the controller takes at most 1000 requests that have not ended,
and each source preparation has a deadline of 30 minutes.

[Operations](operations.md#capacity) explains the publication limits.

`apply` writes the controller's configuration from the policy, these limits,
the inventory and the release. It creates a token for each principal in
`credentials/principal-NAME` of the state directory.

### Native Lake cache profiles

`native-cache-profiles/` has one directory for each project of the policy,
with the project's name. Each directory holds `profile.json` and the Lake reader
configuration `config.toml`:

- `config` and `config_sha256`: the reader configuration and its SHA-256.
  After you change `config.toml`, set the new value from
  `shasum -a 256 native-cache-profiles/PROJECT/config.toml`.
- `scope`: the project's `OWNER/REPO`.
- `mappings`: pinned files under `<toolchain key>/`. Only the selected
  toolchain's maps enter its installed profile. An empty list starts cold.
- `mathlib_cache_directory` (optional): `/state/artifact-cache/mathlib-PROJECT`,
  with the project's name. Directories of two projects must not contain each
  other. The installer appends the cache key to isolate toolchains.

The reader configuration has a service with the name `cuenca`, which names the
cache service's read gateway on the control node, for example
`http://10.79.0.10:8096/artifacts`. A private reader endpoint
must be an RFC 1918 address with an explicit port.

### Cache service

`cache-service.json` configures the cache service (`go/cmd/cuenca-cache`). It
holds no secret. The service publishes accepted artifacts and maps, serves the
private read gateway and answers client cache exports.

- `listen`: the control node's overlay address and the port that the profiles
  name. `allow_cidr` must contain every overlay address. The ports 8095, 8097,
  8098 and 8101 are for the loopback listeners of the control node: the
  controller's private and public APIs, the dashboard's default, and the
  export API of the cache service. The installer refuses them on any address,
  also with leading zeros (`08098` is 8098).
- `stores` lists the named S3 destinations. Each store requires `endpoint`,
  `bucket` and `credentials_file`. Use an HTTPS endpoint without a path.
  The optional `region` selects the signing region for this store, including
  presigned uploads and downloads. It defaults to `auto`. Set `public` to
  `true` for immutable artifact headers and revision map revalidation.
  The operator exposes public buckets through their public domains.
- `projects`: one entry for each project of the policy, with the same names.
  Its required `store` selects one named store. `scope` is the project's
  `OWNER/REPO`; artifact keys are `artifacts/SCOPE/HASH.art`. `revision_maps`
  and `platform_independent` have the same meaning as in the policy.
- `build_records_store`: a named store with `public` false. Build records go
  only to that store, independently of the projects' destinations.

For example, an AWS S3 bucket in London uses this entry under `stores`.

```json
{
  "private": {
    "endpoint": "https://s3.eu-west-2.amazonaws.com",
    "region": "eu-west-2",
    "bucket": "example-cuenca-builds",
    "credentials_file": "/config/credentials.json"
  }
}
```

Set the region explicitly even when the endpoint contains it. The service
uses the configured access key and secret key. The hosts need network
access to the endpoint to upload artifacts with presigned URLs.

Each project publishes to one store. For a monorepo, use the same store,
`OWNER/REPO` scope and revision settings for every package. Give each
project a separate native profile with that scope and its own Mathlib cache
directory. The installer checks the scope against the repository and the
revision settings against the policy. A project with one package needs no extra
configuration.

Only share a repository cache among mutually trusted publishers. The last
publication for an input replaces its row in the repository map, even when
a different package published the earlier row. Project grants restrict
builds and exports. They cannot isolate what Lake restores from that
shared map. Use separate repositories for independent trust domains.

Hosts accept upload grants only for the
configured endpoint/bucket pairs. Client cache exports use the selected
project store's endpoint; users pass that origin to `--cache-origin`.
Changing a project's destination requires the
[store cutover procedure](operations.md#change-a-projects-cache-store).

During a publishing build, the cache service can upload finished archives
from [worker outboxes](operations.md#pending-uploads) before compilation ends.

### Observer

`observer.json` has the private address on which the observer listens on the
control node (`listen`, the example is `127.0.0.1:8099`) and the projects that
the dashboard shows (`projects`). The ports 8095, 8097, 8098 and 8101 are for
other listeners of the control node, as for the cache service. The projects
must be projects of the policy's
`observer`. Without `observer.json`, the cluster has no observer.

### Client API host name

`intake.json` has one field, `hostname`: the public host name of the client
API (`API_HOSTNAME`). The Cloudflare connector forwards it
([Cloudflare Tunnel](#publish-the-client-api-with-cloudflare-tunnel)). Without
`intake.json`, the cluster has no connector.

### Secrets

`secrets.json` lists the names of the secrets that the cluster needs. It holds
no value:

```json
{"version": 1, "secrets": ["bucket-credentials.json", "observer-token", "tunnel-credentials.json"]}
```

The cluster needs these secrets:

- Each store's `credentials_file`: a JSON key pair with `access_key` and
  `secret_key`. `/config/credentials.json` uses the secret
  `bucket-credentials.json`; `/config/NAME` uses the secret `NAME` directly.
  These must be direct files below `/config`, with names that do not collide
  with the service configuration, the identity, the trust file or the profile
  catalog.
  Several stores can share one file if its credential permits all their buckets.
  List every distinct credential secret in `secrets.json`.
- `tunnel-credentials.json`: the credentials of the Cloudflare tunnel. A
  cluster with `intake.json` needs it.
- `github-client-secret`: the GitHub App client secret. A policy with a GitHub
  browser login needs it.
- `observer-token`: the bearer token of the observer and the dashboard. A
  cluster with `observer.json` needs it.

The list can also name secrets that other tools use, for example the provider
token. `check --offline` refuses a list that does not name a secret that the
other files need.

Keep each secret private and outside the deployment repository. Give each
secret to the command in its environment or in a private directory. The tools
read each secret from one of two sources:

- The environment. The variable of a secret is `CUENCA_SECRET_` and the name of
  the secret in upper case, with `_` for each character that is not a letter or
  a digit. For example, the variable of `bucket-credentials.json` is
  `CUENCA_SECRET_BUCKET_CREDENTIALS_JSON`.
- The secrets directory. A command reads its path from `--secrets` or
  `$CUENCA_SECRETS`. Each secret is a file with the name of the secret.

A command reads the variables when it starts and removes them from its
environment, so no child process, for example `ssh`, gets them. When the
environment has a secret variable, the command refuses a variable that names
no secret of `secrets.json`, an empty variable, and two names of
`secrets.json` that have the same variable. `check` also refuses those two
names, and a secret that is in the environment and in the secrets directory.
A command that needs a secret that no source has fails with the name of the
secret. No command prints a secret.

To use a directory, make it with mode 0700. Each file has mode 0600. The tools
refuse a directory or a file that the group or others can read:

```sh
install -d -m 700 ~/cuenca-secrets ~/cuenca-secrets/production
cd ~/cuenca-secrets/production
umask 077
cat > bucket-credentials.json <<'EOF'
{"access_key": "REPLACE_WITH_ACCESS_KEY_ID", "secret_key": "REPLACE_WITH_SECRET_ACCESS_KEY"}
EOF
python3 -I -c 'import secrets; print(secrets.token_hex(32))' > observer-token
```

Edit `bucket-credentials.json` and put in a key pair that can read and write
its configured stores. See [bucket permissions](#topology) for revision maps.
Create any separately named store credentials in the
same format and with the same permissions. Write `tunnel-credentials.json` in the
[next steps](#publish-the-client-api-with-cloudflare-tunnel).

To use the environment, run each command through a program that sets the
variables, for example the command of a secrets manager. Replace
`SECRETS_COMMAND` with that program:

```sh
SECRETS_COMMAND cuenca cluster --deployment production apply "$RELEASE"
```

The program sets, for example, `CUENCA_SECRET_BUCKET_CREDENTIALS_JSON` to the
JSON key pair and `CUENCA_SECRET_OBSERVER_TOKEN` to the observer token. Do not
write a secret on the command line: other users of the machine can see it.

## Publish the client API with Cloudflare Tunnel

Skip this section if you use another outbound connector. In that case,
omit `intake.json` and skip `services intake-tunnel` below.

The connector on the control node makes outbound connections to Cloudflare.
Cloudflare sends the requests for `API_HOSTNAME` through them. The connector
forwards only the paths `/v1/repo-builds`, `/v1/sessions` and `/v1/auth` to
`http://127.0.0.1:8097` and answers 404 for other paths. The installer creates
no tunnel and no DNS record.

1. Create a named tunnel in your Cloudflare account. Store its credentials as
   the secret `tunnel-credentials.json`: a file of the secrets directory with
   mode 0600, or its variable. The secret contains exactly these fields:

   ```json
   {"AccountTag": "CLOUDFLARE_ACCOUNT_ID", "TunnelID": "TUNNEL_UUID", "TunnelSecret": "BASE64_32_BYTE_SECRET"}
   ```

2. In your DNS zone, create a proxied CNAME record from `API_HOSTNAME` to
   `TUNNEL_UUID.cfargotunnel.com`. Write `API_HOSTNAME` into `intake.json`.
3. Download the pinned connector and verify it:

   ```sh
   mkdir -p ~/cuenca-releases
   cd ~/cuenca-releases
   curl -fsSLo cloudflared-linux-amd64 \
     https://github.com/cloudflare/cloudflared/releases/download/2026.11.2/cloudflared-linux-amd64
   echo "56f13335143ec0e22772963290683a84a04114a35ec64cbc794a4d39ff9bb8cf  cloudflared-linux-amd64" | shasum -a 256 -c
   ```

   For a release of the architecture arm64, use `cloudflared-linux-arm64`. Its
   SHA-256 is
   `04a7b7f08bce85d56b26ffe1fdbfbb21a074495a363d16f0783c40e25b5c5281`. The
   command takes the architecture from the deployed release.

After you [check and apply](#check-and-apply) the configuration,
[install the control services](#install-the-control-services). The tunnel
installer checks the binary size and SHA-256 again. Look for
`connector_ready` in its receipt.

## Check and apply

Make sure that no placeholder remains. This command must print nothing:

```sh
cd ~/cuenca-deployment
grep -rn REPLACE_WITH_ production
```

Commit the cluster directory. `apply` refuses a cluster directory with
uncommitted changes, or one outside a Git work tree:

```sh
git add -A
git commit -m "Install production"
```

Check the files without contacting a host, then check the hosts, then install:

```sh
export CUENCA_SSH_IDENTITY=~/.ssh/cuenca
export CUENCA_SECRETS=~/cuenca-secrets/production
RELEASE=$(cuenca cluster --deployment production release)
cuenca cluster --deployment production check --offline --release "$RELEASE"
cuenca cluster --deployment production check --release "$RELEASE"
cuenca cluster --deployment production apply "$RELEASE"
cuenca cluster --deployment production status
```

`CUENCA_SSH_IDENTITY` (or `--identity`) selects the SSH key. `check` changes
nothing. Every managed host runs the prerequisite checks and reports its
disk (`disk`) and whether its preparation record matches its installation
identity (`prepared`).

`check --offline` contacts no host and needs no secret. It checks that each
file of the cluster directory states every setting, and that no setting has a
zero or empty value for which the control node has a default. It checks the
inventory, the references between the files, the profiles against the release,
the release pin, and that `secrets.json` names every secret that the other
files need. With a secrets directory or a secret variable, it also checks that
every secret of `secrets.json` is in one source, and that each secret file is
private. The CI workflow runs `check --offline`. The control node checks the
value ranges of the policy and the controller limits when `apply` installs
them.

The online check and `apply` test the operator's signing capability and
the readiness of the managed hosts. They check the SSH session against
the new firewall, the control volume against the controller reserve and
the image store on heads with a running Docker daemon. During growth,
`apply` skips these checks on existing worker-only hosts. Peer updates
can proceed while the state volume is below the request intake reserve.

`apply` reads every input from the cluster directory. It first checks that the
directory is committed, that the release directory is the pinned one and that
the inputs are valid. Each file that `apply` reads must be in the commit with
the same content, also a file that `.gitignore` names. Then it runs these
steps:

1. It installs the prerequisites on each new host: packages, and Docker on a
   build machine. It first checks the OS, the architecture, the capacity, the
   free disk and the installation identity.
2. Each head downloads and loads the runtime image into Docker. Each host makes
   its WireGuard key and the identity of each of its services: an ML-DSA-87
   key and a certificate ([service identities](operations.md#service-identities)).
   The private keys stay on the host. `apply` records the certificates.
3. It makes the tokens of the policy principals, and writes the trust file of
   each service from the recorded certificates.
4. Before any machine changes, each machine checks the staged profile
   catalog against its installed one, as its installer does. Then `apply`
   installs the workers, then the heads, then the control node. On each
   build machine the build user installs the software of the release in its
   software folder ([software](#software)). Before the first host installs, a
   full `apply` stops the controller; the control installation starts it again.
   The control installer checks everything before it stops a service. If the new
   cache binary refuses the installed configuration, the installer leaves the
   cache service stopped and disabled. Run `services cache` to write its current
   configuration and start it.
5. It checks that the controller answers and reaches every build machine.

`apply` records the commit, the cluster directory's path in the repository,
the release and a digest of the service inputs in `deployed.json` of the state
directory. Before it writes the record, `apply` reads the commit and the
inputs again, and fails when they changed during the installation. Run `apply`
again after such a failure. `--allow-dirty` installs a directory with
uncommitted changes, or one outside a Git work tree, for example for a test
cluster; `deployed.json` then marks the commit as dirty.

`status` prints the deployed commit, and tells when the service inputs of the
cluster directory differ from the installed ones. It prints the free space of
each build machine and the time of the cache service's last report. For the
control node, it prints the state volume, its last complete cleanup, its
cleanup tasks that skip, and the root filesystem. It warns about each service
certificate that has less than one year left.
[Operations](operations.md#apply-modes) describes when `apply` needs `--full`.

The first `apply` reports the cache service as pending. The next step
initializes it.

## Install the control services

Run these commands from the operator machine. Omit `services intake-tunnel`
if you use another connector. On arm64, change the binary name to
`cloudflared-linux-arm64`. Omit `services observer` if you have no observer.

```sh
cd ~/cuenca-deployment
cuenca cluster --deployment production services cache
cuenca cluster --deployment production services intake-tunnel --binary ~/cuenca-releases/cloudflared-linux-amd64
cuenca cluster --deployment production services observer
cuenca cluster --deployment production services list
```

1. The cache service needs its identity and the certificates from `apply`, and
   the settings of `cache-service.json`. With the store secrets, the command sends
   the credentials selected by the stores; the first installation needs
   them. Shared files are sent once. Before the service starts, the command
   checks that every new or changed build machine answers on its host API. A
   later `apply` reconciles the service. When a source has the store
   secrets, it sends them; otherwise it keeps the installed files.
2. The Cloudflare connector forwards the client API. It needs `intake.json`,
   `tunnel-credentials.json` and the
   [verified binary](#publish-the-client-api-with-cloudflare-tunnel).
3. The observer needs `observer.json`, `observer-token`, and its identity and
   the certificates of the machines from `apply`. A later `apply` installs it
   again with the current machines, from the cluster directory and the secrets.
   In a cluster with `observer.json` or an installed observer, `apply`, `remove`
   and `owner activate` therefore need `observer-token`. They check it before
   they change a host.

Each command writes a receipt without secrets to `services/NAME.json` in the
state directory; `--receipt FILE` also writes a copy. The secrets travel only
on SSH standard input, never on a command line or in a receipt.
`services cache`, `services intake-tunnel` and `services observer` refuse a
cluster directory with uncommitted changes, and one whose service inputs or
inventory differ from the installed ones: run `apply` first. `observer.json`
and `intake.json` are service inputs, so a change of them needs `apply --full`
before the services command.

## Dashboard

Follow the [dashboard deployment guide](https://github.com/mathlib-initiative/cuenca-dashboard/blob/main/docs/deployment.md)
to install it on the control node. Set `observer_url` to the observer origin
(for example, `http://127.0.0.1:8099`) and give it the content of `observer-token`.
Publish the dashboard through an outbound connector of its own, for example a second
Cloudflare Tunnel. The client API connector does not route the dashboard. Keep
the dashboard's settings without secrets in the deployment repository, beside
the cluster directory's files, for example in `production/dashboard/`.

The dashboard defaults to `127.0.0.1:8098`. Use a separate port for the
observer, such as 8099. Ports 8095, 8097 and 8101 serve the private
controller API, public controller API and cache export API respectively.

## Check the installation

Install the user client ([getting started](../users/getting-started.md)).
Submit a build with the `ci` principal's token from the state directory:

```sh
API=https://API_HOSTNAME
TOKEN=~/.local/state/cuenca/cuenca/credentials/principal-ci
cuenca-client --url "$API" --token-file "$TOKEN" submit PROJECT COMMIT --request-id acceptance-1
cuenca-client --url "$API" --token-file "$TOKEN" wait acceptance-1
cuenca-client --url "$API" --token-file "$TOKEN" collect acceptance-1 --output acceptance-1
```

`COMMIT` is a full commit of the project's repository. `wait` returns when the
build ends and its cache publication settles. Confirm the result and the cache
publication. Then submit the same commit with a new request ID, and confirm
that the second build uses the published artifacts. Check at least one worker
that reaches its peers over public addresses.
`deploy/tests/cloud_acceptance.py` runs a list of such builds with the client
and keeps the collected results. The tools bundle does not contain it; run it
from a source checkout of the release commit.

These diagnostic records show where the time before a build goes:

- The controller record has `preparations`: the machine, the start and the end
  of each source preparation, and `reused` when a verified capture of the same
  commit supplied the source.
- The preparation diagnostic (the request's log before an attempt) has the
  capture phases of the host's preparation job.
- The attempt's `result.json` has `preparation`
  ([service contracts](../../go/docs/HOST-API.md#attempt-and-result)).
  The build log has the same values in the lines `cuenca: head workspace
  prepared` and `cuenca: head dependencies prepared`. The step `git_fetch`
  counts the Git bases that the head's mirrors did not hold yet.

## Give users access

Users can [build the client from source](../users/getting-started.md#install-the-client)
or install it from a [client release](releases.md#user-client). Give users
these values:

- For a binary installation, the URL and SHA-256 of the client manifest
  ([getting started](../users/getting-started.md#install-the-client)).
- The API origin, `https://API_HOSTNAME`. Users must set `CUENCA_URL` or
  pass `--url` to select it before they log in or submit requests.
- The cache origin for `collect --cache`: the `endpoint` of the project's
  selected store in `cache-service.json`.
- Their credentials: a GitHub login, a principal token, or the audience of
  [GitHub workload identity](#github-workload-identity).

## Software

The build user (UID 10001) owns the software of a build machine in
`/opt/cuenca/software`: the runtime and the toolchains. Root makes the folder
once, and never reads, runs or removes a file in it. The folder holds:

- `pin.json`: the update pin to install. A pin is
  `{id, runtime: {url, sha256, bytes}, toolchain_set}`: the root filesystem
  archive of the runtime and the toolchain set. `id` is the SHA-256 of the
  other fields. The pin holds no secret.
- `current`: a link to `selections/<name>`, the installed software.
- `selections/<name>`: one installed pin. `installed.json` is the pin,
  `toolchains.json` the host toolchain table, and `runtime` a link to its
  runtime. One replacement of `current` changes all three together.
- `runtimes/<sha256>` and `toolchains/<sha256>`: the unpacked archives.

Each `apply` runs `software.py` of the deployment
as the build user, in a unit with the sandbox of the host service, and the
build user installs the pin in place. It downloads each archive that the folder
does not hold yet, checks its SHA-256 and size, and unpacks it. It runs the
host service of the runtime once with `--help`, and checks the runtime with
each toolchain in the offline sandbox; a head also checks its Lake sandbox.
Only then does the build user write a new selection and move `current` to
it, and remove what that selection does not name. A failed step keeps the
installed software, and `apply` starts the host service with it again. The
owner's `cuenca worker install --full` first lets the build user empty the folder.

The units name no release. The host unit runs `launch.py` of the runtime in
use; the build user, not root, follows the `current` link, and `launch.py`
runs the programs by their paths below the runtime. Only the host unit can
write the folder; an attempt unit sees it read-only. Root runs only
`precheck.py` of the deployment before a unit starts. A full `apply` stops the
controller before the first host installs, so that it sends no old pin, and
the control installation starts the new controller.

The controller holds the pin of the deployed release. When a machine reports
another pin in `/v1/info`, the controller sends it the pin
(`PUT /v1/update`) and gives it no new work. The host service keeps the pin
in memory. When it has no work and has run for 10 minutes, it writes
`pin.json` and ends. At its next start, the build user installs the pin as
above, and runs the new runtime's `launch.py`. After a failed step, `pin.json`
names the installed software again; the host service runs it and tries the pin
again after another 10 minutes. The archives come from the public
bucket of the release (`--archive-bucket` in
[releases](releases.md#publish)).

The cache key is `<Lake toolchain key>_<arch>`. Lake replaces `/` with `--`
and `:` with `---` in the pin. Cache keys contain 1–300 ASCII letters, digits,
dots, underscores or hyphens; `.` and `..` are invalid.

The installed catalog is `/etc/cuenca/native-lake-cache/<cache key>/<project>`.
Each key has a separate content store, worker input cache and outbox. Public
projects publish their configured toolchains directly to the public bucket.

## Next steps

- Give CI the `ci` token as a private secret, or configure
  [GitHub workload identity](#github-workload-identity) in the policy.
- Let people log in with GitHub ([GitHub login](github-login.md)).
- Add owner-managed workers ([workers](workers.md#owner-managed-workers)).
- Configure the [public cache bucket](../../deploy/integrations/cloudflare/releases/README.md#public-native-lake-cache)
  for public projects.
- Back up the operator state and the control node
  ([operations](operations.md#backups)).
