# CI

A CI job submits a build of an exact commit, waits for it, and keeps the result
and the log. Another job, or any person, can then restore the published cache
with Lake. The examples use `tauceti` (the TauCeti repository). Replace the
values with those of your cluster and project.

A CI job uses one of these credentials:

- GitHub workload identity (OIDC), for GitHub Actions on GitHub.com. The job
  stores no Cuenca secret.
- A token file, for other CI systems. The operator issues the token.
- An agent token, for agents that build patches and use build sessions. See
  [agent tokens](local-changes.md#agent-tokens).

## Install the client in a job

Download the client from a pinned client release manifest, and check the
SHA-256 of the manifest and of the binary.
[Getting started](getting-started.md#install-the-client) shows the commands. Pin
the manifest URL and its SHA-256 in the job; do not select a moving version.

## GitHub workload identity

Run the client in a reusable workflow pinned to a full commit. Cuenca
checks both the caller and the reusable workflow against the policy.
The operator adds an entry for your workflow to the `github_oidc` configuration
of the cluster ([operator reference](../operators/install.md#github-workload-identity)).
Give the operator these values:

- The project.
- `repository`: the repository of the calling workflow, `OWNER/REPOSITORY`.
- `repository_id` and `repository_owner_id`: the numeric IDs of that repository
  and its owner.
- `ref`: the branch of the calling run, for example `refs/heads/main`.
- `workflow_ref`: the calling workflow,
  `OWNER/REPOSITORY/.github/workflows/FILE@refs/heads/BRANCH`.
- `job_workflow_ref`: the reusable workflow that runs the client, pinned to a
  full commit, `OWNER/WORKFLOWS/.github/workflows/FILE@FULL_COMMIT`. A change
  to the reusable workflow needs a new pin in the caller and in the operator's
  entry.
- The revision mode: the job builds its own commit (`caller_sha`) or a commit
  that it chooses (`requested_commit`).

The operator gives you the API origin and the OIDC audience of the cluster.

In `caller_sha` mode, the calling repository is the project repository. The
cluster accepts only `push` events on the configured branch, and each request
builds the commit that GitHub signed in the identity token, `$GITHUB_SHA`.

In the reusable workflow, give the job `id-token: write` and `contents: read`.
Without `id-token: write`, the client stops with exit 4 and the message
`GitHub Actions OIDC environment is unavailable or invalid`. Use the client
with `--github-oidc`. For `caller_sha`, set `API` and `AUDIENCE` to the
operator's values and run this Bash step. Save the result directory as a
workflow artifact even if the step fails.

```bash
set -euo pipefail
client() {
  cuenca-client --url "$API" --github-oidc --audience "$AUDIENCE" "$@"
}
COMMIT="$GITHUB_SHA"
REQUEST="tauceti-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
OUTPUT="$REQUEST-result"
client submit tauceti "$COMMIT" --request-id "$REQUEST"
wait_status=0
client wait "$REQUEST" --timeout 14400 --quiet || wait_status=$?
client collect "$REQUEST" --output "$OUTPUT"
exit "$wait_status"
```

The client gets a new identity token from the runner before the old one expires,
so a long wait continues to work. A workload identity owns its requests for one
run attempt. A new attempt of the run cannot read the requests of an earlier
attempt, so give each attempt a new request ID, as above. A workload identity
cannot build patches or open build sessions.

### Requested commits from a trusted caller

In the `requested_commit` mode, the calling workflow can request any full
commit of the project repository. Use this mode when one CI repository builds a
pinned revision of another repository. The calling repository can differ from
the project repository. The source always comes from the project repository.
The cluster accepts `push` and `workflow_dispatch` events on the configured
branch only.

In the example above, replace `COMMIT="$GITHUB_SHA"` with the pinned source
commit. The cluster records the signed caller commit and the requested commit
with the request.

GitHub does not sign the requested commit. Anyone who can push to the calling
branch or start the calling workflow can build any commit of the project
repository and publish its outputs in the project cache. Protect the branch and
its workflow files, and limit who can run workflows.

## Token-based job

Store the token in the secret store of your CI system, and write it to a private
file at the start of the job. Use mode `0600` and a path without symbolic links;
[the client reference](client.md#credentials) lists the rules. This Bash job
submits one commit and keeps the results on success and on failure:

```bash
set -euo pipefail
API=https://cuenca.example.org
CACHE_ORIGIN=https://objects.example.org
TOKEN_FILE=/path/to/private/ci-token
COMMIT=FULL_REPOSITORY_COMMIT
REQUEST=tauceti-unique-job-id
OUTPUT="$REQUEST-result"

client() {
  cuenca-client --url "$API" --token-file "$TOKEN_FILE" \
    --cache-origin "$CACHE_ORIGIN" "$@"
}

client submit tauceti "$COMMIT" --request-id "$REQUEST"
wait_status=0
client wait "$REQUEST" --timeout 14400 --quiet || wait_status=$?
collect_status=0
client collect "$REQUEST" --output "$OUTPUT" --cache || collect_status=$?
test -f "$OUTPUT/collection.json" || exit "$collect_status"
exit "$wait_status"
```

Set `CACHE_ORIGIN` to the cache origin that the operator gives you (the
endpoint of the cluster's bucket). Only `collect --cache` needs it. Replace
`unique-job-id` with a new lowercase ID for every build. Reuse an ID only to
retry the same submit. Choose a client timeout that includes the time in the
queue and the cache publication. The server's build deadline is a separate
limit.

Keep the output directory as a CI artifact, also when the command fails.
`collect` exits with the exit code of the build after it saves the files. The
`collection.json` file confirms that the collection finished. Its `cache_state`
says whether the publication completed. The [collected output map and
artifacts](client.md#collecting-results-and-caches) work with Lake.

A script that submits again must bound the number of tries. Use the exit codes
of [the client reference](client.md#exit-codes), not the log text.

## Public native cache reads

Lake can read a public project cache over HTTPS without a token.
Ask the operator for the artifact and revision endpoints. Put them in a
separate Lake configuration file, replace `cache.example.org` with the
supplied host, and point `LAKE_CONFIG` at that file.

```toml
[[cache.service]]
name = "cuenca"
kind = "s3"
artifactEndpoint = "https://cache.example.org/artifacts"
revisionEndpoint = "https://cache.example.org/revisions"
```

Check out the exact commit. Restore dependencies first, for example Mathlib
with its own cache command. Some projects import an initial output map
from another cache. Ask the operator for that map and restore it before
the Cuenca revision map.

If the repository contains several Lake packages, run the commands in
the package you want. Add `--mappings-only` to `lake cache get` so Lake
fetches the shared map and downloads only the artifacts the build needs.
If another package published since your last fetch of the same revision,
add `--force-download` to refresh the local map.

For a platform-independent map use an empty `--platform=`. Replace
`OWNER/REPO` with the project's repository, preserving its case. The
following commands assume `lean-toolchain` contains the full Lean release
pin and `LAKE_CONFIG` points to the configured service.

```sh
COMMIT=$(git rev-parse HEAD)
lake cache get --service=cuenca --repo=OWNER/REPO \
  --toolchain="$(cat lean-toolchain)" --platform= --rev="$COMMIT"
lake build --no-build
```

For Lean `v4.37.0-rc1`, run `ulimit -s 65520` and
`export RUST_MIN_STACK=268435456` before unpacking archives with `leantar`.

The project must enable revision maps. A published map can be partial.
The last command checks that the caches cover the default targets.
For a targeted build, specify those targets in the check.
[The cache reader guide](../../deploy/integrations/cloudflare/releases/README.md#public-native-lake-cache)
describes the endpoints.
