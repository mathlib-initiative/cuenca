# Self-host a first cluster

Build [Lean CLI](https://github.com/leanprover/lean4-cli) from a public
commit. Collect its cache and use it in a fresh checkout.
The control node accepts requests and manages publication. The head
prepares sources and runs Lake and the compiler. You can add a worker
and a dashboard after this first build.

## What you need

- An operator machine with Bash, Python 3.12 or later, Git, SSH, curl,
  jq, OpenSSL 3.5 or later with ML-DSA-87 support and Lean
  `v4.37.0-rc2`. The download commands below use Linux x86-64. Run them as
  the same user throughout. Set your Git identity.
- Two [dedicated hosts](../docs/operators/install.md#prepare-the-hosts)
  with Debian 13 x86-64. Use one SSH key and either root or an account
  with passwordless sudo. Record each
  host's Ed25519 public key through a trusted channel.
- A private bucket for build records and cache data. Use an HTTPS [storage
  endpoint](../docs/operators/install.md#topology) that accepts path-style
  requests. Give the cluster read and write access to
  this bucket only. On AWS S3, also grant `s3:ListBucket` on this bucket
  so the publisher can detect missing revision maps. The operator, both hosts
  and the build runtime must trust its TLS certificate.
  For an isolated test, see [temporary object storage](test-bucket.md).

| Host | Example size | Disk requirement |
| --- | --- | --- |
| Control | 2 CPUs, 4 GiB RAM | 20 GiB free on `/var/lib`. Use a state volume or the test option below. |
| Head | 8 CPUs, 16 GiB RAM | At least 96 GiB free on the filesystem of `/var/lib`. |

For the SSH commands below, use `~/.ssh/cuenca` as the operator key or
substitute your key path. Run host setup commands as root. See
[host preparation](../docs/operators/install.md#prepare-the-hosts).

The head reserves 64 GiB for its data image. The installer needs
another 32 GiB free. For a disposable test, run these commands on
the **control node** to keep state on its root disk. Deleting the node
then deletes its state.

```sh
mkdir -p /etc/cuenca-control
touch /etc/cuenca-control/state-on-root-disk
```

Allow TCP port 22 from the operator's source address and UDP
port 51820 between the hosts. Allow outbound connections. The installer
writes a [host firewall](../docs/operators/install.md#prepare-the-hosts).
Use the operator's address as the hosts see it, including any NAT or VPN.
If that address changes, update both firewall layers before closing
your recovery connection.

## Prepare the software

Choose a prebuilt release or build one from source. The operator installs
the tools and client. Each build machine downloads the runtime and the
Lean bundle from the URLs pinned in your deployment. Use the same Lean
release on the operator machine to verify the published cache with Lake.

### Use a prebuilt release

Start a fresh Bash shell. Choose a publisher you trust. Development releases
can change. Save the versioned cluster manifest and SHA-256 together. If the
publisher supplies a development download index, set `INDEX_URL` to its HTTPS
JSON URL (usually `https://HOST/latest.json`). Use a single copy of the index
so every download refers to the same release.

```bash
set -euo pipefail
mkdir -p ~/bin
mkdir ~/first-release
cd ~/first-release
curl -fsSL --proto '=https' "${INDEX_URL:?Set INDEX_URL to the download index}" -o index.json
get() {
  local file=$1 descriptor=$2
  curl -fsSL --proto '=https' "$(jq -er .url <<<"$descriptor")" -o "$file"
  echo "$(jq -er .sha256 <<<"$descriptor")  $file" | sha256sum -c -
}
get manifest.json "$(jq .cluster index.json)"
get release.json "$(jq .deployment index.json)"
get toolchains.json "$(jq .example_toolchains index.json)"
get guide.tar.gz "$(jq .guide index.json)"
get client.json "$(jq .client index.json)"
get cuenca-client "$(jq '.artifacts["linux-x86_64"]' client.json)"
get install.py "$(jq .artifacts.installer manifest.json)"
install -m 0755 cuenca-client ~/bin/cuenca-client
python3 -I install.py --prefix "$HOME/cuenca-tools" \
  --manifest "$(jq -er .cluster.url index.json)" \
  --sha256 "$(jq -er .cluster.sha256 index.json)"
tar -xzf guide.tar.gz
export PATH="$HOME/cuenca-tools/current/bin:$HOME/bin:$PATH"
cd cuenca-guide
```

If you have only a manifest, [install the tools](../docs/operators/install.md#install-the-tools)
and [client](../docs/users/getting-started.md#install-the-client) separately.
Start in the installed tools directory (the parent of `examples/`) or
in your Cuenca checkout.

### Build from source

On a separate Linux x86-64 builder, use a clean Cuenca checkout.
Set `CUENCA_COMMIT=$(git rev-parse HEAD)` at its root.

1. [Package the Lake driver](../lake/README.md#package-a-pin) for the
   [example Lean release](lean-library/lean-toolchain). Record the upstream
   commit, archive size and SHA-256.
2. [Build and test the runtime and control archive](../docs/operators/releases.md#runtime-and-control-archive)
   and [build the tools](../docs/operators/releases.md#tools-bundle).
3. [Publish the release](../docs/operators/releases.md#publish) to a separate
   bucket with an HTTPS origin. Upload the Lean bundle at a fixed URL.
   Keep upload credentials off the cluster.
4. [Build and publish the user client](../docs/operators/releases.md#user-client).
   Send both manifest receipts and the Lean archive details to the operator.
5. On the operator machine, [install from the two receipts](../docs/operators/releases.md#install-from-the-two-receipts).
   Continue in the installed tools directory.

## Configure the hosts and project

Check that `cuenca` and `cuenca-client` are on your PATH. Start in the
extracted guide, installed tools directory or Cuenca checkout. Keep the
deployment repository private.

```sh
mkdir ~/my-deployment
cp -R examples/first-cluster ~/my-deployment/first
cd ~/my-deployment
git init
```

If you downloaded the index, use the two pin files that came with it.

```sh
cp ~/first-release/release.json ~/first-release/toolchains.json first/
```

Otherwise, fill in [release.json](first-cluster/release.json) with the
manifest URL and SHA-256. In [toolchains.json](first-cluster/toolchains.json),
supply the archive URL, SHA-256, upstream Lean commit and byte count.

The template uses the project ID `parity`. To build the public Lean CLI
commit, change the project ID, profile directory and repository together.

```sh
python3 - <<'PY'
from pathlib import Path
root = Path("first")
for name in ("policy.json", "cache-service.json", "native-cache-profiles/parity/profile.json"):
    path = root / name
    text = path.read_text().replace("REPLACE_WITH_OWNER/REPLACE_WITH_REPO", "leanprover/lean4-cli")
    path.write_text(text.replace("parity", "cli"))
profiles = root / "native-cache-profiles"
(profiles / "parity").rename(profiles / "cli")
PY
```

Alternatively, [push the Parity example](lean-library/README.md#build-on-a-cluster).
Skip the conversion above. Set the owner and repository in all three
files. Use `parity` and your own checkout in the build commands below.

Edit the remaining settings.

- In [cluster.json](first-cluster/cluster.json), enter the SSH source CIDR
  of the operator, both reachable IPv4 addresses and the verified SSH host
  keys. For a sudo account, add `"ssh_user": "admin"` to each applicable
  node, using the actual account name. Generate a [distinct UUID](../docs/operators/install.md#inventory)
  for each host. Keep each UUID for the life of that installation.
- In [cache-service.json](first-cluster/cache-service.json), set the private
  bucket name and its HTTPS endpoint. Omit the bucket and path from the URL.
  For AWS S3, set `stores.private.region` to the bucket's region, for example
  `eu-west-2` for `https://s3.eu-west-2.amazonaws.com`. For Cloudflare R2
  or the temporary test store, omit `region` to use `auto`.
- Create [bucket-credentials.json](../docs/operators/install.md#secrets)
  in `~/cuenca-secrets/first`. Set mode 0700 on the directory and 0600
  on the file. Keep it outside Git.

```sh
grep -rn REPLACE_WITH_ first || test "$?" -eq 1
```

Resolve any matches before you continue.

## Install and verify

Commit the configuration. Set the paths for the SSH identity and secrets
in the shell that runs the operator commands. SSH runs in batch mode.
If your key has a passphrase, load it first with `ssh-add ~/.ssh/cuenca`.

```sh
cd ~/my-deployment
git add first
git commit -m "Configure first cluster"
export CUENCA_SSH_IDENTITY=~/.ssh/cuenca
export CUENCA_SECRETS=~/cuenca-secrets/first
RELEASE=$(cuenca cluster --deployment first release)
cuenca cluster --deployment first check --offline --release "$RELEASE"
cuenca cluster --deployment first check --release "$RELEASE"
```

The first check validates the files. The second contacts the hosts.
Check the reported disk space and your SSH source address before you
[apply the configuration](../docs/operators/install.md#check-and-apply).
The installer changes firewall rules.

```sh
cuenca cluster --deployment first apply "$RELEASE"
cuenca cluster --deployment first services cache
cuenca cluster --deployment first status
```

## Build a public commit

In a separate terminal on the operator machine, use the login and port
from the inventory. Verify the control node's SSH host key and keep this
connection open. The tunnel exposes the client API only on loopback.

```sh
inventory=~/my-deployment/first/cluster.json
control=$(jq -er '.nodes.control | (.ssh_user // "root") + "@" + .public_ipv4' "$inventory")
port=$(jq -er '.nodes.control.ssh_port' "$inventory")
ssh -N -o ExitOnForwardFailure=yes -p "$port" -i ~/.ssh/cuenca \
  -L 127.0.0.1:18097:127.0.0.1:8097 "$control"
```

In the original shell, check out the same commit that the head will build.
Keep this checkout clean until you restore the cache.

```sh
git clone https://github.com/leanprover/lean4-cli.git ~/first-library
cd ~/first-library
git checkout --detach ede83ee5d3be8ccd213d851768a67f53536c52b1
cat lean-toolchain
```

The output must be `leanprover/lean4:v4.37.0-rc2`. Check that
`lake --version` reports this release. The client uses the `ci` token
that the installer generated for commit builds. `--follow` streams the build
log and waits for cache publication.

```sh
TOKEN=~/.local/state/cuenca/first/credentials/principal-ci
CACHE_ORIGIN=$(jq -er .stores.private.endpoint ~/my-deployment/first/cache-service.json)
client() {
  cuenca-client --url http://127.0.0.1:18097 --token-file "$TOKEN" \
    --cache-origin "$CACHE_ORIGIN" "$@"
}
client submit cli "$(git rev-parse HEAD)" --follow
```

Replace `REQUEST_ID` with the ID from the first line. Use a new output
directory for every collection.

```sh
client collect REQUEST_ID --output build-result --cache
```

## Verify the cache with Lake

Start with an empty cache and a checkout without a `.lake` directory.
These commands [install the collected artifacts](../docs/users/client.md#collecting-results-and-caches)
and load their output map.

```sh
LAKE_CACHE_DIR="$(mktemp -d)"
export LAKE_CACHE_DIR
export LAKE_ARTIFACT_CACHE=true
export LAKE_RESTORE_ARTIFACTS=true
mkdir -p "$LAKE_CACHE_DIR/artifacts"
cp -R build-result/cache/artifacts/. "$LAKE_CACHE_DIR/artifacts/"
lake cache add build-result/cache/outputs.jsonl
lake build --no-build
```

For the Lean CLI commit above, Lake unpacks three modules. A zero exit
status confirms that the build needs no compilation.

## Next steps

[Add a worker, build Batteries and open the dashboard](distributed-build.md).
The example shows how to select a library when the project also builds
an executable by default.

For a disposable test, wait for builds and publication to finish. Close
the tunnels. Remove the test machines, disks, firewall rules and SSH keys
through your provider. Delete the dedicated bucket and revoke its keys.
Keep the deployment settings and operator state private.
