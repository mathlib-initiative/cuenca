# Build frontend protocol v1

A **build frontend** evaluates the requested targets in a prepared workspace.
It decides which jobs are ready and sends tool commands to the executor.
The [Lake driver](../../lake/README.md) is Cuenca's implementation. It asks
Lake to resolve imports, construct commands and check traces.

The controller selects the initial machines before the frontend starts. During
the build, the coordinator assigns each job to a worker. Afterward, the cache
service publishes eligible outputs. The frontend needs no worker addresses
or store credentials.

## Selection and installation

Set `projects.<id>.build.frontend` in project policy to an installed ID.
For example, this fragment selects the Lake driver:

```json
{"build": {"frontend": "default"}}
```

Without this field, the project uses `default`. The name must match
`[a-z][a-z0-9-]{0,62}`.
An empty value, a path or a shell command is invalid. Every bundle must
provide `default` with its `libexec/cuenca-lake/{lean,leanir,leantar}` adapters.
The controller records the name on the request or session. Each participating
host resolves the same archive digest and mounts the selected sysroot. An
unavailable frontend fails the build.

To add a frontend, package a sysroot at `lean/<id>/`. The
[installer](../../deploy/host/toolchain_fetch.py) checks each installation.

- Provide `lean`, `lake`, `leanir`, `leantar`, `clang`, `llvm-ar` and `leanc`
  in `bin/`. The `lean` executable must match the compiler in `default`.
- Install a regular executable at `bin/cuenca-build-driver` and a regular
  marker file at `share/cuenca/driver-v1` containing exactly `1` and a
  newline. These names are fixed by the protocol.
- Only `default` must include the three Lake tool adapters. An additional
  frontend can implement dispatch itself.

## Invocation

The head runs the executable in the prepared package directory.
`LEAN_SYSROOT` points to the selected installation.
The [command builder](../internal/frontend/frontend.go) passes this argument
vector:

```text
cuenca-build-driver PACKAGES OUTPUT_MAP -- [LAKE_BUILD_ARGUMENT ...]
```

- `PACKAGES` is the package override file. An empty string means no overrides.
- `OUTPUT_MAP` is the requested native Lake output map path. An empty
  string disables recording. Keep both positional arguments even when
  empty. Preserve every argument after the literal `--`.

## Implement job dispatch

1. Respect the compiler budget in `LAKE_CRITICAL_PATH_SLOTS` when present.
   Wait for dependencies before dispatching a job.
2. Write the [schema 1 closure nodes](LAKE-CONTRACT.md#closure-nodes) before
   dispatch. They describe imported files shared by jobs. Even a job with
   no imports needs a node.
3. Invoke the executable in `LAKE_WRAPPED_EXEC` with one argument, the
   path of a [schema 2 manifest](LAKE-CONTRACT.md#manifest-json). Declare
   the command, job inputs, outputs and closure path. Keep the supplied
   environment for the stub. It assigns the job through the coordinator
   and installs successful outputs on the head.
4. Forward diagnostics on the standard streams. Return zero only on success.
   Keep valid partial results after a compiler failure.

## Report outputs

The head audits file writes separately from cache publication.

- **Audit log.** The stub logs compiled outputs. Append restored paths to
  `LAKE_DIST_PRODUCED_LOG`. Use absolute head paths, one per line, with no
  CR or LF and fewer than 1,048,576 UTF-8 bytes per path. Hold an exclusive
  file lock while appending and flushing a batch. Start and end the batch
  with a newline. See [the Lake driver's implementation](../../lake/LakeAdapter.lean).
- **Output map.** If `OUTPUT_MAP` is nonempty, a successful build must
  write a [native Lake map](../internal/lakemap/lakemap.go). The first line
  is the JSON string `"2026-03-17"`. Each following line is a JSON pair
  `[inputHash, outputs]`. Preserve integer hashes exactly.
- **Cache options.** `LAKE_DIST_CACHE_PACK=1` requests distributed archive
  jobs. With `LAKE_DIST_CACHE_CHANGED_ONLY=1`, include only changed root
  modules. If none changed, write just the header. A second attempt that
  imports a [retry map](NATIVE_CACHE.md#retry-maps) sets this option to `0`
  to include restored root modules.

See the [head environment](BUILDS.md#environment-of-lake-and-the-stubs)
and [installed frontend tests](../../lake/README.md#test-an-installed-archive).

## Compatibility

Preparation, dependency resolution and local checks require
compatible Lake commands. Every frontend must support the same job
manifests, target semantics, artifacts and native cache format.
Workspace templates and source recipes distinguish frontends. Native cache
maps are shared for a given project, Lean release and architecture.

The packager and installer check compiler bytes. This cannot prove
compatibility of linked libraries or generated artifacts. Qualify both
restore directions and stock Lake consumption before sharing a cache
namespace. See [how to change frontends](../../docs/operators/operations.md#change-the-build-frontend).
