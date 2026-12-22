# Cuenca

Cuenca distributes Lean library builds across Linux machines. It can build
a pushed commit or a local patch, reuse a workspace between edits, and
publish artifacts from commit builds for Lake to reuse.

> **Preview.** Cuenca is under active development and is available for
> experimentation and feedback. Commands and configuration may change.

## Try Cuenca

To experiment on your own machine, see
[cuenca-local](https://github.com/mathlib-initiative/cuenca-local).

[Set up a first cluster](examples/first-cluster.md) on two Linux hosts
to build Lean CLI and restore its cache with Lake. Then
[add a worker and build Batteries](examples/distributed-build.md).

The optional [dashboard](https://github.com/mathlib-initiative/cuenca-dashboard)
shows build progress and how the machines share the work.

## Demos

1. [Build Batteries and restore the cache with Lake](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/01-cuenca-build-and-cache.mp4) (3:02)
2. [Check successive patches in a build session](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/02-cuenca-build-sessions.mp4) (2:56)
3. [Add an external worker](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/03-cuenca-add-worker.mp4) (3:07)
4. [Share a worker between concurrent builds](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/04-cuenca-parallel-builds.mp4) (1:29)
5. [Use a build session with Codex](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/05-cuenca-codex-interactive.mp4) (4:03)
6. [Build TauCeti from GitHub Actions with OpenID Connect](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/06-cuenca-github-actions-oidc.mp4) (1:23)

[Slides for demos 1–5 (PDF)](https://releases.mathlib-initiative.dev/releases/cuenca/demos/2026-12-22/cuenca-demos.pdf)

## Use an existing cluster

Ask your cluster operator for access, the API address and your project ID.
Follow the [client setup guide](docs/users/getting-started.md) to install the
client and log in. Push your commit, then run these commands in the project's
Git checkout. Replace `parity` with your project ID.

```sh
cuenca-client auth status
cuenca-client submit parity "$(git rev-parse HEAD)" --follow
```

The client prints a request ID and follows compilation and cache publication.
The [four-module Lean example](examples/lean-library/README.md) shows which
modules can run in parallel and how to submit a named target.
Use [patch builds](docs/users/local-changes.md) for uncommitted changes.
For GitHub Actions, see the [CI guide](docs/users/ci.md).

## How it builds

Cuenca's default [build frontend](go/docs/BUILD-FRONTEND.md) is the
[Lake driver](lake/README.md). It uses the Lake libraries from the Lean
release named in `lean-toolchain` to resolve imports, construct commands
and check traces.

Among ready modules, the driver starts those with the longest remaining
dependency path first. Cuenca's executor assigns each command to a worker
and returns the outputs to the machine that runs Lake.

The Lake driver supports Lean libraries with imports it can discover
before compilation. Check the [project limits](lake/README.md#contracts-and-limits)
before you register a library.

## Current limits

- **Toolchains.** The operator needs a [toolchain bundle](docs/operators/install.md#toolchain-set)
  for each supported Lean release and build machine architecture.
- **Builds and caches.** [Patch and session builds](docs/users/local-changes.md)
  can reuse compiled files. They do not publish to the project cache.

## Documentation

- [Run a build](docs/users/getting-started.md) or [lend a machine](docs/owner-managed-workers.md).
- [Install a cluster](docs/operators/install.md) using the [deployment template](examples/deployment/README.md).
- [Operate a cluster](docs/operators/operations.md) or [replace the control VM](docs/operators/operations.md#replace-the-control-vm).
- [Design principles](docs/architecture.md#design-principles) and [how one job reaches the cache](docs/architecture.md#one-compiler-job).
- [Build and test the runtime](go/README.md#build-and-test).

The [documentation index](docs/README.md) links to the client reference,
operator procedures and developer contracts.

## Source layout

```text
lake/                   Lake driver, release adapters and toolchain packaging
go/                     Runtime services, build programs and the user client
go/docs/                Runtime contracts and protocols
python/cuenca/          Launcher of the operator commands (cluster, worker)
bin/cuenca              Source-checkout launcher of the same commands
deploy/host/            Host installation and control services
deploy/scripts/         Cluster installer and worker enrollment
deploy/runtime/         Runtime image builder and source pins
release/                Release builders and installer
local_sim/              Lean acceptance harnesses
tests/                  Release tests
docs/                   User, operator and architecture documentation
examples/first-cluster/ Two-host example with a private cache
examples/deployment/    Template of an operator's deployment repository
examples/lean-library/  Four-module Lean project with no package dependencies
```

## Development

We aren't accepting pull requests yet.

Run the checks in [releases](docs/operators/releases.md#checks) before you
publish a change. Do not store credentials, host state or build archives in
Git.

## License

[Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for attribution.
