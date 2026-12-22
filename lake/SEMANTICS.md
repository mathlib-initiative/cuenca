# Where Cuenca depends on Lake

Lake resolves targets, constructs commands and checks traces. Cuenca orders
ready modules, assigns workers, transfers files and publishes results.
For [supported libraries](README.md#contracts-and-limits), the driver must
discover imports before compilation. Remote jobs must declare all project
inputs. Metaprograms can read undeclared files without a diagnostic.

## Lake driver and tool adapter

[Driver.lean](Driver.lean) walks imports, checks module identity, ranks
ready work and limits concurrency. It waits for the first job returned by
`Submit` before releasing importers. The second job can overlap with
importers and must finish before the build returns. Keep decisions about
files and command lines out of that scheduler and the Go coordinator.

| Location | Assumptions to review on a Lake upgrade |
| --- | --- |
| [LakeAdapter.lean](LakeAdapter.lean), `targets` and `requestImports` | Lake resolves targets. The driver expands supported library facets to modules and waits for library prerequisites before it requests imports. It rejects unsupported target forms. |
| [compat/](compat/) and `describe` | The driver supports both combined and separate elaboration and code generation. The driver reads `allArts` from internal export information because the public facet can omit private artifacts. Lake supplies the paths. The driver writes direct import edges and a temporary descriptor for each module. |
| [lake.go](../go/cmd/cuenca-lake-tool/lake.go) | The driver substitutes tool paths in its copy of the installation record. The adapter matches a setup or archive filename to the descriptor, checks argument order and reads setup fields. It infers implicit outputs from module mode and the presence of `-c`. It interprets the two archive roots and keeps extraction local. |
| `recordArtifacts` | The head checks for undeclared writes. The driver enumerates the artifacts that the elaboration job returns, even if deferred code generation fails later. |
| `dispatch` and `runFrontend` | The driver requests Lake's output and archive facets and uses Lake's dependency hash, platform flag and cache writer. The normal output map includes compiled root modules. A retry can include restored root modules. Successful compiler invocations leave a marker to distinguish these cases. |

[main.go](../go/cmd/cuenca-lake-tool/main.go) forwards the original
arguments and the decoded action to the existing stub. It distinguishes
executor failures from compiler errors. The execution layer
[relocates setup files](../go/internal/stub/local_setup.go) and
[checks cache packs](../go/internal/worker/cache_outbox.go).

## How remote reuse stays independent of Lake

Suppose `B` imports `A`. Lake can compile `A` or restore `A.olean`.
Lake decides when `B` can use that artifact.
The [execution layer](../go/docs/WORKER-INPUT-CACHE.md) handles the rest.
If the worker produced the result that the head accepted, it already has
the right bytes. A new worker can fetch them from the head or an accepted
peer. A worker with an inherited copy checks it against a digest from the
head. The driver does not distinguish these cases.

This relies on the file staying immutable once Lake exposes it to dependent
jobs. A peer announcement conveys location only. It cannot release a job,
declare a trace valid or authorize publication.

The [head audit](../go/internal/buildrun/artifacts.go) is separate. The
compiler stub records writes. The driver also records declared elaboration
outputs before the build finishes. These include unchanged files, so this
journal is a superset of writes and cannot indicate which modules compiled.
Publication uses compiler success markers. The end-of-build scan uses
the filesystem change time to identify unexpected writes. Remote input
reuse has no change-time dependency.

## Where the adapter depends on Lake internals

Prefer public Lake APIs for target resolution, job submission and cache
writes. The adapter also needs three kinds of information.

- **Complete actions.** A command line alone omits implicit outputs.
  An executor needs the action's inputs, outputs, arguments, environment
  and working directory. The tool adapters supply the missing file data.
- **Import artifacts.** Transitive imports can require private oleans
  and deferred IR. The compatibility modules use internal export data
  to include the complete set.
- **Declared paths.** The head audit needs paths for restored outputs
  as well as new writes. The adapter enumerates the result fields.

If Lake exposes these directly, replace the corresponding inference in
the adapter. The scheduling and file transfer protocols can stay the same.

## Qualifying another release

Reuse the source and compile against each pin's own Lake. The compatibility
selection lives in [build.py](build.py). A successful link only checks the
types. In particular, a new implicit output might leave every flag unchanged.

- Run `go test ./cmd/cuenca-lake-tool` from `go/` for the supported action
  shapes. Compare those assumptions with the pin's Lake build actions.
- Exercise the [installed driver](README.md#test-an-installed-archive) on a
  small import graph with shared dependencies. Check cold, unchanged and
  single-module edits, private imports and deferred code generation where
  available. Check that stock `lake build --no-build` accepts the outputs.
- Pack a native map, restore into an empty workspace and check that a
  dependent can build with the restored files. Verify the audit covers
  restored outputs, a journal failure fails the build, and an unchanged run
  issues no remote jobs. Check that an existing stale file on a worker does
  not bypass content verification. Check a partial retry and stock Lake consumption of the map.
