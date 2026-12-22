// Package frontendtest connects the test suites' simulated Lake scripts
// to the driver protocol. No real toolchain is needed for these fixtures.
package frontendtest

import (
	"os"
	"path/filepath"
	"testing"
)

// Install forwards the v1 build command to the fixture's bin/lake.
func Install(t testing.TB, root string) {
	t.Helper()
	for rel, contents := range map[string]string{
		"share/cuenca/driver-v1": "1\n",
		"bin/cuenca-build-driver": `#!/bin/sh
set -eu
test "$3" = --
packages=$1
output=$2
shift 3
if test -n "$output"; then set -- -o "$output" "$@"; fi
set -- build "$@"
if test -n "$packages"; then set -- "--packages=$packages" "$@"; fi
exec "$(dirname "$0")/lake" "$@"
`,
	} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
}
