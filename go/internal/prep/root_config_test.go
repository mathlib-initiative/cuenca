package prep

import (
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// The root configuration digest changes with every change of lakefile.lean
// or lakefile.toml in the root package, and only with those. The dependency
// identity does not change with the root configuration.
func TestRootConfigurationTracksTheRootLakefiles(t *testing.T) {
	base := dependencyTestRecipe()
	digest := rootConfiguration(base)
	if !buildcontext.DigestValid(digest) {
		t.Fatalf("invalid root configuration identity %q", digest)
	}
	same := map[string]func(*Recipe){
		"root source": func(r *Recipe) { r.Files[0].SHA256 = strings.Repeat("f", 64) },
		"root file": func(r *Recipe) {
			r.Files = append(r.Files, RecipeFile{Path: "workspace/New.lean", Mode: 0644, SHA256: strings.Repeat("f", 64)})
		},
		"dependency config": func(r *Recipe) { r.Files[3].SHA256 = strings.Repeat("f", 64) },
		"dirty overlay":     func(r *Recipe) { r.Files[1].GitBlob = strings.Repeat("1", 40) },
		"file order":        func(r *Recipe) { r.Files[0], r.Files[1] = r.Files[1], r.Files[0] },
		"lakefile elsewhere": func(r *Recipe) {
			r.Files = append(r.Files, RecipeFile{Path: "workspace/sub/lakefile.lean", Mode: 0644, SHA256: strings.Repeat("f", 64)})
		},
	}
	// "toml bytes" covers a TOML library renamed from Old to New.
	changed := map[string]func(*Recipe){
		"toml bytes": func(r *Recipe) { r.Files[1].SHA256 = strings.Repeat("f", 64) },
		"toml size":  func(r *Recipe) { r.Files[1].Size = 7 },
		"toml mode":  func(r *Recipe) { r.Files[1].Mode = 0755 },
		"toml removed": func(r *Recipe) {
			r.Files = slices.Delete(r.Files, 1, 2)
			r.Files = append(r.Files, RecipeFile{Path: "workspace/lakefile.lean", Mode: 0644, SHA256: strings.Repeat("b", 64)})
		},
		"lean added": func(r *Recipe) {
			r.Files = append(r.Files, RecipeFile{Path: "workspace/lakefile.lean", Mode: 0644, SHA256: strings.Repeat("f", 64)})
		},
		"toml becomes a link": func(r *Recipe) {
			r.Files[1] = RecipeFile{Path: "workspace/lakefile.toml", Mode: 0777, Link: "config/lakefile.toml"}
			r.Files = append(r.Files, RecipeFile{Path: "workspace/config/lakefile.toml", Mode: 0644, SHA256: strings.Repeat("b", 64)})
		},
		"package directory": func(r *Recipe) {
			r.Bundle.PackageDir = "pkg"
			for i := range r.Files {
				r.Files[i].Path = strings.Replace(r.Files[i].Path, "workspace/", "workspace/pkg/", 1)
			}
		},
	}
	for name, change := range same {
		r := dependencyTestRecipe()
		change(&r)
		if got := rootConfiguration(r); got != digest {
			t.Errorf("%s changed the root configuration identity", name)
		}
	}
	for name, change := range changed {
		r := dependencyTestRecipe()
		change(&r)
		got := rootConfiguration(r)
		if !buildcontext.DigestValid(got) || got == digest {
			t.Errorf("%s: root configuration identity %q, want another valid one", name, got)
		}
		if name != "package directory" && dependencySources(r) != dependencySources(base) {
			t.Errorf("%s changed the dependency identity", name)
		}
	}
}

// Lean configuration and links can depend on other root files.
func TestConfigurationWithExternalInputs(t *testing.T) {
	for _, config := range []RecipeFile{
		{Path: "workspace/lakefile.lean", SHA256: strings.Repeat("b", 64)},
		{Path: "workspace/lakefile.toml", Link: "actual.toml"},
	} {
		r := dependencyTestRecipe()
		r.Files[1] = config
		before := rootConfiguration(r)
		for i, base := range r.Bases {
			if base.Prefix == pinnedRoot {
				r.Bases[i].Commit = strings.Repeat("7", 40)
				if rootConfiguration(r) == before {
					t.Fatal("root pin ignored")
				}
				r.Bases[i] = base
			}
		}
		r.Files[0].SHA256 = strings.Repeat("f", 64)
		if !buildcontext.DigestValid(before) || rootConfiguration(r) == before {
			t.Fatal(config.Path)
		}
	}
}
