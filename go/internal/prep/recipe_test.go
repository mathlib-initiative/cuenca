package prep

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

func committedRepository(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qm", "base")
	runGit(t, dir, "remote", "add", "origin", "file://"+filepath.ToSlash(dir))
}

func recipeArchive(t *testing.T, src, out, tc string) (string, []byte, Recipe) {
	t.Helper()
	digest, err := CaptureRecipe(t.Context(), src, out)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	var r Recipe
	if err := buildcontext.Decode(tr, &r); err != nil {
		t.Fatal(err)
	}
	return digest, data, r
}

// phaseCounts maps each recorded step to its count; durations vary.
func phaseCounts(p *diaglog.PhaseTimes) map[string]int {
	counts := map[string]int{}
	for _, s := range p.List() {
		if s.Seconds < 0 {
			counts["negative "+s.Name] = s.Count
			continue
		}
		counts[s.Name] = s.Count
	}
	return counts
}

type sourceEntry struct {
	Mode os.FileMode
	Data string
	Link string
}

func sourceTree(t *testing.T, root string) map[string]sourceEntry {
	t.Helper()
	entries := map[string]sourceEntry{}
	err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		if d.Name() == ".lake-cuenca-attempt" {
			return nil
		}
		st, err := os.Lstat(name)
		if err != nil {
			return err
		}
		entry := sourceEntry{Mode: st.Mode()}
		if st.Mode()&os.ModeSymlink != 0 {
			entry.Link, err = os.Readlink(name)
		} else {
			var data []byte
			data, err = os.ReadFile(name)
			entry.Data = string(data)
		}
		entries[filepath.ToSlash(rel)] = entry
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestRecipeMatchesFullSnapshotWithDirtySources(t *testing.T) {
	base, src, tc := fixture(t)
	depRepo := filepath.Join(base, "dependency")
	dep := filepath.Join(depRepo, "library")
	put(t, filepath.Join(dep, "lakefile.toml"), "name = \"dep\"\n")
	put(t, filepath.Join(dep, "Dep.lean"), "def d := 1\n")
	put(t, filepath.Join(depRepo, "outside.txt"), "outside the selected package\n")
	committedRepository(t, depRepo)
	manifest, _ := json.Marshal(map[string]any{"version": "1.2.0", "packages": []any{map[string]any{"name": "dep", "type": "path", "dir": dep}}})
	put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
	stable := strings.Repeat("stable source\n", 10000)
	put(t, filepath.Join(src, "stable.txt"), stable)
	put(t, filepath.Join(src, ".gitattributes"), "stable.txt export-ignore\n")
	put(t, filepath.Join(src, "deleted.txt"), "delete this\n")
	put(t, filepath.Join(src, "staged.txt"), "base\n")
	put(t, filepath.Join(src, ".gitignore"), ".lake/\nignored.txt\n")
	put(t, filepath.Join(src, "asset.bin"), "\x00\x01old\xff")
	committedRepository(t, src)
	put(t, filepath.Join(src, "Main.lean"), "def x := 7\n")
	put(t, filepath.Join(src, "staged.txt"), "staged edit\n")
	runGit(t, src, "add", "staged.txt")
	put(t, filepath.Join(src, "staged.txt"), "staged plus unstaged edit\n")
	put(t, filepath.Join(src, "asset.bin"), "\x00\xffnew\x01")
	put(t, filepath.Join(src, "untracked.txt"), "untracked input\n")
	put(t, filepath.Join(src, "ignored.txt"), "omit this\n")
	put(t, filepath.Join(src, ".lake/build/stale.olean"), "omit generated output\n")
	if err := os.Chmod(filepath.Join(src, "stable.txt"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("stable.txt", filepath.Join(src, "asset-link")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dep, "Dep.lean"), "def d := 9\n")
	digest, data, r := recipeArchive(t, src, filepath.Join(base, "recipe.tar"), tc)
	if len(data)*5 >= len(stable) {
		t.Fatalf("unchanged bytes entered the recipe: recipe=%d unchanged=%d", len(data), len(stable))
	}
	// The selected sources at the capture: every file of the root package
	// except Git's, Lake's and ignored ones, and the dependency's files.
	want := map[string]sourceEntry{}
	for name, entry := range sourceTree(t, src) {
		if !strings.HasPrefix(name, ".git/") && !strings.HasPrefix(name, ".lake/") && name != "ignored.txt" {
			want[name] = entry
		}
	}
	for name, entry := range sourceTree(t, dep) {
		want[".lake/packages/dep/"+name] = entry
	}
	if len(r.Bases) != 2 || r.Bases[1].Subdir != "library" {
		t.Fatalf("lost dependency base or subdirectory: %+v", r.Bases)
	}
	// Later editor changes must not affect the frozen overlay. Git HEAD may also
	// advance: the preparation still selects the captured commit.
	put(t, filepath.Join(src, "Main.lean"), "def x := 999\n")
	runGit(t, src, "add", ".")
	runGit(t, src, "-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qm", "later")
	recipeDir := filepath.Join(base, "recipe")
	cold := &diaglog.PhaseTimes{}
	c, err := MaterializeRecipe(diaglog.WithPhaseTimes(t.Context(), cold), bytes.NewReader(data), digest, recipeDir, tc, filepath.Join(base, "mirrors"))
	if err != nil {
		t.Fatal(err)
	}
	// Both bases are new to the mirrors: one fetch each, then the copies.
	if got := phaseCounts(cold); !reflect.DeepEqual(got, map[string]int{"source_receive": 1, "git_fetch": 2, "git_mirror": 2, "git_tree": 2, "git_copy": 2, "overlay": 1, "finish": 1}) {
		t.Fatalf("cold materialization steps: %v", got)
	}
	if c.DependencySourcesSHA256 != dependencySources(r) || !buildcontext.DigestValid(c.DependencySourcesSHA256) {
		t.Fatalf("description lacks the dependency identity: %q", c.DependencySourcesSHA256)
	}
	if got := sourceTree(t, filepath.Join(recipeDir, "workspace")); !reflect.DeepEqual(want, got) {
		t.Fatalf("recipe differs from the captured source tree:\nwant %v\ngot  %v", want, got)
	}
	// Existing mirrors must allow a new build after the origin goes offline.
	if err := os.Rename(src, src+"-offline"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(depRepo, depRepo+"-offline"); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(base, "second")
	warm := &diaglog.PhaseTimes{}
	if _, err := MaterializeRecipe(diaglog.WithPhaseTimes(t.Context(), warm), bytes.NewReader(data), digest, second, tc, filepath.Join(base, "mirrors")); err != nil {
		t.Fatal("warm mirror tried to fetch an offline origin", err)
	}
	if got := phaseCounts(warm); got["git_fetch"] != 0 || got["git_mirror"] != 2 || got["git_copy"] != 2 {
		t.Fatalf("warm materialization steps: %v", got)
	}
	if !reflect.DeepEqual(sourceTree(t, filepath.Join(recipeDir, "workspace")), sourceTree(t, filepath.Join(second, "workspace"))) {
		t.Fatal("warm mirror changed sources")
	}
	// A recipe from another machine reaches no local origin.
	if err := os.Rename(src+"-offline", src); err != nil {
		t.Fatal(err)
	}
	refused := filepath.Join(base, "refused")
	if _, err := MaterializePublicRecipe(t.Context(), bytes.NewReader(data), digest, refused, tc, filepath.Join(base, "public-mirrors")); !errors.Is(err, ErrUnpinned) {
		t.Fatalf("a recipe from another machine used a local origin: %v", err)
	}
	if _, err := os.Stat(refused); !os.IsNotExist(err) {
		t.Fatal("a refused recipe left a workspace")
	}
}

func TestRecipePlainPackageAndInterruptedCapture(t *testing.T) {
	base, src, tc := fixture(t)
	digest, data, r := recipeArchive(t, src, filepath.Join(base, "recipe.tar"), tc)
	if r.Bases[0].URL != "" {
		t.Fatal("plain package acquired a repository")
	}
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, filepath.Join(base, "ready"), tc, filepath.Join(base, "mirrors")); err != nil {
		t.Fatal(err)
	}
	if _, err := MaterializePublicRecipe(t.Context(), bytes.NewReader(data), digest, filepath.Join(base, "public"), tc, filepath.Join(base, "mirrors")); err != nil {
		t.Fatal("a recipe without Git bases needs no origin", err)
	}
	_, err := captureUsing(t.Context(), src, filepath.Join(base, "changed.tar"), func() {
		put(t, filepath.Join(src, "Main.lean"), "def x := 2\n")
	}, captureRecipePass)
	if !errors.Is(err, ErrChanged) {
		t.Fatal("accepted a changing source tree", err)
	}
	if _, err := os.Stat(filepath.Join(base, "changed.tar")); !os.IsNotExist(err) {
		t.Fatal("published a changing capture")
	}
}

func TestRecipeRejectsInvalidGitReferences(t *testing.T) {
	base, src, tc := fixture(t)
	committedRepository(t, src)
	_, data, _ := recipeArchive(t, src, filepath.Join(base, "recipe.tar"), tc)
	for name, edit := range map[string]func(*Recipe){
		"blob-outside-tree": func(r *Recipe) { r.Files[0].GitBlob = strings.Repeat("0", 40) },
		"wrong-content":     func(r *Recipe) { r.Files[0].SHA256 = strings.Repeat("0", 64) },
		"wrong-size":        func(r *Recipe) { r.Files[0].Size++ },
		"wrong-commit":      func(r *Recipe) { r.Bases[0].Commit = strings.Repeat("0", 40) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := rewriteRecipe(t, data, edit)
			h := sha256.Sum256(bad)
			dest := filepath.Join(base, name)
			if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(bad), hex.EncodeToString(h[:]), dest, tc, filepath.Join(base, "mirrors")); err == nil {
				t.Fatal("accepted incorrect pinned Git contents")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("invalid Git references retained a workspace")
			}
		})
	}
}

