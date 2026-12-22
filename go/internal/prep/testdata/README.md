# Lake package name oracle

`package-names.json` contains 159 results from Lean's JSON name decoder and
`Name.toString false`. Cases include quoted components, numeric names, aliases,
invalid syntax and identifier range boundaries. The Go tests
(`package_name_test.go`) use this fixture without a Lean installation.

`PackageNames.lean` produced the results. It reads one JSON string per line and
emits the decoded result. Run it with a complete Lean toolchain:
`lean --run PackageNames.lean`. Compare results as JSON objects; key order is
not significant.
