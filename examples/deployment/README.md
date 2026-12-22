# Cuenca deployment repository

This repository holds every setting of one or more Cuenca clusters. It holds no
secret. `cuenca cluster apply` installs what one commit of a cluster directory
says, and records that commit on the operator machine. `cuenca cluster status`
prints it.

Make your own private repository from this template:

1. Copy this directory, for example from the installed tools:
   `cp -R /opt/cuenca/tools/current/examples/deployment ~/cuenca-deployment`.
2. Rename `example` to the name of your cluster, for example `production`. Make
   one directory for each long-lived cluster.
3. Replace the example values in each cluster directory, as the
   [installation guide](https://github.com/mathlib-initiative/cuenca/blob/main/docs/operators/install.md)
   describes. This command must then print nothing:
   `grep -rn REPLACE_WITH_ production`
4. Run `git init`, commit, and push to a private repository.

## Layout

Each cluster directory has these files. The tools read only these and ignore
other files, for example your notes in a `README.md`:

| File | Content |
| --- | --- |
| `cluster.json` | The inventory: hosts, addresses, host keys and capacity. |
| `policy.json` | The projects, the callers and the logins. |
| `toolchains.json` | Cuenca bundle URL, size, digest and upstream Lean commit per Lean version and architecture. |
| `controller.json` | The request controller limits. |
| `cache-service.json` | The cache service settings. |
| `native-cache-profiles/PROJECT/` | The native Lake cache profile of each project. |
| `observer.json` | The observer settings (optional). |
| `intake.json` | The public host name of the client API tunnel (optional). |
| `release.json` | The release pin: the URL and the SHA-256 of the release manifest. |
| `secrets.json` | The names of the secrets that the cluster needs, without values. |

### Choose a build frontend

The example selects `default` for `rh`. Omitting the field on `tauceti`
selects the same Lake driver. Set `build.frontend` only to a frontend
ID installed for the project's pin on every participating host. See
[how to switch frontends](https://github.com/mathlib-initiative/cuenca/blob/main/docs/operators/operations.md#change-the-build-frontend).
`policy-reference.json` shows all the policy blocks. Keep it outside
the cluster directory.

## Secrets and state

The secrets stay in a private directory outside the repository (mode 0700, each
file 0600), with fixed names: `bucket-credentials.json`,
`tunnel-credentials.json`, `github-client-secret` and `observer-token`. Give it
with `--secrets DIR` or `$CUENCA_SECRETS`.

The tools keep what an installation makes (tokens, keys, records and receipts)
in the state directory, `~/.local/state/cuenca/CLUSTER`. Back up the state
directory and the secrets directory; the repository is the backup of the
settings.

## Use

```sh
export CUENCA_SECRETS=~/cuenca-secrets/production
RELEASE=$(cuenca cluster --deployment production release)
cuenca cluster --deployment production check --offline --release "$RELEASE"
cuenca cluster --deployment production apply "$RELEASE"
cuenca cluster --deployment production status
```

`release` writes the release directory that `release.json` pins and prints its
path. `apply` refuses a cluster directory with uncommitted changes, and an
input file that is not in the commit with the same content. The workflow
`.github/workflows/check.yml` runs `check --offline` on every push and pull
request. It checks each directory with a `cluster.json`, with the tools of the
release that the directory pins. It needs no secret and contacts no host.
`check --offline` checks that each file is complete and consistent with the
others and with the release; the control node checks the value ranges when
`apply` installs them.
