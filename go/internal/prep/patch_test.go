package prep

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// A checkout with committed, staged, unstaged and untracked changes against
// its pinned base commit materializes, through its patch, as exactly its
// working tree, with the dependencies of the base.
func TestPatchedSourceMaterializesTheWorkingTree(t *testing.T) {
	r := pinnedFixture(t, nil)
	v, output, err := r.capture(t.Context(), t)
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(filepath.Join(output, PinnedArchive))
	if err != nil {
		t.Fatal(err)
	}
	// A checkout without changes has no patch.
	if _, _, err := LocalPatch(t.Context(), r.root, r.want.Commit); !errors.Is(err, ErrNoChanges) {
		t.Fatalf("a checkout without changes: %v", err)
	}
	put(t, filepath.Join(r.root, "lean-toolchain"), "test/lean:v2\n")
	put(t, filepath.Join(r.root, "Lib/C.lean"), "def libC := 6\n")
	runGit(t, r.root, "add", "Lib/C.lean")
	runGit(t, r.root, "-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qm", "local")
	put(t, filepath.Join(r.root, "Lib/A.lean"), "def libA := 40\n")
	put(t, filepath.Join(r.root, "Staged.lean"), "def staged := 7\n")
	runGit(t, r.root, "add", "Staged.lean")
	put(t, filepath.Join(r.root, "New/B.lean"), "def b := 5\n")
	if err := os.Chmod(filepath.Join(r.root, "New/B.lean"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.root, "tool.sh")); err != nil {
		t.Fatal(err)
	}

	top, commit, err := LocalBase(t.Context(), filepath.Join(r.root, "Lib"), r.want.Commit[:12], "origin")
	if err != nil || top != r.root || commit != r.want.Commit {
		t.Fatalf("base %s %s: %v", top, commit, err)
	}
	object, p, err := LocalPatch(t.Context(), top, commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 5 || !reflect.DeepEqual(p.Deleted, []string{"tool.sh"}) {
		t.Fatalf("patch %+v", p)
	}
	derived, _, err := DerivePatched(base, bytes.NewReader(object))
	if err != nil {
		t.Fatal(err)
	}
	if again, _, err := DerivePatched(base, bytes.NewReader(object)); err != nil || !bytes.Equal(again, derived) {
		t.Fatal("the same base and patch give other bytes", err)
	}
	sum := sha256.Sum256(derived)
	if hex.EncodeToString(sum[:]) == v.SHA256 {
		t.Fatal("the patched source has the base's identity")
	}
	dest := materialize(t, r.base, hex.EncodeToString(sum[:]), derived, r.tc)
	workspace := filepath.Join(dest, "workspace")
	if got, want := withoutGit(sourceTree(t, workspace)), withoutGit(sourceTree(t, r.root)); !reflect.DeepEqual(got, want) {
		t.Fatalf("the patched source differs from the working tree:\n got %v\nwant %v", got, want)
	}
	for _, name := range []string{"dep", "aux"} {
		got := withoutGit(sourceTree(t, filepath.Join(workspace, ".lake/packages", name)))
		if want := withoutGit(sourceTree(t, filepath.Join(r.base, name))); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s differs from its commit", name)
		}
	}

	// A file that the index deletes but that stays on disk is a change.
	runGit(t, r.root, "rm", "-q", "--cached", "Lib/A.lean")
	if _, p, err := LocalPatch(t.Context(), top, commit); err != nil || slices.Contains(p.Deleted, "Lib/A.lean") {
		t.Fatalf("index deletion of a file on disk: %+v %v", p, err)
	}
	runGit(t, r.root, "add", "Lib/A.lean")

	// A patch that does not apply to its base is refused before any build.
	refused := func(name string, change func()) {
		t.Helper()
		change()
		object, _, err := LocalPatch(t.Context(), top, commit)
		if err == nil {
			_, _, err = DerivePatched(base, bytes.NewReader(object))
		}
		if !errors.Is(err, ErrPatch) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// alias.lean links to Lib/A.lean.
	refused("link target", func() { os.Remove(filepath.Join(r.root, "Lib/A.lean")) })
	put(t, filepath.Join(r.root, "Lib/A.lean"), "def libA := 4\n")
	lakefile, err := os.ReadFile(filepath.Join(r.root, "lakefile.toml"))
	if err != nil {
		t.Fatal(err)
	}
	refused("root Lake configuration", func() { os.Remove(filepath.Join(r.root, "lakefile.toml")) })
	put(t, filepath.Join(r.root, "lakefile.toml"), string(lakefile))
	other := Patch{Version: PatchVersion, Base: gitOutput(t, r.dep, "rev-parse", "HEAD"), Files: []PatchFile{}, Deleted: []string{"tool.sh"}}
	var wrong bytes.Buffer
	if err := WritePatch(&wrong, other, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DerivePatched(base, &wrong); !errors.Is(err, ErrPatch) {
		t.Fatalf("another base: %v", err)
	}
	put(t, filepath.Join(r.root, "lake-manifest.json"), "{}\n")
	if _, _, err := LocalPatch(t.Context(), top, commit); err == nil {
		t.Fatal("a patch changed the manifest")
	}
}
