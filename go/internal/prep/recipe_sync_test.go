package prep

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// sources drops Lake's build directories from a tree of sourceTree.
func sources(tree map[string]sourceEntry) map[string]sourceEntry {
	out := map[string]sourceEntry{}
	for name, entry := range tree {
		if !strings.Contains("/"+name, "/.lake/build/") {
			out[name] = entry
		}
	}
	return out
}

// A workspace that an earlier build left, at a new path, is brought to a
// later recipe. The result has the sources of a materialization from nothing,
// and Lake's own files stay.
func TestMaterializeBringsAnEarlierWorkspaceToTheRecipe(t *testing.T) {
	base, src, tc := fixture(t)
	dep := filepath.Join(base, "dep")
	put(t, filepath.Join(dep, "lakefile.toml"), "name = \"dep\"\n")
	put(t, filepath.Join(dep, "Dep.lean"), "def d := 1\n")
	put(t, filepath.Join(dep, "Gone.lean"), "def gone := 1\n")
	manifest, _ := json.Marshal(map[string]any{"version": "1.2.0", "packages": []any{map[string]any{"name": "dep", "type": "path", "dir": dep}}})
	put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
	put(t, filepath.Join(src, "Kept.lean"), "def kept := 1\n")
	put(t, filepath.Join(src, "Changed.lean"), "def changed := 1\n")
	put(t, filepath.Join(src, "Removed.lean"), "def removed := 1\n")
	put(t, filepath.Join(src, "Damaged.lean"), "def damaged := 1\n")
	put(t, filepath.Join(src, "Mode.lean"), "def mode := 1\n")
	put(t, filepath.Join(src, "only/Here.lean"), "def here := 1\n")
	put(t, filepath.Join(src, "WasDirectory.lean"), "def file := 1\n")
	if err := os.Symlink("Kept.lean", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	committedRepository(t, src)
	mirrors := filepath.Join(base, "mirrors")
	digest, data, _ := recipeArchive(t, src, filepath.Join(base, "first.tar"), tc)
	earlier := filepath.Join(base, "earlier")
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, earlier, tc, mirrors); err != nil {
		t.Fatal(err)
	}

	// What a build and its workspace manager leave in the tree.
	workspace := filepath.Join(earlier, "workspace")
	outputs := map[string]string{
		".lake/build/lib/Main.olean":                    "root output",
		".lake/packages/dep/.lake/build/lib/Dep.olean":  "dependency output",
		".lake/packages/dep/.lake/build/lib/Gone.olean": "output of a removed module",
	}
	for name, content := range outputs {
		put(t, filepath.Join(workspace, name), content)
	}
	put(t, filepath.Join(workspace, ".lake-cuenca-attempt"), "earlier-attempt\n")
	put(t, filepath.Join(earlier, "workspace.json"), "{}")
	put(t, filepath.Join(earlier, "leftover/file"), "not a source")
	put(t, filepath.Join(earlier, buildcontext.TemplateMaps, "maps.json"), "the maps of the last build")
	put(t, filepath.Join(earlier, buildcontext.TemplateMaps+".stage", "maps.json"), "an unfinished record")
	put(t, filepath.Join(workspace, "stray.txt"), "written by a build")
	put(t, filepath.Join(workspace, "stray/deep/file"), "written by a build")
	put(t, filepath.Join(workspace, ".git/config"), "not a source")
	// A directory where the recipe lists a file, and a file where the later
	// recipe needs a directory.
	if err := os.Remove(filepath.Join(workspace, "WasDirectory.lean")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(workspace, "WasDirectory.lean/inside"), "written by a build")
	put(t, filepath.Join(workspace, "new"), "written by a build")
	// Same size, other content: only the digest shows it.
	put(t, filepath.Join(workspace, "Damaged.lean"), "def damaged := 2\n")
	if err := os.Chmod(filepath.Join(workspace, "Mode.lean"), 0755); err != nil {
		t.Fatal(err)
	}
	past := time.Unix(1_000_000_000, 0)
	for _, name := range []string{"Kept.lean", "Changed.lean"} {
		if err := os.Chtimes(filepath.Join(workspace, name), past, past); err != nil {
			t.Fatal(err)
		}
	}

	// The later source: changed, removed and added files, a directory that
	// goes, and a link with a new target.
	put(t, filepath.Join(src, "Changed.lean"), "def changed := 2\n")
	put(t, filepath.Join(src, "Added.lean"), "def added := 1\n")
	put(t, filepath.Join(src, "new/Deep.lean"), "def deep := 1\n")
	put(t, filepath.Join(dep, "Dep.lean"), "def d := 2\n")
	for _, name := range []string{filepath.Join(src, "Removed.lean"), filepath.Join(src, "only"), filepath.Join(src, "link"), filepath.Join(dep, "Gone.lean")} {
		if err := os.RemoveAll(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("Added.lean", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	digest, data, _ = recipeArchive(t, src, filepath.Join(base, "second.tar"), tc)

	// A snapshot of a template has a new path.
	moved := filepath.Join(base, "moved")
	if err := os.Rename(earlier, moved); err != nil {
		t.Fatal(err)
	}
	c, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, moved, tc, mirrors)
	if err != nil {
		t.Fatal(err)
	}
	cold := filepath.Join(base, "cold")
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, cold, tc, mirrors); err != nil {
		t.Fatal(err)
	}
	workspace = filepath.Join(moved, "workspace")
	want, got := sourceTree(t, filepath.Join(cold, "workspace")), sources(sourceTree(t, workspace))
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("the synced sources differ from a materialization from nothing:\nwant %v\ngot  %v", want, got)
	}
	for name, content := range outputs {
		if b, err := os.ReadFile(filepath.Join(workspace, name)); err != nil || string(b) != content {
			t.Fatalf("Lake's file %s changed: %q %v", name, b, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(workspace, ".lake-cuenca-attempt")); err != nil || string(b) != "earlier-attempt\n" {
		t.Fatalf("the materializer changed an attempt marker: %q %v", b, err)
	}
	// Only the record of the last build's maps, the root package and the
	// packages file are at the top, and no directory without a source file
	// stays.
	if entries, err := os.ReadDir(moved); err != nil || len(entries) != 3 || entries[0].Name() != buildcontext.TemplateMaps || entries[1].Name() != "packages.json" || entries[2].Name() != "workspace" {
		t.Fatalf("top level after the sync: %v %v", entries, err)
	}
	if b, err := os.ReadFile(filepath.Join(moved, buildcontext.TemplateMaps, "maps.json")); err != nil || string(b) != "the maps of the last build" {
		t.Fatalf("the record of the last build's maps changed: %q %v", b, err)
	}
	for _, name := range []string{"stray", "only", ".git"} {
		if _, err := os.Lstat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
			t.Fatalf("%s stays after the sync: %v", name, err)
		}
	}
	// An equal file keeps its times; a changed file is written again.
	if st, err := os.Stat(filepath.Join(workspace, "Kept.lean")); err != nil || !st.ModTime().Equal(past) {
		t.Fatalf("an unchanged file was written again: %v %v", st.ModTime(), err)
	}
	if st, err := os.Stat(filepath.Join(workspace, "Changed.lean")); err != nil || st.ModTime().Equal(past) {
		t.Fatalf("a changed file kept its time: %v", err)
	}
	// Lake finds the dependency through the packages file, at the new path.
	packages, err := os.ReadFile(filepath.Join(moved, c.PackagesFile))
	if err != nil || !strings.Contains(string(packages), filepath.Join(moved, "workspace/.lake/packages/dep")) || strings.Contains(string(packages), earlier) {
		t.Fatalf("packages file after the move: %s %v", packages, err)
	}
	if coldPackages, _ := os.ReadFile(filepath.Join(cold, c.PackagesFile)); strings.ReplaceAll(string(coldPackages), cold, moved) != string(packages) {
		t.Fatalf("packages file differs from a materialization from nothing: %s", packages)
	}
}

// A tree whose package directory is a link is refused, so that the caller
// starts from nothing.
func TestMaterializeRefusesAnEarlierWorkspaceWithALinkedDirectory(t *testing.T) {
	base, src, tc := fixture(t)
	digest, data, _ := recipeArchive(t, src, filepath.Join(base, "recipe.tar"), tc)
	earlier := filepath.Join(base, "earlier")
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, earlier, tc, filepath.Join(base, "mirrors")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(earlier, "workspace"), filepath.Join(earlier, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(earlier, "workspace")); err != nil {
		t.Fatal(err)
	}
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, earlier, tc, filepath.Join(base, "mirrors")); err == nil {
		t.Fatal("a linked package directory was accepted")
	}
}
