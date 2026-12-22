package buildcontext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A description of another format version is refused by its version, before
// a field of that format can give another error.
func TestDescriptionOfAnotherVersionIsRefused(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ content, version string }{
		{`{"version":2,"attempt_id":"s","native_cache":"x"}`, "version 2"},
		{`{"attempt_id":"s"}`, "version 0"},
	} {
		filename := filepath.Join(dir, Filename)
		if err := os.WriteFile(filename, []byte(c.content), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(filename)
		_, lock, acquireErr := Acquire(filename)
		if lock != nil {
			lock.Close()
		}
		for _, err := range []error{err, acquireErr} {
			for _, want := range []string{filename, c.version, "reads version 4"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("the error lacks %q: %v", want, err)
				}
			}
		}
	}
}

func TestNativeWritableDirectories(t *testing.T) {
	const lake = "/checkout/lean/.lake"
	const root = lake + "/build"
	const dep = lake + "/packages/dep/lean/.lake/build"
	c := Description{Workspace: "/checkout", LakeDir: lake, BuildDirectories: []string{root, dep}}
	if err := c.validateNativeLayout(); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range [][]string{
		{dep}, {root, "/checkout/.lake/build"}, {root, lake + "/packages/.lake/build"},
		{root, dep, lake + "/packages/dep/.lake/build"}, {root, lake + "/packages/dep/.git/.lake/build"},
	} {
		c.BuildDirectories = wrong
		if c.validateNativeLayout() == nil {
			t.Fatal("accepted", wrong)
		}
	}
}
