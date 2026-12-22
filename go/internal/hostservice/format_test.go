package hostservice

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// A host serves Git recipes only. A configuration that names another
// source format, or none, never serves.
func TestHostServiceRequiresGitRecipes(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(root, "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	service := func(format string) *Service {
		return &Service{Workspaces: workspaces, Execution: &hostexec.Manager{}, Sources: filepath.Join(root, "sources"), Role: testRole,
			Info: Info{SourceFormat: format, Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: strings.
				Repeat(
					"a",
					64), SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
				Directory: "/toolchain"}},
			}}
	}
	for _, format := range []string{"", "unknown-v1", "git-recipe-v1"} {
		if _, err := service(format).Handler(); err == nil {
			t.Errorf("source format %q accepted", format)
		}
	}
	if _, err := service("git-recipe-v2").Handler(); err != nil {
		t.Fatal(err)
	}
}
