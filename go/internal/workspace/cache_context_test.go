package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// The head's frozen profile keeps its project, sandbox and writable paths.
// The bundle that the workers receive names none of them. The catalog
// generation is part of the profile: the frozen profile, the head's evidence
// for the cache service, keeps it.
func TestFreezeKeepsTheHeadBuildContext(t *testing.T) {
	p := cacheProfileFixture(t, strings.Repeat("a", 64))
	p.Project = "tauceti"
	p.Sandbox = &buildcontext.LakeSandbox{Bubblewrap: "/opt/cuenca/bwrap", RootFS: "/opt/cuenca/rootfs"}
	p.Writable = []string{"/state/attempts/r-a1/result/tmp"}
	p.CatalogGeneration = strings.Repeat("7", 32)
	frozen, input, err := FreezeCachePreparation(p, []string{"+Main"}, filepath.Join(t.TempDir(), "frozen"))
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Project != "tauceti" || frozen.CatalogGeneration != p.CatalogGeneration || frozen.Sandbox == nil || *frozen.Sandbox != *p.Sandbox || len(frozen.Writable) != 1 || frozen.Writable[0] != p.Writable[0] {
		t.Fatalf("frozen profile lost the build context: %+v", frozen)
	}
	data, err := os.ReadFile(input.Location)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"tauceti", "/opt/cuenca", "/state/attempts", p.CatalogGeneration} {
		if strings.Contains(string(data), private) {
			t.Fatalf("the worker bundle names %s", private)
		}
	}
}
