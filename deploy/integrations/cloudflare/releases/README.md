# Public reader

This optional Cloudflare Worker serves the release prefix (`RELEASE_PREFIX`)
from a private R2 bucket. It accepts GET and HEAD and streams object bodies.
It returns 404 for every path outside that prefix, including cache paths.
The Cuenca installer accepts any public or
authenticated HTTPS origin with the release files.

Put only immutable, versioned release files under the release prefix. Keep
credentials and machine configuration out of the bucket's public paths.

The reader serves the small release files: the manifest, the tools, the
installer, the dashboard and the control archive. Every host downloads the
runtime archives, so they go to a bucket that R2 serves directly
(`release/publish.py --archive-bucket`, see
[releases](../../../../docs/operators/releases.md#publish)).

## Deploy

Choose `wrangler.jsonc` for Wrangler or `cloudflare.config.ts` for the
Cloudflare CLI (`cf`). Both files contain placeholders. Replace the Worker
name, the private R2 bucket bound to `RELEASES` and the custom domain.
Set `RELEASE_PREFIX` to the prefix you use for release uploads.

From this directory, test the reader and inspect the dry run before you deploy.

```sh
npm ci
npm test
npx wrangler deploy --dry-run
npx wrangler deploy
```

`package-lock.json` pins Wrangler. With the Cloudflare CLI, run
`cf deploy --dry-run` and `cf deploy` in place of the Wrangler commands.

## Public native Lake cache

Use a separate public R2 bucket for native caches. R2 serves them directly.
The same bucket can serve the runtime archives under `runtimes/`.
In `cache-service.json`, define a named store with `public: true` and select it
with each public project's `store` field. Each project writes to exactly one
store. Its artifacts and revision maps go directly to that store's bucket.
The cache service holds the store's credential; build machines receive only
short-lived upload grants. The `build_records_store` must select a private
store, so build telemetry stays private.

The service uploads artifacts before it writes their revision map. Public
artifacts have `Cache-Control: public, max-age=31536000, immutable`; revision
maps have `Cache-Control: public, no-cache`. Maps keep Lake's repository and
toolchain paths. All configured toolchains publish without a reader allowlist.

Changing a project's store requires a drained cutover: copy its objects and
update its ledger destination before publication resumes. Follow the
[store cutover procedure](../../../../docs/operators/operations.md#change-a-projects-cache-store).
Changing configuration does not remove objects already in a public bucket.

## Stock Lake clients

Replace `cache.example.org` with the public domain of the cache bucket.

```toml
[[cache.service]]
name = "cuenca"
kind = "s3"
artifactEndpoint = "https://cache.example.org/artifacts"
revisionEndpoint = "https://cache.example.org/revisions"
```

Set `LAKE_CONFIG` to that configuration file. Use the exact
release pin. The example assumes a platform-independent map. For a
platform-specific map, supply its platform instead of the empty value.

```sh
lake cache get --service=cuenca --repo=OWNER/REPO \
  --toolchain=leanprover/lean4:v4.37.0-rc1 --platform= --rev="$COMMIT"
# rc1 leantar needs a larger stack when Lake unpacks archives.
ulimit -s 65520
export RUST_MIN_STACK=268435456
lake build --no-build
```

A Cuenca map can depend on an upstream public baseline. Restore the dependency
cache and that baseline first, then import the Cuenca map. Check the full
checkout with stock `lake build --no-build`; a partial map does not prove a
complete build.

The reader follows the
[Workers best practices](https://developers.cloudflare.com/workers/best-practices/workers-best-practices/)
and the [R2 Workers API](https://developers.cloudflare.com/r2/api/workers/workers-api-reference/).
