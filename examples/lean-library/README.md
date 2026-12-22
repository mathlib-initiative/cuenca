# A Lean library for a first build

This project proves that the square of an even number plus another even
number is even. It has four modules and uses only the Lean distribution.

## Build locally with Lake

From this directory, run the following commands with Elan installed.

```sh
lake build Parity
lake build --no-build Parity
lake build +Parity.Add
```

The first command builds the library. The second checks that Lake can
reuse its outputs. The third selects just the addition module and its
imports.

```text
                  ┌─ Parity.Add ─┐
Parity.Basic ─────┤              ├─ Parity
                  └─ Parity.Mul ─┘
```

After `Parity.Basic` finishes, two workers can compile `Parity.Add` and
`Parity.Mul` concurrently. The last module needs both results.
Change the proof in `Parity/Add.lean` and build again. Lake decides
which outputs remain valid.

## Build on a cluster

Copy this directory without `.lake/` to a Git repository. Commit the Lean
sources, `lean-toolchain`, `lake-manifest.json` and `lakefile.toml`. Push
the commit. Ask the operator to add a [project policy](../../docs/operators/install.md#project-policy)
entry with ID `parity`, `package_dir` set to `.`, `prepare` set to `locked`
and the pinned Lean release installed. This library fits the
[Lake driver's supported targets](../../lake/README.md#contracts-and-limits).

From the registered checkout, use a [configured client](../../docs/users/getting-started.md).

```sh
commit=$(git rev-parse HEAD)
cuenca-client submit parity "$commit" --target Parity --follow
cuenca-client submit parity "$commit" --target +Parity.Add --follow
```

To compare installed frontends, submit the same commit and targets. Follow
the [operator procedure](../../docs/operators/operations.md#change-the-build-frontend)
between submissions. If Lake can reuse all the outputs, the build can finish
without running the compiler.
