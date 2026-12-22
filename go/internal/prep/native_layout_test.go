package prep

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// All three origins are deliberately unreachable. A successful reconstruction
// must get its Git objects from the materializer's own mirrors.
func TestNativeSubdirectoryLayout(t *testing.T) {
	base, root, tc := fixture(t)
	mirrors := filepath.Join(base, "mirrors")
	p := filepath.Join(root, "lean")
	put(t, filepath.Join(p, "lean-toolchain"), "leanprover/lean4:v4.34.1\n")
	put(t, filepath.Join(p, "lakefile.toml"), "name = \"root\"\nfixedToolchain = true\n")
	put(t, filepath.Join(root, "sibling.txt"), "input\n")
	put(t, filepath.Join(root, ".gitignore"), ".lake/\n")
	if err := os.Remove(filepath.Join(root, "lake-manifest.json")); err != nil {
		t.Fatal(err)
	}
	deps := []map[string]any{}
	for _, d := range []struct{ name, url, sub string }{{"«dep-pkg»", pinnedDepURL, ""}, {"aux", pinnedAuxURL, "lean"}} {
		dir := filepath.Join(base, d.name)
		put(t, filepath.Join(dir, "parent.txt"), "source at checkout root")
		put(t, filepath.Join(dir, d.sub, "lakefile.toml"), "name = \""+diskName(d.name)+"\"\n")
		committedRepository(t, dir)
		seedMirror(t, mirrors, d.url, dir)
		entry := map[string]any{"name": d.name, "url": d.url, "type": "git", "inputRev": "main", "rev": gitOutput(t, dir, "rev-parse", "HEAD")}
		if d.sub != "" {
			entry["subDir"] = d.sub
		}
		deps = append(deps, entry)
	}
	manifest := map[string]any{"version": "1.3.0", "fixedToolchain": true, "packages": deps}
	data, _ := json.Marshal(manifest)
	put(t, filepath.Join(p, "lake-manifest.json"), string(data))
	committedRepository(t, root)
	seedMirror(t, mirrors, pinnedRootURL, root)
	pin := PinnedSource{Repository: pinnedRootURL, Commit: gitOutput(t, root, "rev-parse", "HEAD"), PackageDir: "lean"}
	r := pinnedRepos{base: base, mirrors: mirrors, want: pin}
	v, out, err := r.capture(t.Context(), t)
	if err != nil {
		t.Fatal(err)
	}
	if !v.FixedToolchain || len(v.Dependencies) != 2 || v.Dependencies[0].SubDir != "lean" {
		t.Fatalf("wrong lock: %+v", v)
	}
	pin.PackageDir = "."
	if _, err := VerifyPinnedOutput(out, pin); !errors.Is(err, ErrUnpinned) {
		t.Fatal("accepted a different root", err)
	}
	archive, err := os.ReadFile(filepath.Join(out, PinnedArchive))
	if err != nil {
		t.Fatal(err)
	}
	var patch bytes.Buffer
	if err := WritePatch(&patch, Patch{Version: PatchVersion, Base: pin.Commit, Files: []PatchFile{}, Deleted: []string{"lean/lake-manifest.json"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DerivePatched(archive, &patch); !errors.Is(err, ErrPatch) {
		t.Fatal("accepted a deleted lock", err)
	}
	dest := filepath.Join(base, "ready")
	lake := "workspace/lean/.lake"
	for range 2 {
		c, err := MaterializeRecipe(t.Context(), bytes.NewReader(archive), v.SHA256, dest, tc, mirrors)
		if err != nil {
			t.Fatal(err)
		}
		if c.PackagesFile != "" || c.Workspace != "workspace" || c.LakeDir != lake || !slices.Equal(c.BuildDirectories, []string{lake + "/build", lake + "/packages/aux/lean/.lake/build", lake + "/packages/dep-pkg/.lake/build"}) {
			t.Fatalf("wrong paths %+v", c)
		}
		for _, name := range []string{"workspace/sibling.txt", lake + "/packages/aux/parent.txt", lake + "/packages/dep-pkg/parent.txt"} {
			if _, err := os.Stat(filepath.Join(dest, name)); err != nil {
				t.Fatal(err)
			}
		}
		for _, dep := range deps {
			dir := filepath.Join(dest, lake, "packages", diskName(dep["name"].(string)))
			if gitOutput(t, dir, "remote", "get-url", "origin") != dep["url"] || gitOutput(t, dir, "rev-parse", "HEAD") != dep["rev"] {
				t.Fatal("lost dependency identity")
			}
			runGit(t, dir, "diff", "--exit-code", "HEAD")
			if _, err := os.Stat(filepath.Join(dir, ".git/objects/info/alternates")); !os.IsNotExist(err) {
				t.Fatal("linked to host mirror")
			}
		}
		for _, name := range []string{"config/stale", "package-overrides.json", "packages/stale/extra"} {
			file := filepath.Join(dest, lake, name)
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				t.Fatal("kept stale", name)
			}
			put(t, file, "stale")
		}
	}
	t.Run("host freeze", func(t *testing.T) {
		o, err := OpenRecipe(t.Context(), bytes.NewReader(archive), v.SHA256, tc, base)
		if err != nil {
			t.Fatal(err)
		}
		defer o.Close()
		workspace := filepath.Join(base, "isolated")
		if _, err := o.Materialize(t.Context(), workspace, mirrors); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(workspace, lake, "packages/aux")
		parent := filepath.Join(dir, "parent.txt")
		config := filepath.Join(dir, "lean/lakefile.toml")
		put(t, config, "name = \"aux\"\n# patched\n")
		generated := filepath.Join(dir, "lean/New.lean")
		put(t, generated, "def generated := 42\n")
		if err := os.Remove(parent); err != nil {
			t.Fatal(err)
		}
		var first, second bytes.Buffer
		for _, buf := range []*bytes.Buffer{&first, &second} {
			if err := o.Freeze(t.Context(), workspace, buf); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(first.Bytes(), second.Bytes()) {
			t.Fatal("non-deterministic recipe")
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(first.Bytes()))
		copyDir := filepath.Join(base, "derived")
		if _, err := MaterializeRecipe(t.Context(), &first, digest, copyDir, tc, mirrors); err != nil {
			t.Fatal(err)
		}
		restored := filepath.Join(copyDir, lake, "packages/aux")
		for _, file := range []string{"lean/New.lean", "lean/lakefile.toml"} {
			want, err := os.ReadFile(filepath.Join(dir, file))
			got, err2 := os.ReadFile(filepath.Join(restored, file))
			if err != nil || err2 != nil || !bytes.Equal(want, got) {
				t.Fatal("lost edit", file, err, err2)
			}
		}
		if _, err := os.Lstat(filepath.Join(restored, "parent.txt")); !os.IsNotExist(err) {
			t.Fatal("deletion lost")
		}
		refuse := func() {
			t.Helper()
			if err := o.Freeze(t.Context(), workspace, io.Discard); err == nil {
				t.Fatal("accepted unsafe source")
			}
		}
		if err := os.Link(generated, parent); err != nil {
			t.Fatal(err)
		}
		refuse()
		if err := os.Remove(parent); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../escape", parent); err != nil {
			t.Fatal(err)
		}
		refuse()
		if err := os.Remove(parent); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "lean"), filepath.Join(dir, "redirect")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("redirect", filepath.Join(dir, "lean")); err != nil {
			t.Fatal(err)
		}
		refuse()
	})
	for _, bad := range []string{"../evil", "a/.lake", "a/./b", "a//b", ".git", "/abs", "a\\b", ""} {
		deps[1]["subDir"] = bad
		body, _ := json.Marshal(manifest)
		if _, _, err := pinnedManifest(body); err == nil {
			t.Errorf("accepted subDir %q", bad)
		}
	}
	deps[1]["subDir"] = "lean"
	for _, bad := range []string{"«dep-pkg»", "«..»", "«.git»", "«.lake»", "«x/y»", "«aa\n»"} {
		deps[1]["name"] = bad
		body, _ := json.Marshal(manifest)
		if _, _, err := pinnedManifest(body); err == nil {
			t.Errorf("accepted name %q", bad)
		}
	}
}

func TestHostedFetchOrigins(t *testing.T) {
	for _, origin := range []string{"file:///repo", "https://127.0.0.1/o/r", "https://github.com.evil.invalid/o/r", "https://github.com:444/o/r", "https://github.com/o/r?next=bad", "https://github.com/o/r/../other"} {
		if _, err := publicFetchOptions(t.Context(), origin); !errors.Is(err, ErrUnpinned) {
			t.Errorf("not refused: %s", origin)
		}
	}
	for _, addr := range []string{"127.0.0.1", "10.79.0.10", "169.254.169.254", "100.64.0.1", "198.18.1.1", "::1"} {
		if publicAddress(netip.MustParseAddr(addr)) {
			t.Errorf("accepted %s", addr)
		}
	}
}
