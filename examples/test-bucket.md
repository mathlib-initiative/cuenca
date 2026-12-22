# Temporary object storage for a test cluster

Skip this step if you already have a compatible private bucket.
This example runs one disposable MinIO instance on a dedicated Linux
operator machine. It uses the instance's only account. Use it only for
the [first cluster](first-cluster.md) with test data. Anyone with the
bucket credentials can administer the entire instance.

Use a fresh Debian 13 x86-64 operator machine with Docker, Python 3,
OpenSSL, curl and the CA certificates package. Run the commands as root
on this machine. Keep your operator files here for the rest of the test.

Before starting the store, restrict inbound TCP port 9000 in the
**provider firewall** to the control node and build machines. Allow
the worker's address before adding it. Keep the management console
private. The store uses the host network. Use the operator's public
IPv4 address, reachable from all nodes and from the operator itself.

## Create the test store

Set `ADDRESS` to that IPv4 address. The certificate lasts two days.
Use an empty directory and a new credential pair for each test.

```bash
set -euo pipefail
: "${ADDRESS:?Set ADDRESS to the operator IPv4 address}"
umask 077
mkdir /srv/example-bucket
cd /srv/example-bucket
mkdir tls
install -d -m 0700 ~/cuenca-secrets ~/cuenca-secrets/first
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc \
  -days 2 -subj "/CN=$ADDRESS" -addext "subjectAltName=IP:$ADDRESS" \
  -keyout tls/private.key -out tls/public.crt
install -m 0644 tls/public.crt /usr/local/share/ca-certificates/bucket.crt
update-ca-certificates
python3 - <<'PY'
from pathlib import Path
import json, secrets
keys = dict(access_key=secrets.token_hex(10), secret_key=secrets.token_hex(24))
with (Path.home() / "cuenca-secrets/first/bucket-credentials.json").open("x") as file:
    json.dump(keys, file)
for name, value in keys.items():
    Path(name).write_text(value)
PY
chown -R 65532:65532 /srv/example-bucket
docker run -d --network host --name first-store --log-driver none \
  -e MINIO_ROOT_USER_FILE=/data/access_key \
  -e MINIO_ROOT_PASSWORD_FILE=/data/secret_key \
  -e MINIO_SITE_REGION=auto -e MINIO_BROWSER=off \
  -v /srv/example-bucket:/data \
  chainguard/minio@sha256:a9e0dbb756a51d4fdbf529f1b8918ef497578517cb964d9a1c57ab7978dacd4a \
  server --quiet --certs-dir /data/tls /data/objects
curl -fsS --retry 10 --retry-delay 1 --retry-all-errors \
  "https://$ADDRESS:9000/minio/health/live"
printf 'user = "%s:%s"\n' "$(cat access_key)" "$(cat secret_key)" |
  curl -fsS --config - --aws-sigv4 aws:amz:auto:s3 -X PUT \
    --data-binary "" "https://$ADDRESS:9000/builds"
curl -sS -o /dev/null -w '%{http_code}\n' "https://$ADDRESS:9000/builds/"
```

The final anonymous request must return `403`. Use `builds` as the
private bucket and `https://ADDRESS:9000` as its endpoint. Substitute
the actual address. Keep the generated `bucket-credentials.json`.

## Trust the store on each test host

Copy only `/usr/local/share/ca-certificates/bucket.crt` to the same
path on the control node and each build machine over verified SSH.
On each one, run the following as root with `ADDRESS` set.

```sh
apt-get update
apt-get install -y ca-certificates curl
update-ca-certificates
curl -fsS "https://$ADDRESS:9000/minio/health/live"
```

Return to [the installation instructions](first-cluster.md#prepare-the-software).
When the test ends, delete the dedicated operator machine and its disk
along with the test cluster. Remove the temporary firewall rules.
