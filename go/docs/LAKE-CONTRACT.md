# Lake execution contract

Lake resolves dependencies, constructs tool commands and checks traces.
The build frontend passes the executor a schema 2 manifest and schema 1 closure
nodes. The stub selects a worker through the coordinator, installs the
outputs on the head and returns the tool result.

## Dispatch

### Lake driver

The [Lake driver](../../lake/Driver.lean) uses Lake jobs to order work.
[LakeAdapter.lean](../../lake/LakeAdapter.lean) writes the import nodes
and module descriptors. It sets the tool paths in a private copy of
Lake's installation record. The [tool adapter](../cmd/cuenca-lake-tool/lake.go)
reads the tool arguments and descriptor, declares implicit outputs and
calls the stub. The original compiler stays in the toolchain.
Archive extraction runs on the head. See [Lake integration](../../lake/SEMANTICS.md)
for the release-specific assumptions.

The head sets `LAKE_WRAPPED_EXEC` to the stub's absolute path. The tool adapter
writes a temporary JSON manifest in the [attempt scratch directory](BUILDS.md#temporary-files),
passes its path as the only argument to the stub, forwards diagnostics
and removes the manifest after the child exits. The tool adapter records a
bridge failure as an executor fault.

## Manifest JSON

The tool adapter writes a compact manifest. `inputs` lists only
the job's own files, and `closure` names the module's closure node in place of
the import artifacts. This example elaboration manifest uses absolute
paths. The tool adapter leaves `cwd` unset.

```json
{
  "schema_version": 2,
  "job_id": "example_Example.Util",
  "cmd": "/opt/lean/bin/lean",
  "args": ["..."],
  "env": {"LEAN_PATH": "..."},
  "cwd": null,
  "inputs": ["/head/workspace/Example/Util.lean", "/head/workspace/.lake/build/ir/Example/Util.setup.json"],
  "closure": "/head/workspace/.lake/dist/closures/example/Example/Util.json",
  "fill_setup": false,
  "outputs": ["..."]
}
```

A real manifest's artifact lists depend on its module, imports, and requested
facets.

| Field | Meaning |
| --- | --- |
| `job_id` | Label for the invocation: `<package>_<module>`. Deferred compilation appends `:leanir`; a native pack job has `:ltar`. |
| `cmd`, `args` | The executable and argument strings from Lake's process recipe. |
| `env` | Environment assignments, overlaid on the executor's captured base environment. |
| `cwd` | Optional working directory. Cuenca defaults an omitted, null, or empty value to the package directory ([path roots](SPEC.md#3-path-roots)). |
| `inputs` | The job's own files that Lake declares as inputs before dispatch. |
| `closure` | The head path of the module's closure node. |
| `fill_setup` | Whether the executor fills the setup file's `importArts` from the closure expansion. |
| `outputs` | Files Lake expects after successful execution. |

The stub (`stub.ManifestSchema`) rejects:

- unknown fields, trailing JSON values, an empty `cmd`, and a
  `schema_version` other than 2;
- a missing `closure`, a closure path outside `lake_dir` or with `..`
  segments, a node that cannot be read, a node path outside `lake_dir`, and a
  node schema other than 1 (`closure.NodeSchema`);
- `fill_setup: true` without a setup-file input.

The head sets `LAKE_DIST_SCHEMA=2`. The stub refuses a nonempty value
other than 2. The manifest carries a map of environment assignments.
Compiler jobs pass `LEAN_PATH`. The tool adapter preserves the tool arguments
and supplies absolute file paths and the absolute compiler path. The
worker translates those paths [to its roots](SPEC.md#3-path-roots).

## Closure nodes

`closure` is the head path of the module's closure node. The driver writes
`.lake/dist/closures/<package>/<Module/Path>.json` in the module's package
before submitting the corresponding Lake job.
A node lists the module's direct workspace imports with their full artifact
sets and their own nodes, sorted by module name:

```json
{"imports":[{"arts":[["/head/.../Mathlib/Init.olean","/head/.../Init.olean.server","/head/.../Init.olean.private"],["/head/.../Init.ir.sig","/head/.../Init.ir"]],"module":"Mathlib.Init","node":"/head/workspace/.lake/dist/closures/mathlib/Mathlib/Init.json"}],"schema":1}
```

The transitive expansion of a node equals the module's full transitive import
artifact set. The driver publishes changed nodes by atomic rename.
The stub and worker validate paths under the transfer root. Dependency
nodes are available before dispatch because the driver waits for each
imported module's Lake job.

## Declared files

The tool adapter sends the setup file and Lean source as direct inputs. The
closure supplies transitive import artifacts, including those required to
load non-exported references. The Lake driver always sets `fill_setup`
to false. The worker translates the complete setup produced by Lake.
See [Precheck](SPEC.md#53-precheckprecheckreq--precheckresp).

The tool adapter uses the module descriptor and setup to declare `.olean`,
`.ilean` and the applicable `.olean.server`, `.olean.private`, `.c`,
`.ir.sig` and `.ir` outputs. A deferred `:leanir` job uses the module's
olean files and setup and produces `.ir`, `.ir.sig` and `.c`. A `:ltar`
job uses an empty closure and packs the finalized trace and artifacts.
The [tool adapter](../cmd/cuenca-lake-tool/lake.go) checks supported
argument shapes.

Setup files are inputs. Lake writes them before dispatch and keeps them out of
its output lists. For a separate worker filesystem, Cuenca uploads them for
each invocation and translates their JSON paths; they stay out of peer
discovery ([SPEC.md](SPEC.md#44-announceannouncereq--announceresp)). A job on
the head worker reads the original setup directly.

Declared inputs are not a complete filesystem read set. `include_str`,
metaprogram I/O, and environment-dependent reads can access other files. The
preparer must include required source assets, and the deployment must supply
other required resources. The tool adapter does not discover such reads at runtime.

Lake resolves module-system setup values. The worker treats a setup file as JSON
data: it streams the full file and translates its paths within the limits of
[SPEC.md](SPEC.md#6-blob-endpoints-http2-cleartext).

## Deployment roots and builds

The stub adds deployment roots and the attempt ID to its protobuf request;
these fields are absent from Lake JSON.

| Root | Stub derivation |
| --- | --- |
| `workspace` | `LAKE_DIST_HEAD_WORKSPACE`, or the stub's startup directory. |
| `lake_dir` (protocol field `lake_home`) | `LAKE_DIST_HEAD_LAKE_DIR`, or `<workspace>/.lake`. |
| `toolchain` | `dirname(cmd)`. |
| `toolchain_root` | The parent of `toolchain`. |

For a native checkout the workspace is the complete repository. For example,
a project with `package_dir` set to `lean` starts Lake in `<workspace>/lean`
and uses `<workspace>/lean/.lake` as its Lake directory. A dependency
checkout keeps its full Git tree even if its package uses a subdirectory.

Stub configuration captures the workspace and Lake directory roots at startup
and resolves symlinks when possible. Toolchain roots come from each manifest's
absolute executable path. The worker translates these roots in commands,
arguments, environment values, explicit working directories, and setup-file
JSON ([SPEC.md](SPEC.md#3-path-roots)).

The stub reads the attempt ID from `LAKE_DIST_ATTEMPT`, which the head's Lake
receives from its workspace description, together with `LAKE_DIST_HEAD_WORKSPACE`
and `LAKE_DIST_HEAD_LAKE_DIR`. Each build uses one prepared source object;
dirty and untracked files are valid inputs, and a Git commit is optional.
Separate builds need separate worker processes and writable roots. Prepare
a new build for changed sources. The coordinator routes by attempt ID; the
workspace manager makes sure that participants use matching source objects. See
[WORKSPACE-MANAGER.md](WORKSPACE-MANAGER.md) and [BUILDS.md](BUILDS.md).

Every workspace description disables Lake's artifact cache. A native cache
profile turns it on for the head's Lake only ([NATIVE_CACHE.md](NATIVE_CACHE.md)).

## Results

A successful stub invocation must put every declared output at its head-side path
before it returns. Lake then performs its normal trace and artifact processing.
[Output acceptance](SPEC.md#56-acceptoutputs) only identifies the winning
execution for worker reuse. It does not change Lake's success criteria.

Lake saves the job log in the module trace. The stub forwards stdout and
stderr only once, from the final try. It waits for output downloads and
journal writes before it forwards diagnostics. It preserves compiler stdout
without prefixes because Lake parses JSON diagnostics from it.

The worker logs a memory retry in its own log. A second memory failure,
a signal or a final executor error can add an explanation to stderr.
The stub sends its own log records to stderr only on an executor fault.
See [Logging and observability](SPEC.md#11-logging-and-observability).

The stub's exit code is the compiler's exit code, 128 plus the signal number
for a compiler that a signal ended, or 71 for an infrastructure failure after
up to three tries ([SPEC.md](SPEC.md#81-exit-codes)). A signal does not prove a source
error. The runner's output handling, diagnostic limits and retry policy are in
[SPEC.md](SPEC.md#55-runrunreq--runresp). These policies belong to Cuenca. The
stub, the coordinator and the workers of a build come from one Cuenca
revision: the build compares its revision with that of each worker host.

## Build and qualify the Lake driver

Follow the [Lake driver guide](../../lake/README.md) for packaging and installed tests.
