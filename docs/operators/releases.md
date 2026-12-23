# Build and publish a release

A release pins the Cuenca commit. The cluster pins its Lean archives
separately in `toolchains.json`. The dashboard archive is optional. You can
update it separately while the observer API stays compatible.

## Release files

To host your own release, build the archives below from a clean source
checkout. Set `CUENCA_COMMIT=$(git rev-parse HEAD)` at the repository root.
Use your own storage and HTTPS origin. The [publishers](#publish) write
the manifest URLs and SHA-256 values to
[receipts for the operator](#install-from-the-two-receipts).

Keep the release scripts in this repository independent of any cluster.
Record your manifest URL and SHA-256 in your private deployment repository.
If you distribute a client installer, give users the [client manifest](#user-client)
and the [API origin](../users/getting-started.md#choose-the-cluster)
separately. One client binary can connect to several clusters.

The manifest names these artifacts, each with its URL, SHA-256 and size:

- `runtime`: the Docker image archive of the runtime. A head loads it.
- `rootfs`: the root filesystem archive of the runtime. Every build machine
  unpacks it.
- `control`: the control archive of the control node.
- `tools`: the tools bundle with the host installer and the `cuenca cluster`
  and `cuenca worker` commands.
- `installer`: `release/install.py`, which installs the tools bundle.
- `dashboard` (optional).

The manifest's `runtime` field is the public runtime record, with the
`archive_url` and `rootfs_url` of the two runtime archives. The user client has
a separate manifest. An installation needs only the public artifacts and the
operator's deployment repository. Pin a version and the manifest's SHA-256; do
not select a moving version for an unattended installation. A cluster directory
pins its release in `release.json` ([pin the
release](install.md#pin-the-release)).

Published runtime records contain no `toolchains` or `toolchain_set`. The installer
loads these from the deployment's `toolchains.json`. The installed `deployed.json`,
host configuration and owner invitations retain the combined record. An invitation
pins the tools manifest and the deployment's toolchains separately.

A change to the programs that root runs on a worker requires a new installation
of each owner-managed worker
([release changes](workers.md#release-changes-and-removal)).

## Toolchain archives

Build each pin on a native Linux builder for the target architecture.
Start from the verified official Lean release. Follow the [bundle
instructions](../../lake/README.md#package-a-pin) from the Cuenca revision
you plan to deploy. Use the upstream Lean commit for `source_commit`.
Record the Cuenca revision with the build receipt. The archive contains
Lean and Lake, with Cuenca's driver under `lean/default/`. Rebuild
it whenever the driver, adapters or linked dependencies change.

Upload the tested archive to an immutable HTTPS URL. Record its URL,
SHA-256, byte count and source commit under the pin and architecture in
`toolchains.json`. Each build machine checks the download and each
included installation. It reuses a matching installed digest. A new archive digest
invalidates workspace templates but keeps the native cache key.

The runtime image has no toolchain layer. Changing a runtime pin alone
does not update a frontend. See [changing frontends](operations.md#change-the-build-frontend)
for the rollout and fallback procedure.

## Runtime and control archive

Build the runtime on a temporary builder VM, not on a cluster machine. The
build leaves images and layers in the Docker store of its machine, and the host
installer does not remove them. Delete the builder VM after the upload.

The builder VM runs Debian 13, as the hosts do. The container tests need
OpenSSL 3.5 or later and root on the builder. On Debian 13, install `docker-cli`
together with the engine package `docker.io`, which has no `docker` command.

Install Git, a C compiler, Python 3.12 or later with venv support, zstd,
Bubblewrap 0.10 or later and the Go version that
`deploy/runtime/sources.json` pins. Docker must use the classic image store
(`{"features": {"containerd-snapshotter": false}}` in `/etc/docker/daemon.json`),
as the hosts do; the builder refuses the containerd store:

```sh
python3 deploy/runtime/build.py \
  --revision "$CUENCA_COMMIT" \
  --architecture amd64 --output build/runtime
```

The builder writes `release.json` with the Cuenca revision, runtime image,
architecture, archive size and SHA-256. The runtime contains the operating
system, the executor programs and, in `/opt/cuenca/host`, the Python modules
of `deploy/host` that the build user runs (`launch.py`, `software.py` and their
modules). Its `/opt/lean` directory is empty. Each build mounts its selected
archive there.

The builder writes two runtime archives. `runtime.tar.gz` is the Docker image,
which a head loads for its source preparations. `rootfs.tar.zst` is the root
filesystem of the same image, without device files, which every build machine
unpacks into its software folder. `release.json` records it in `rootfs_file`,
`rootfs_sha256` and `rootfs_bytes`.

Run the following commands as root on the builder. Supply the host table
for the unpacked archives. For example, for the [first cluster](../../examples/first-cluster.md),
create `HOST_TABLE.json` with the SHA-256 of the compressed toolchain archive
and the absolute path to its unpacked `lean/` directory. The directory must
contain `default/bin/lean`.

```json
{
  "leanprover/lean4:v4.37.0-rc2": {
    "cache_key": "leanprover--lean4---v4.37.0-rc2_amd64",
    "sha256": "REPLACE_WITH_TOOLCHAIN_SHA256",
    "directory": "/build/unpacked/lean"
  }
}
```

These checks use the Lake driver and call services inside a container network
namespace.

```sh
python3 deploy/tests/container_smoke.py build/runtime --output build/smoke --toolchains HOST_TABLE.json
python3 deploy/tests/container_native_cache.py build/runtime --output build/native --toolchains HOST_TABLE.json
```

Run the [installed frontend checks](../../lake/README.md#test-an-installed-archive)
for each pin as an unprivileged user. Give this user a checkout of the same
commit and read access to the archives. Include each frontend you plan to enable.

`build.py` also writes the control archive `cuenca-control.tar.gz` beside the
runtime archives. The control node runs the controller and the cache service
from it, without Docker and without the runtime image. The archive holds three
members, in this order:

- `cuenca-source.json`: `{"source_revision": "COMMIT"}`.
- `bin/cuenca-controller`, mode 0755.
- `bin/cuenca-cache`, mode 0755.

The two programs are the static Linux programs that the builder puts into the
runtime image, so the control archive and the runtime have the same Cuenca
revision. Equal programs and an equal revision give an archive with equal
bytes. `release.json` records it in `control_file`,
`control_sha256` and `control_bytes`.

Keep large archives on the Linux builder and upload them directly to the
release origin.

## Tools bundle

Build the tools bundle from the same commit:

```sh
python3 release/bundle.py --revision "$CUENCA_COMMIT" --output build/cuenca-tools.tar.gz
```

The bundle comes from `git archive` of the exact commit. Changes in the working
tree do not enter it. It holds `deploy/host/`, `deploy/scripts/`,
`deploy/runtime/`, the storage requirements, `bin/`, `python/` and `examples/`
(the deployment repository template), with `cuenca-source.json` first. It
contains no user client.

## Publish

To include a dashboard, run this command in a separate dashboard checkout.

```sh
scripts/build-release --output dist --source-revision "$(git rev-parse HEAD)"
```

Add `--dashboard /absolute/path/to/FILE.pyz` to the publisher command
below. Use the archive from `dist/` on the first publication of this version.

Back in the Cuenca checkout, choose a new version for each change to
the release. Use the same version to retry an interrupted upload.

For both `release/publish.py` and `release/native_client.py publish`, use
`--region eu-west-2` with `--endpoint https://s3.eu-west-2.amazonaws.com`
for a bucket in London. Substitute the region and endpoint of your bucket.
The default signing region is `auto` for Cloudflare R2. If you use
`--archive-bucket`, both buckets must share the endpoint, region and credentials.

For the separate `deploy/runtime/archive_store.py` tool, set `region` in
its storage JSON alongside `endpoint`, `bucket` and `credentials_file`.
It also defaults to `auto`.

`release/publish.py` uploads the artifacts of one version to an S3-compatible
bucket under `releases/cuenca/VERSION/`. It needs the packages of
`deploy/requirements-storage.txt` and a private credential file
`{"access_key": "...", "secret_key": "..."}` (mode 0600):

```sh
python3 -m venv .venv
.venv/bin/python -m pip install -r deploy/requirements-storage.txt
.venv/bin/python release/publish.py \
  --endpoint https://S3_ENDPOINT --public-origin https://RELEASE_ORIGIN \
  --bucket BUCKET --credentials ~/cuenca-secrets/release-credentials.json \
  --version VERSION --runtime build/runtime \
  --tools build/cuenca-tools.tar.gz --installer release/install.py \
  --output build/published > build/cluster-receipt.json
```

Keep `build/cluster-receipt.json` for the operator.

To put the two runtime archives in another bucket, give
`--archive-bucket BUCKET` and `--archive-origin https://ARCHIVE_ORIGIN`
together. The publisher then uploads them to `runtimes/SHA256.tar.gz` and
`runtimes/SHA256.tar.zst` in that bucket, with the same endpoint and
credentials. The manifest's `artifacts.runtime.url`, `artifacts.rootfs.url`,
`runtime.archive_url` and `runtime.rootfs_url` then name the archive origin.
The other artifacts stay under the release prefix of `--bucket`. The manifest
pins each archive by its SHA-256, so the archive bucket needs no trust. A second
release with the same runtime uploads nothing new.

Before the first upload, the publisher makes these checks:

- The tools bundle, the control archive and the installer come from the
  runtime's source commit.
- The two runtime archives and the control archive have the size and SHA-256
  that `release.json` records.
- The control archive has exactly the members above.

Then it uploads the artifacts, then `runtime.json`, and `manifest.json` last.
It reads `runtime.json` back from the public origin. It also sends a HEAD
request to each archive in the archive bucket and compares its size. It refuses
to replace an object that exists with other content. The command prints the
manifest's URL, SHA-256 and size. Publish these values in the release notes.

Keep runtime configuration, credentials, source archives and operator state
outside the public release prefix. Provide direct HTTPS URLs accessible to
the operator and build hosts without credentials, query strings or redirects.
Serve runtime archives with the exact Content-Length and no additional
encoding. A network-restricted origin works if all callers can reach it.

The release publisher checks for existing keys before uploading. On
[AWS S3](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html),
grant the publisher `s3:ListBucket` on the bucket so that a missing object
returns 404, along with read and write access to the release objects.

The optional
[release reader](../../deploy/integrations/cloudflare/releases/README.md) serves
only the release prefix from an R2 bucket. A separate public bucket serves the
native cache of public projects and the runtime archives.

## User client

The Go user client has its own release, with its own manifest. Users install
it from that manifest ([getting started](../users/getting-started.md#install-the-client)).
A user can also build it from source with the Go version above:

```sh
cd go
go build -o cuenca-client ./cmd/cuenca-client
```

For a reproducible release from an exact commit, build both platforms with Go
1.27.3. Populate the module cache for the build user first. The client
builder disables module downloads. Run these commands at the repository root.

```sh
(cd go && go mod download)
python3 release/native_client.py build --revision "$CUENCA_COMMIT" \
  --platform linux-x86_64 --output build/client-linux
python3 release/native_client.py build --revision "$CUENCA_COMMIT" \
  --platform darwin-aarch64 --output build/client-macos
```

The builder cross-compiles with CGO disabled and downloads no modules. It embeds the source commit in
`cuenca-client --version`. Linux needs a system CA certificate bundle. Neither
platform needs Lean or Python.

Publish both builds to the same S3-compatible bucket and origin as the
release, with the same credential file:

```sh
.venv/bin/python release/native_client.py publish \
  --build build/client-linux --build build/client-macos \
  --endpoint https://S3_ENDPOINT --public-origin https://RELEASE_ORIGIN \
  --bucket BUCKET --credentials ~/cuenca-secrets/release-credentials.json \
  --version VERSION --output build/client-manifest.json > build/client-receipt.json
```

The publisher refuses builds of different source commits. It uploads each
binary and then the manifest under `releases/cuenca/client/VERSION/`, and reads
the manifest back from the public origin. The manifest has
`kind: native-client`, the source commit, and one artifact for each platform
under `artifacts`, with its URL, SHA-256 and size. The command prints the URL,
SHA-256 and size of the manifest. Give users the URL and the SHA-256
([give users access](install.md#give-users-access)).

The workflow `.github/workflows/native-client.yml` builds the client for both
platforms. It tests each binary against the controller's public API on
loopback with a simulated build machine, then saves it as a workflow artifact.

## Install from the two receipts

Send `build/cluster-receipt.json` and `build/client-receipt.json` to the
operator through a trusted channel. Each receipt gives the URL and SHA-256
of one manifest. Only the publisher needs write access to the release bucket.

On the Linux x86-64 operator machine, put the receipts in `~/first-release/`.
Run these commands in Bash with curl, jq and Python 3.12 or later.

```bash
set -euo pipefail
cd ~/first-release
get() {
  local file=$1 descriptor=$2
  curl -fsSL --proto '=https' "$(jq -er .url <<<"$descriptor")" -o "$file"
  echo "$(jq -er .sha256 <<<"$descriptor")  $file" | sha256sum -c -
}
get manifest.json "$(cat cluster-receipt.json)"
get client.json "$(cat client-receipt.json)"
get install.py "$(jq .artifacts.installer manifest.json)"
get cuenca-client "$(jq '.artifacts["linux-x86_64"]' client.json)"
mkdir -p ~/bin
install -m 0755 cuenca-client ~/bin/cuenca-client
python3 -I install.py --prefix "$HOME/cuenca-tools" \
  --manifest "$(jq -er .url cluster-receipt.json)" \
  --sha256 "$(jq -er .sha256 cluster-receipt.json)"
export PATH="$HOME/cuenca-tools/current/bin:$HOME/bin:$PATH"
cuenca-client --version
cuenca cluster --help
cd ~/cuenca-tools/current
```

In the [first cluster template](../../examples/first-cluster.md#configure-the-hosts-and-project),
use the cluster receipt for `release.json`. Set the Lean archive pin separately.

## Checks

Run the release tests from the repository root:

```sh
PYTHONPATH=python python3 -m unittest discover -s tests -v
```

Run the Go tests from `go/` with the pinned Go version:

```sh
go test ./...
go vet ./...
```

Run `deploy/scripts/check` with the deployment test dependencies and
ShellCheck. Run the container acceptance tests for runtime changes. The
dashboard has its own checks.

A release acceptance uses the client API of a test cluster. It covers managed
and owner-managed workers, concurrent requests, a repeated request, and a
failed build whose successful artifacts stay downloadable. A passing local test
suite does not replace it.
