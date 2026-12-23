# Distribute a library build and inspect it in the dashboard

Start with the [first cluster](first-cluster.md) and its `cli` project.
Use the same Bash shell on the operator machine, with `CUENCA_SECRETS`,
`CUENCA_SSH_IDENTITY` and the `client` function. The next build uses a new
project so both machines have work to do. The dashboard is optional.

## Add a worker

[Prepare another build machine](../docs/operators/workers.md#operator-managed-workers)
and allow WireGuard between all three hosts. For the test bucket,
allow the worker to reach TCP port 9000 and [install the certificate](test-bucket.md#trust-the-store-on-each-test-host).

Add a node named `worker-1` to `first/cluster.json`
with a new UUID, verified key, reachable IPv4 address and unused overlay
address. Set `ssh_user` if this host uses a sudo account.
For example, a worker with 4 CPUs, 8 GiB of RAM and 56 GiB free on
`/var/lib` can use these values.

```json
{
  "role": "worker",
  "instance_id": "REPLACE_WITH_NEW_UUID",
  "public_ipv4": "REPLACE_WITH_WORKER_IP",
  "overlay_ipv4": "10.79.0.30",
  "ssh_host_key": "REPLACE_WITH_VERIFIED_SSH_ED25519_HOST_KEY",
  "ssh_port": 22,
  "cpus": 4,
  "memory_mb": 6000,
  "slots": 3,
  "data_gib": 24,
  "min_free_bytes": 2147483648,
  "max_workers": 1,
  "max_running_attempts": 0,
  "attempt_head_worker_slots": 0
}
```

The per-host `min_free_bytes` overrides the cluster's 10 GiB default.
A worker with a 24 GiB data image needs a threshold below 6 GiB.

## Register Batteries

These commands extend the initial Lean CLI configuration. They allow
one remote worker per build. They also give the `ci` principal access
to Batteries and configure the private cache for its repository.

```sh
cd ~/my-deployment/first
python3 - <<'PY'
import json
from pathlib import Path
from shutil import copytree

def read(file):
    return json.loads(Path(file).read_text())

def write(file, value):
    Path(file).write_text(json.dumps(value, indent=2) + "\n")

scope = "leanprover-community/batteries"
policy = read("policy.json")
policy["projects"]["cli"]["build"]["remote_workers"] = 1
policy["projects"]["batteries"] = dict(policy["projects"]["cli"],
                                      repository="https://github.com/" + scope)
policy["access"]["principals"]["ci"]["projects"].append("batteries")
cache = read("cache-service.json")
cache["projects"]["batteries"] = dict(cache["projects"]["cli"], scope=scope)
profiles = Path("native-cache-profiles")
copytree(profiles / "cli", profiles / "batteries")
profile = profiles / "batteries/profile.json"
write(profile, dict(read(profile), scope=scope,
                    mathlib_cache_directory="/state/artifact-cache/mathlib-batteries"))
write("policy.json", policy)
write("cache-service.json", cache)
PY
```

## Enable the observer for the dashboard

Skip this step if you only want to build. The
[observer](../docs/operators/install.md#observer) gives the dashboard
read access to the two projects. Keep its token outside Git.

```sh
cd ~/my-deployment/first
jq '.access.observer.projects = ["cli","batteries"]' policy.json > policy.new
mv policy.new policy.json
printf '%s\n' '{"listen":"127.0.0.1:8099","projects":["cli","batteries"]}' > observer.json
jq '.secrets += ["observer-token"]' secrets.json > secrets.new
mv secrets.new secrets.json
(umask 077 && python3 -I -c 'import secrets; print(secrets.token_hex(32))' > "$CUENCA_SECRETS/observer-token")
```

## Apply the changes

Changing the project policy requires a [full apply](../docs/operators/operations.md#apply-modes).
Wait for all builds and cleanup to finish. If you add only a machine to
the inventory and keep the service settings, use an additive apply instead.

```sh
cd ~/my-deployment
git add first
git commit -m "Add a worker and the Batteries project"
RELEASE=$(cuenca cluster --deployment first release)
cuenca cluster --deployment first check --offline --release "$RELEASE"
cuenca cluster --deployment first check --release "$RELEASE"
cuenca cluster --deployment first apply "$RELEASE" --full
cuenca cluster --deployment first services cache
if test -f first/observer.json; then
  cuenca cluster --deployment first services observer
fi
cuenca cluster --deployment first status
```

## Build Batteries

Keep the SSH tunnel open. At this commit, Batteries has two default
targets, the library and the `runLinter` executable. The
[Lake driver](../lake/README.md#contracts-and-limits) supports the library.
Select it explicitly for both submission and verification.

```sh
git clone --filter=blob:none --no-checkout https://github.com/leanprover-community/batteries.git ~/first-batteries
cd ~/first-batteries
git checkout --detach e8e5cbcdeaa844fd93d3b5cab6b64b05f16d633b
client submit batteries "$(git rev-parse HEAD)" --target Batteries --follow
```

Replace `REQUEST_ID` with the new build ID.

```sh
client collect REQUEST_ID --output build-result --cache
jq '.controller.attempts[-1].result.hosts[]? | {participant, jobs}' build-result/result.json
LAKE_CACHE_DIR="$(mktemp -d)"
export LAKE_CACHE_DIR
export LAKE_ARTIFACT_CACHE=true
export LAKE_RESTORE_ARTIFACTS=true
mkdir -p "$LAKE_CACHE_DIR/artifacts"
cp -R build-result/cache/artifacts/. "$LAKE_CACHE_DIR/artifacts/"
lake cache add build-result/cache/outputs.jsonl
lake build --no-build Batteries
```

On a clean build, look for jobs on both machines. The counts can vary.
Lake should unpack 200 modules. A repeat request can reuse all
outputs, so the result can omit the host list.

## Open the dashboard

On the operator machine, use the dashboard in the verified cluster
manifest if it includes `artifacts.dashboard`. If you installed from the
download index, run these commands.

```sh
cd ~/first-release
curl -fsSL --proto '=https' "$(jq -er .artifacts.dashboard.url manifest.json)" -o dashboard.pyz
jq -er '.artifacts.dashboard.sha256 + "  dashboard.pyz"' manifest.json > dashboard.sha256
```

Otherwise, [build the dashboard](https://github.com/mathlib-initiative/cuenca-dashboard/blob/main/docs/development.md#releases)
from a clean dashboard checkout. Use a new output directory.

```sh
scripts/build-release --output dist
cd dist
cp cuenca-dashboard-*.pyz dashboard.pyz
jq -er '.artifacts[0].sha256 + "  dashboard.pyz"' cuenca-dashboard-*.manifest.json > dashboard.sha256
```

From the directory with both files, verify the digest and copy the files
to the control node. Use the SSH host key you verified for the first build.

```sh
inventory=~/my-deployment/first/cluster.json
control=$(jq -er '.nodes.control | (.ssh_user // "root") + "@" + .public_ipv4' "$inventory")
port=$(jq -er '.nodes.control.ssh_port' "$inventory")
sha256sum -c dashboard.sha256
scp -P "$port" -i "$CUENCA_SSH_IDENTITY" dashboard.pyz dashboard.sha256 \
  "$CUENCA_SECRETS/observer-token" "$control:"
```

On the control node, start in the login account's home directory.
For a sudo account, run `sudo bash` there to keep the working directory.
Run the following commands as root. They install a
loopback-only [dashboard service](https://github.com/mathlib-initiative/cuenca-dashboard/blob/main/docs/deployment.md#install-with-systemd).
Generate the viewer password once. Store it in your password manager.

```sh
set -e
umask 077
sha256sum -c dashboard.sha256
install -d -m 0755 /etc/cuenca-dashboard
install -m 0600 observer-token /etc/cuenca-dashboard/observer-token
python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > /etc/cuenca-dashboard/viewer-password
cat > /etc/cuenca-dashboard/config.json <<'JSON'
{
  "listen": "127.0.0.1:8098",
  "observer_url": "http://127.0.0.1:8099",
  "observer_token_file": "/run/credentials/cuenca-dashboard.service/observer-token",
  "password_file": "/run/credentials/cuenca-dashboard.service/viewer-password"
}
JSON
chmod 0644 /etc/cuenca-dashboard/config.json
python3 -I dashboard.pyz install-systemd --archive dashboard.pyz \
  --sha256 "$(cut -d' ' -f1 dashboard.sha256)"
```

On your workstation, use the verified SSH key. Keep this tunnel open.

```sh
inventory=~/my-deployment/first/cluster.json
control=$(jq -er '.nodes.control | (.ssh_user // "root") + "@" + .public_ipv4' "$inventory")
port=$(jq -er '.nodes.control.ssh_port' "$inventory")
ssh -N -o ExitOnForwardFailure=yes -p "$port" -i ~/.ssh/cuenca \
  -L 127.0.0.1:8098:127.0.0.1:8098 "$control"
```

Open `http://127.0.0.1:8098`. Sign in as `viewer` with the viewer password.
Open the Batteries build to see the job counts. The private bucket keeps
these builds off the public results page.
