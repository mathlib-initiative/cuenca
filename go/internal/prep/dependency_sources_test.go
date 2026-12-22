package prep

import (
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func dependencyTestRecipe() Recipe {
	digest := func(s string) string { return strings.Repeat(s, 64) }
	return Recipe{
		Version: 1,
		Bundle:  Bundle{Version: 1, Packages: []Package{{Name: "dep", Config: "lakefile.toml", Manifest: "lake-manifest.json"}}},
		Files: []RecipeFile{
			{Path: "workspace/Main.lean", Mode: 0644, SHA256: digest("a")},
			{Path: "workspace/lakefile.toml", Mode: 0644, SHA256: digest("b")},
			{Path: "workspace/.lake/packages/dep/Dep.lean", Mode: 0644, SHA256: digest("c"), GitBlob: strings.Repeat("d", 40)},
			{Path: "workspace/.lake/packages/dep/lakefile.toml", Mode: 0644, SHA256: digest("e")},
			{Path: "workspace/.lake/packages/dep/Link.lean", Mode: 0777, Link: "Dep.lean"},
		},
	}
}

func TestDependencySourcesIgnoreRootAndTrackDependencies(t *testing.T) {
	base := dependencySources(dependencyTestRecipe())
	if !buildcontext.DigestValid(base) {
		t.Fatalf("invalid dependency identity %q", base)
	}
	same := map[string]func(*Recipe){
		"root content": func(r *Recipe) { r.Files[0].SHA256 = strings.Repeat("f", 64) },
		"root file": func(r *Recipe) {
			r.Files = append(r.Files, RecipeFile{Path: "workspace/New.lean", Mode: 0644, SHA256: strings.Repeat("f", 64)})
		},
		"dirty overlay": func(r *Recipe) { r.Files[2].GitBlob = "" }, // same bytes from an overlay instead of Git
		"file order":    func(r *Recipe) { r.Files[3], r.Files[4] = r.Files[4], r.Files[3] },
	}
	changed := map[string]func(*Recipe){
		"Git base": func(r *Recipe) {
			r.Bases = []Repository{{Prefix: "workspace/.lake/packages/dep", Commit: strings.Repeat("1", 40)}}
		},
		"dirty content": func(r *Recipe) { r.Files[2].SHA256 = strings.Repeat("f", 64) },
		"mode":          func(r *Recipe) { r.Files[3].Mode = 0755 },
		"link target":   func(r *Recipe) { r.Files[4].Link = "lakefile.toml" },
		"removed file":  func(r *Recipe) { r.Files = slices.Delete(r.Files, 3, 4) },
		"added file": func(r *Recipe) {
			r.Files = append(r.Files, RecipeFile{Path: "workspace/.lake/packages/dep/New.lean", Mode: 0644, SHA256: strings.Repeat("f", 64)})
		},
		"package config": func(r *Recipe) { r.Bundle.Packages[0].Config = "lakefile.lean" },
		"package name":   func(r *Recipe) { r.Bundle.Packages[0].Name = "other" },
		"another package": func(r *Recipe) {
			r.Bundle.Packages = append(r.Bundle.Packages, Package{Name: "more", Config: "lakefile.toml", Manifest: "lake-manifest.json"})
		},
	}
	for name, change := range same {
		r := dependencyTestRecipe()
		change(&r)
		if dependencySources(r) != base {
			t.Errorf("%s changed the dependency identity", name)
		}
	}
	for name, change := range changed {
		r := dependencyTestRecipe()
		change(&r)
		if dependencySources(r) == base {
			t.Errorf("%s kept the dependency identity", name)
		}
	}
}
