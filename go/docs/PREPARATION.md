# Source preparation

`git-recipe-v2` is the only source format. `cuenca-prep capture` writes a
recipe: pinned repositories plus frozen file overlays. A workspace manager
reconstructs the recipe as a private workspace and writes the workspace
description ([WORKSPACE-MANAGER.md](WORKSPACE-MANAGER.md#workspace-description)).
Preparation does not change worker job RPCs or Lake's build graph.

## Recipe format

For each package with a committed repository and an `origin`, capture records
the repository URL, the exact HEAD commit and an optional package subdirectory.
It compares the selected files with the blobs of that commit. Unchanged files
become pinned blob references. New or changed files enter the archive as
complete replacements. The final file list records deletions; links and modes
are metadata. The recipe is a file delta, not a textual Git patch.

Packages without a commit or an origin carry all selected files as overlays.
Repository URLs use HTTPS, SSH or an absolute `file://` path. Credentials stay
outside the recipe. A `file://` URL must be accessible on every participant.

The archive SHA-256 identifies the complete recipe, including dependency metadata
and the expected final manifest. Every selected regular file
has an expected SHA-256, size and mode.

```mermaid
flowchart TD
    Source[Live root and resolved dependency sources] --> Capture[Capture pins, manifest and file overlays twice]
    Capture --> Archive[Frozen recipe archive and SHA-256]
    Archive --> Manager[Workspace manager on each participant]
    Manager --> VerifyArchive[Verify archive and selected compiler]
    VerifyArchive --> Mirror[Fetch pinned commits into the manager's mirrors]
    Mirror --> Stage[Write selected raw blobs and overlays into private staging]
    Stage --> VerifyFiles[Verify contents, modes, paths and links]
    VerifyFiles --> Ready[Write the workspace description and the ready record]
```

## Commands

Build the tools from `go/` with `go build -o /opt/cuenca/ ./cmd/...`. Use a
complete toolchain whose Lake supports `LAKE_WRAPPED_EXEC` for execution.
Capture needs no compiler and records no compiler identity.

### capture

Resolve dependencies with Lake first, or check out each locked Git package at
its manifest revision in `.lake/packages/NAME`. Capture reads the manifest and
the existing dependency checkouts. It does not run project configuration or
fetch dependencies. Resolve again when an edit changes the dependency graph.
Run capture from outside all selected source directories:

```sh
cuenca-prep capture --format git-recipe-v2 \
  --source /work/project --output /tmp/recipe.tar
```

Capture prints the recipe digest. Use it in a workspace spec or a build:

```sh
cuenca-workspace prepare --state /srv/cuenca --request /tmp/request.json
cuenca-build --state /srv/cuenca --result /tmp/build-result \
  --bundle /tmp/recipe.tar --digest "$DIGEST" --attempt-id "$ATTEMPT_ID" \
  --toolchain-root /opt/lean --cache-key "$CACHE_KEY" --toolchain-sha256 "$TOOLCHAIN_SHA256" --workers 2
```

The head and the worker hosts must agree on the source format, cache key
and toolchain archive digest. Authenticated host API uploads carry the archive
to worker hosts. A worker host fetches a commit that it lacks only from a
public GitHub origin.

### pinned

A host source preparation (`go/internal/preparation`) captures a pushed commit
in a sandbox with `cuenca-prep pinned --repository URL --commit SHA
--package-dir DIR --mirrors DIR --work DIR --output DIR
[--control DIR]`. It checks out the commit and its locked dependencies through
`prep.Checkout` and runs only Git and `cuenca-prep`, so no project code runs
during capture. The host reads the committed toolchain and manifest from the
package directory. A submitted patch can change the compiler before the host
selects its installed archive.
`CapturePinned` checks out at most 4 dependencies at the same time and writes
at most 128 MiB of raw Git evidence. The launcher reads only the exit status:
1 for an infrastructure error (another try can pass) and 2 when the commit is
not a pinned source (`prep.ErrUnpinned`). With `--control`, the command runs
the host preparation protocol and writes its outcome to `--output/done`. The
host verifies the output again.

The capture mirrors are separate from every mirror that a head or worker
materializes from, and the capture sandbox does not mount those mirrors. The
materializing mirror holds only objects that the trusted host fetched itself,
so a blob ID binds its content. The free-space loop of the host counts the
whole capture mirror directory as one candidate. It replaces the directory
with an empty one while no preparation runs
(`preparation.Store.CaptureMirrors`).

`cuenca-prep checkout --mirrors DIR --url URL --commit SHA --destination DIR`
makes the same private checkout from the command line.

### Offline Lake preparation

The installed policy selects the repository, package directory and mode.
A hosted capture requires a committed lock, full Git pins, standard Lake
directories and HTTPS origins. Network fetches use GitHub and refuse redirects.
Choose `.` for a package at the repository root. The checkout includes files
above a nested package. A patch uses repository-relative paths and cannot
replace the selected lock.

After verification the host reconstructs the source from its own mirrors.
It runs the embedded Lean loader with the selected toolchain in Bubblewrap.
The loader uses Lake's root elaborator and locked dependency resolver.
It checks the fixed-toolchain setting against the manifest. In `post_update`
mode it then invokes each package's hooks once in Lake order. In `locked`
mode it skips the hooks. The sandbox has a private network namespace and
fresh config state. The loader and the hooks can change dependency sources.
Git metadata, the root checkout and the toolchain stay read-only.

The host unit delegates memory and task control to the supervisor. Each
preparation runs both Lake commands in its own cgroup with a 4 GiB memory
limit and a 512-task limit. The temporary filesystems allow 1 GiB in
`/tmp`, 16 MiB in `/state` and 256 MiB in the package's `.lake/config`.
These allocations count toward the memory limit. Update the host unit
with the runtime. Without delegation, preparation fails before Lake starts.

The host checks the result with a fresh read-only `lake resolve-deps`.
It walks the dependency checkouts, rejects unsafe entries and encodes the
edits as overlays. No hook can supply its own recipe. The host records the
first digest for each combination of project, commit, layout, mode, patch,
runtime, recipe format and toolchain inventory. A different result from a
second cold preparation blocks reuse for that identity. The controller
reports a divergent recipe or a failed Lake command or hook as a source
failure. It keeps the diagnostic in the preparation log and stops retries.
Launch, storage and deadline failures remain infrastructure failures.

Each participant creates detached shallow Git checkouts with private objects,
the original origins and the pinned index. A dependency with a `subDir`
keeps its repository root at `.lake/packages/<directory>`. Its package and
build directory are below that subdirectory. Native builds run Lake from the
selected package and omit `--packages`. The head's Lake can write to the
private workspace. For example, it writes a `.hash` file beside a custom
target in a dependency checkout. Worker compiler sandboxes restrict writes
in the checkout to the declared build directories.

### build

`cuenca-prep build` runs Lake on a prepared head workspace:

```sh
export LAKE_DIST_COORDINATOR=coordinator:18000
export LAKE_WRAPPED_EXEC=/opt/cuenca/stub
cuenca-prep build --workspace-file /srv/cuenca/HANDLE/data/work/workspace.json -- Main
```

It runs the description's Lake in the workspace with the package overrides. It
sets the attempt and head-root variables, and applies the toolchain environment
policy. The remaining arguments go to `lake build`. Without
`LAKE_WRAPPED_EXEC`, it builds locally. It locks the head roots and holds the
use lock while Lake runs, so only one head build uses a workspace at a time.

## Capture behavior

Capture uses the root manifest's resolved dependency set. It supports manifest
versions 1.1.0, 1.2.0 and 1.3.0, Git checkouts (including `subDir`), direct
local path dependencies, and materialized copied path dependencies. It selects
the actual checkout contents, including dirty files. Direct path dependencies
can lie outside the root. For `copy: true`, capture uses the resolved copy.

In a Git worktree, capture selects tracked and non-ignored untracked files.
Tracked deletions stay deleted. Outside a worktree, a directory walk selects all
regular files and supported links. Install Git on the capture host to apply a
worktree's ignore rules. A copied path dependency gets Git selection only when
the copy has its own repository.

Capture decodes serialized Lean package names to locate dependencies. For
example, `«dep-pkg»` resolves to `.lake/packages/dep-pkg`. It rejects semantic
duplicate names and collisions between resolved directories. The recipe keeps
the serialized name. Disk paths use the decoded directory name.

Capture excludes `.git`, `.lake` and attempt markers in each package.
Dependencies under `.lake` are selected separately. Nested dependency
directories of local path captures use package overrides. Hosted capture
excludes symlinks in top-level `.agents`, `.beads` and `.claude` directories.
Those links can point outside the repository.

Regular files keep their permission bits (`0777`). Links must be relative and
stay inside their package. Preparation rejects links that replace a parent
directory, escape, dangle or form a cycle. Capture rejects Git submodules that
are not Lake dependencies, custom root `lakeDir` layouts and special files.
Empty directories are not captured. Code that reads an old absolute path or a
relocated dependency's former directory needs an adapter.

Capture reads the sources twice and publishes only identical results. It checks
file identity, size, mode and modification time around each read. This is
optimistic edit detection, not an atomic filesystem snapshot. A detected change
fails capture without output. Abrupt termination can leave a `.dist-capture-*`
file beside the output.

## Patched sources

A patch build (`go/internal/prep/patch.go`) sends a patch object: the added
or replaced files of the root package with their bytes, and the deleted
files, against a base commit ([patch builds](REQUEST-API.md#patch-builds)
has the transport and its bounds). `patch.json` has at most 1 MiB, and the base
is a 40-character commit. A patch changes or deletes at least one file, lists
its files and deletions in sorted order, and does not both change and delete a
path.
`prep.LocalBase` and `prep.LocalPatch` collect a patch on the caller's machine
with the caller's Git: the changes against the base, including untracked files
that Git does not ignore.

The host first prepares the pinned source of the base commit.
`prep.DerivePatched` then applies the patch to that verified recipe in trusted
host code, without a sandbox:

- A replaced file loses its Git blob and becomes an overlay with its size,
  mode and SHA-256. A new file is appended as an overlay. A deleted file
  leaves the file list. The overlays follow in the order of the final list.
- A patch cannot name a path under `.git` or `.lake`. It cannot name
  `lake-manifest.json`, so the dependencies stay those of the base. It can
  replace `lean-toolchain` but cannot delete it. Modes are 0644 or 0755; only
  regular files can be sent.
- The host refuses a patch in these cases:
  - Its base is not the source's commit.
  - It deletes a file that the base lacks.
  - It removes the target of a link.
  - It leaves the root package without `lakefile.lean` and `lakefile.toml`.
  - `Recipe.validate` refuses the patched list, for example because of a file
    below a path that stays a file.
- The same base and patch give the same bytes, so a later preparation gives
  the same source digest.

The result is an ordinary `git-recipe-v2` archive.

## Reconstruction

`prep.OpenRecipe` verifies the archive digest and metadata, then inspects the
selected compiler. It writes no source file. The opened recipe gives the
digests of the dependency sources and of the root Lake configuration, which the
workspace manager needs before it selects a template. `Materialize` then writes
the sources. `prep.MaterializeRecipe` does both steps.

`prep.MaterializePublicRecipe` is the form for a recipe that another machine
sent. The host service and hosted attempts use it. It fetches only from
`https://github.com/OWNER/REPOSITORY`. A commit that the mirror already has
needs no fetch; a commit of another origin that it lacks fails. A local
`cuenca-build` or `cuenca-workspace` can also use private, SSH and file
origins.

Preparation verifies the archive before it fetches repositories. It checks each
referenced blob against the pinned commit's tree and checks the reconstructed
contents against the final manifest. It reads raw Git blobs, so checkout
filters and `export-ignore` attributes cannot change selected sources. Worker
jobs run no Git checkout, configuration evaluation or source fetch. An invalid
overlay, an unavailable base or a content mismatch prevents readiness.

Each workspace manager keeps bare Git mirrors in `git-mirrors/` below its state
directory, one for each repository URL (named by the SHA-256 of the URL; a
64-hex commit makes a SHA-256 repository). A per-repository lease
(`<mirror>.lock`) guards each mirror: a fetch holds it exclusively, and a
reader holds it shared until it has copied its files. A fetch first removes
the Git lock files that a killed fetch left. A fetch and a hit set the time
of the mirror. The free-space loop of the host removes whole mirrors that
nobody holds and that nobody used since its listing, the mirror with the
oldest use first. Preparation fetches exact commits, shallow (`--depth=1`),
without submodules or automatic Git garbage collection. A warm mirror permits
preparation when its origin is unavailable. A cold mirror needs network access
or a reachable local origin.

Each mirror has one ref, `refs/cuenca/latest`. A fetch names the commit by its
object ID and moves the ref to it (`+COMMIT:refs/cuenca/latest`). The next
fetch offers that commit to the server, so a new commit transfers only the
objects that the mirror lacks. The ref is a negotiation hint only. A hit, which
is a commit that the mirror already has, needs no network and does not move the
ref. No reader resolves the ref: preparation reads commits, trees and blobs by
object ID. Each fetch stores one pack (`fetch.unpackLimit=1`), so a killed
fetch cannot leave a commit without its objects. Git moves the ref only after
the pack is complete. A mirror without the ref makes one fetch without a hint
and gets the ref there.

### An earlier workspace

The destination of a reconstruction can exist already: the workspace manager
gives a head workspace the snapshot of a [template](WORKSPACE-MANAGER.md#templates).
The reconstruction then brings that tree to the recipe:

- A listed file stays, with its times, when its type, mode, size and SHA-256
  are equal to the recipe. For a link, the mode and the target must be equal.
- The template lists, in `.cuenca-template-files.json`, the sources that the
  seal verified ([seal](WORKSPACE-MANAGER.md#seal)). The template is
  read-only. A file that this list and the recipe name with the same entry
  stays after a check of its type, mode, size or link target, without a read.
  The reconstruction reads and hashes each other file that stays.
- It writes every other listed file again, from the Git mirror or the overlay.
- It deletes each file that the recipe does not list, and each directory that
  is then empty.
- It preserves declared build outputs and ownership markers. Native
  workspaces discard stale Git state, configuration and package overrides.
  Lake checks the retained traces against the new sources.
- At the top level, it keeps only the root package and the directory
  `.cuenca-template-maps`, and rewrites the packages file for local captures.
  The directory is the record of the maps that the last build imported
  ([native cache](NATIVE_CACHE.md#templates)); it is not a source.
- It refuses a tree in which a package directory is a link.

The result has the same source files as a reconstruction into an empty
directory. A patched source is an ordinary recipe and needs no special step.
On an error, the workspace manager deletes the tree and reconstructs into an
empty directory.

The manager writes independent build files; it does not hard-link source
files to Git objects. Release removes the private workspace and keeps the
mirrors. The operator owns the retention of the workspace mirrors and disk
admission. Do not remove a mirror during preparation.

## Limits

- The archive and the expanded regular files each have an 8 GiB limit.
- The final manifest permits 1,000,000 entries and 256 MiB of metadata.
- Git tree and index listings stream under a 256 MiB limit per command.
- Overlay contents spool to disk.
- Fetches also need space for Git objects, so the archive size is not a disk
  budget.