func rewriteRecipe(t *testing.T, data []byte, edit func(*Recipe)) []byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	var r Recipe
	if err := buildcontext.Decode(tr, &r); err != nil {
		t.Fatal(err)
	}
	edit(&r)
	meta, _ := json.Marshal(r)
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	_ = tw.WriteHeader(&tar.Header{Name: recipeFile, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(meta))})
	_, _ = tw.Write(meta)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestRecipeRejectsWrongContentsAndUnsafeMetadata(t *testing.T) {
	base, src, tc := fixture(t)
	_, data, _ := recipeArchive(t, src, filepath.Join(base, "recipe.tar"), tc)
	for name, edit := range map[string]func(*Recipe){
		"hash":      func(r *Recipe) { r.Files[0].SHA256 = strings.Repeat("0", 64) },
		"escape":    func(r *Recipe) { r.Files[0].Path = "workspace/../escape" },
		"duplicate": func(r *Recipe) { r.Files = append(r.Files, r.Files[0]) },
		"ancestor":  func(r *Recipe) { r.Files[1].Path = r.Files[0].Path + "/child" },
		"link":      func(r *Recipe) { r.Files[0] = RecipeFile{Path: r.Files[0].Path, Mode: 0777, Link: "../outside"} },
		"protocol":  func(r *Recipe) { r.Bases[0].URL = "ext::unexpected"; r.Bases[0].Commit = strings.Repeat("a", 40) },
		"budget":    func(r *Recipe) { r.Files[0].Size = MaxArchive + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := rewriteRecipe(t, data, edit)
			h := sha256.Sum256(bad)
			dest := filepath.Join(base, "bad-"+name)
			if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(bad), hex.EncodeToString(h[:]), dest, tc, filepath.Join(base, "mirrors")); err == nil {
				t.Fatal("accepted invalid recipe")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("failed reconstruction retained a workspace")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h := sha256.Sum256(data)
	if _, err := MaterializeRecipe(ctx, bytes.NewReader(data), hex.EncodeToString(h[:]), filepath.Join(base, "canceled"), tc, filepath.Join(base, "mirrors")); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled preparation continued", err)
	}
}
