package prep

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	pinnedRootURL = "https://example.invalid/owner/root.git"
	pinnedDepURL  = "https://example.invalid/owner/dep.git"
	pinnedAuxURL  = "https://example.invalid/owner/aux"
)

type pinnedRepos struct {
	base, root, dep, aux, mirrors, tc string
	want                              PinnedSource
}

// seedMirror stores a local repository's commits in the mirror of url, as
// a fetch from url would. Checkout then needs no network.
func seedMirror(t *testing.T, mirrors, url, repo string) {
	t.Helper()
	key := sha256.Sum256([]byte(url))
	name := filepath.Join(mirrors, hex.EncodeToString(key[:]))
	if err := os.MkdirAll(mirrors, 0700); err != nil {
		t.Fatal(err)
	}
	runGit(t, mirrors, "init", "--bare", "-q", name)
	runGit(t, name, "fetch", "-q", repo, "+HEAD:"+mirrorRef)
}

// pinnedFixture commits a root project with two locked Git dependencies and
// seeds their HTTPS mirrors. edit may change the files and the manifest
// entries before the commits.
func pinnedFixture(t *testing.T, edit func(r *pinnedRepos, packages []map[string]any)) pinnedRepos {
	t.Helper()
	base, root, tc := fixture(t)
	r := pinnedRepos{base: base, root: root, dep: filepath.Join(base, "dep"), aux: filepath.Join(base, "aux"), mirrors: filepath.Join(base, "mirrors"), tc: tc}
	put(t, filepath.Join(r.dep, "lakefile.lean"), "-- dep\n")
	put(t, filepath.Join(r.dep, "Dep.lean"), "def d := 1\n")
	put(t, filepath.Join(r.dep, "Dep/Inner.lean"), "def inner := 2\n")
	put(t, filepath.Join(r.aux, "lakefile.toml"), "name = \"aux\"\n")
	put(t, filepath.Join(r.aux, "Aux.lean"), "def a := 3\n")
	put(t, filepath.Join(root, "lean-toolchain"), "test/lean:v1\n")
	put(t, filepath.Join(root, ".gitignore"), ".lake/\n")
	put(t, filepath.Join(root, "Lib/A.lean"), "def libA := 4\n")
	put(t, filepath.Join(root, "tool.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(root, "tool.sh"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("Lib/A.lean", filepath.Join(root, "alias.lean")); err != nil {
		t.Fatal(err)
	}
	committedRepository(t, r.dep)
	committedRepository(t, r.aux)
	packages := []map[string]any{
		{"name": "dep", "type": "git", "url": pinnedDepURL, "rev": gitOutput(t, r.dep, "rev-parse", "HEAD"), "subDir": nil, "inputRev": "main", "inherited": false, "configFile": "lakefile.lean", "manifestFile": "lake-manifest.json", "scope": ""},
		{"name": "aux", "type": "git", "url": pinnedAuxURL, "rev": gitOutput(t, r.aux, "rev-parse", "HEAD"), "inherited": true},
	}
	r.want = PinnedSource{Repository: pinnedRootURL, Toolchain: "test/lean:v1"}
	if edit != nil {
		edit(&r, packages)
	}
	manifest, err := json.Marshal(map[string]any{"version": "1.1.0", "name": "root", "lakeDir": ".lake", "packagesDir": ".lake/packages", "packages": packages})
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "lake-manifest.json"), string(manifest))
	committedRepository(t, root)
	if r.want.Commit == "" {
		r.want.Commit = gitOutput(t, root, "rev-parse", "HEAD")
	}
	seedMirror(t, r.mirrors, pinnedRootURL, root)
	seedMirror(t, r.mirrors, pinnedDepURL, r.dep)
	seedMirror(t, r.mirrors, pinnedAuxURL, r.aux)
	return r
}

func (r pinnedRepos) capture(ctx context.Context, t *testing.T) (VerifiedSource, string, error) {
	t.Helper()
	work, output := filepath.Join(r.base, "work"), filepath.Join(r.base, "out")
	for _, dir := range []string{work, output} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	var log bytes.Buffer
	v, err := CapturePinned(ctx, PinnedCapture{Source: r.want, Mirrors: r.mirrors, Work: work, Output: output, Log: &log})
	if err == nil && !strings.Contains(log.String(), "cuenca-capture phase=dependencies seconds=") {
		t.Fatalf("capture log lacks its phases:\n%s", log.String())
	}
	return v, output, err
}

// withoutGit drops Git's and Lake's own directories from a source tree.
func withoutGit(files map[string]sourceEntry) map[string]sourceEntry {
	for name := range files {
		if strings.HasPrefix(name, ".git/") || strings.HasPrefix(name, ".lake/") {
			delete(files, name)
		}
	}
	return files
}

func TestPinnedCaptureMaterializesExactCommit(t *testing.T) {
	r := pinnedFixture(t, nil)
	v, output, err := r.capture(t.Context(), t)
	if err != nil {
		t.Fatal(err)
	}
	wantDeps := []PinnedDependency{
		{Name: "aux", URL: pinnedAuxURL, Commit: gitOutput(t, r.aux, "rev-parse", "HEAD")},
		{Name: "dep", URL: pinnedDepURL, Commit: gitOutput(t, r.dep, "rev-parse", "HEAD")},
	}
	if v.Commit != r.want.Commit || v.Repository != pinnedRootURL || !reflect.DeepEqual(v.Dependencies, wantDeps) || v.Files == 0 {
		t.Fatalf("verified source %+v", v)
	}
	data, err := os.ReadFile(filepath.Join(output, PinnedArchive))
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != v.SHA256 || int64(len(data)) != v.Bytes {
		t.Fatal("verified identity differs from the archive")
	}
	// The host's own check of the same files gives the same identity.
	again, err := VerifyPinnedOutput(output, r.want)
	if err != nil || !reflect.DeepEqual(again, v) {
		t.Fatalf("host verification: %+v %v", again, err)
	}
	// Materialization from the host mirror reproduces every committed file,
	// mode and link of the root and both dependencies, and nothing else.
	dest := materialize(t, r.base, v.SHA256, data, r.tc)
	workspace := filepath.Join(dest, "workspace")
	if got, want := withoutGit(sourceTree(t, workspace)), withoutGit(sourceTree(t, r.root)); !reflect.DeepEqual(got, want) {
		t.Fatalf("root differs from its commit:\n got %v\nwant %v", got, want)
	}
	for _, name := range []string{"dep", "aux"} {
		got := withoutGit(sourceTree(t, filepath.Join(workspace, ".lake/packages", name)))
		if want := withoutGit(sourceTree(t, filepath.Join(r.base, name))); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s differs from its commit:\n got %v\nwant %v", name, got, want)
		}
	}
	if st, err := os.Stat(filepath.Join(workspace, "tool.sh")); err != nil || st.Mode().Perm() != 0755 {
		t.Fatal("executable bit was not preserved", err)
	}
}

// Every refusal that the commit causes wraps ErrUnpinned; a failure of the
// capture's own inputs does not.
func TestPinnedCaptureRefusesUnpinnedInputs(t *testing.T) {
	infrastructure := map[string]bool{"missing toolchain root": true}
	for name, edit := range map[string]func(r *pinnedRepos, packages []map[string]any){
		"symlink leaves package": func(r *pinnedRepos, _ []map[string]any) {
			if err := os.Symlink("../outside.lean", filepath.Join(r.root, "escape.lean")); err != nil {
				t.Fatal(err)
			}
		},
		"toolchain differs":     func(r *pinnedRepos, _ []map[string]any) { r.want.Toolchain = "test/lean:v2" },
		"plain HTTP repository": func(r *pinnedRepos, _ []map[string]any) { r.want.Repository = "http://example.invalid/owner/root.git" },
		"abbreviated commit":    func(r *pinnedRepos, _ []map[string]any) { r.want.Commit = strings.Repeat("a", 12) },
		"dependency subDir":     func(_ *pinnedRepos, p []map[string]any) { p[0]["subDir"] = "lib" },
		"path dependency":       func(_ *pinnedRepos, p []map[string]any) { p[1]["type"], p[1]["dir"] = "path", "vendor/aux" },
		"short dependency rev":  func(_ *pinnedRepos, p []map[string]any) { p[0]["rev"] = p[0]["rev"].(string)[:12] },
		"dependency credential": func(_ *pinnedRepos, p []map[string]any) { p[0]["url"] = "https://user@example.invalid/owner/dep.git" },
		"tracked .lake": func(r *pinnedRepos, _ []map[string]any) {
			put(t, filepath.Join(r.root, ".gitignore"), "")
			put(t, filepath.Join(r.root, ".lake/stale.txt"), "stale\n")
		},
		// Checkout expands $Id$, so the captured bytes are not the committed blob.
		"attribute-expanded bytes": func(r *pinnedRepos, _ []map[string]any) {
			put(t, filepath.Join(r.root, ".gitattributes"), "*.lean ident\n")
			put(t, filepath.Join(r.root, "Main.lean"), "-- $Id$\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := pinnedFixture(t, edit)
			_, output, err := r.capture(t.Context(), t)
			if err == nil {
				t.Fatal("captured an unpinned source")
			}
			t.Log(err)
			if errors.Is(err, ErrUnpinned) == infrastructure[name] {
				t.Fatalf("source refusal %v for an infrastructure failure %v", errors.Is(err, ErrUnpinned), infrastructure[name])
			}
			if _, statErr := os.Lstat(filepath.Join(output, PinnedArchive)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused capture left its archive: %v", err)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		r := pinnedFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, output, err := r.capture(ctx, t); err == nil || errors.Is(err, ErrUnpinned) {
			t.Fatalf("a cancelled capture: %v", err)
		} else if entries, _ := os.ReadDir(output); len(entries) != 0 {
			t.Fatalf("a cancelled capture left %v", entries)
		}
	})
}

// treeObject encodes a Git tree object from mode, name and ID triples.
func treeObject(t *testing.T, entries ...string) []byte {
	t.Helper()
	var body []byte
	for i := 0; i+2 < len(entries); i += 3 {
		oid, err := hex.DecodeString(entries[i+2])
		if err != nil {
			t.Fatal(err)
		}
		body = append(append(body, entries[i]+" "+entries[i+1]+"\x00"...), oid...)
	}
	return body
}

// commitObject stores a commit of tree in objects and returns its ID.
func commitObject(objects map[string][]byte, tree string) string {
	body := []byte("tree " + tree + "\nauthor a <a> 0 +0000\ncommitter a <a> 0 +0000\n\nm\n")
	id := gitObjectID("commit", body)
	objects[id] = body
	return id
}

func TestPinnedTreeRefusals(t *testing.T) {
	empty := gitObjectID("tree", nil)
	// Each level names the level below twice: 2^64 paths in 64 small trees.
	t.Run("shared subtrees", func(t *testing.T) {
		objects := map[string][]byte{empty: {}}
		tree := empty
		for range 64 {
			body := treeObject(t, gitTree, "a", tree, gitTree, "b", tree)
			tree = gitObjectID("tree", body)
			objects[tree] = body
		}
		_, err := pinnedTree(objects, commitObject(objects, tree), true, &pinnedWork{})
		if err == nil || !strings.Contains(err.Error(), "work limit") {
			t.Fatalf("walked a shared subtree DAG: %v", err)
		}
	})
	// A top-level .lake is refused in the requested commit and left out of
	// a dependency, as is a nested one in both.
	t.Run("top-level .lake", func(t *testing.T) {
		objects := map[string][]byte{empty: {}}
		file := gitObjectID("blob", []byte("x"))
		nested := treeObject(t, gitTree, ".lake", empty, gitRegular, "A.lean", file)
		objects[gitObjectID("tree", nested)] = nested
		top := treeObject(t, gitTree, ".lake", empty, gitTree, "Lib", gitObjectID("tree", nested))
		objects[gitObjectID("tree", top)] = top
		commit := commitObject(objects, gitObjectID("tree", top))
		if _, err := pinnedTree(objects, commit, true, &pinnedWork{}); err == nil {
			t.Fatal("accepted a tracked top-level .lake")
		}
		leaves, err := pinnedTree(objects, commit, false, &pinnedWork{})
		if err != nil || len(leaves) != 1 || leaves["Lib/A.lean"].oid != file {
			t.Fatalf("dependency leaves %v %v", leaves, err)
		}
	})
}

// pinnedOutput is the parsed output of one good capture.
type pinnedOutput struct {
	recipe   Recipe
	evidence pinnedEvidence
}

func (o pinnedOutput) encode(t *testing.T, overlay []byte) ([]byte, []byte) {
	t.Helper()
	meta, err := json.Marshal(o.recipe)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: recipeFile, Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(meta))}); err != nil {
		t.Fatal(err)
	}
	tw.Write(meta)
	if overlay != nil {
		if err := tw.WriteHeader(&tar.Header{Name: "overlay/0", Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(overlay))}); err != nil {
			t.Fatal(err)
		}
		tw.Write(overlay)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	evidence, err := json.Marshal(o.evidence)
	if err != nil {
		t.Fatal(err)
	}
	return archive.Bytes(), evidence
}

func TestVerifyPinnedRefusesAlteredSources(t *testing.T) {
	r := pinnedFixture(t, nil)
	_, output, err := r.capture(t.Context(), t)
	if err != nil {
		t.Fatal(err)
	}
	read := func() pinnedOutput {
		var o pinnedOutput
		data, err := os.ReadFile(filepath.Join(output, PinnedArchive))
		if err != nil {
			t.Fatal(err)
		}
		if o.recipe, err = pinnedRecipe(data); err != nil {
			t.Fatal(err)
		}
		data, err = os.ReadFile(filepath.Join(output, PinnedEvidence))
		if err != nil || json.Unmarshal(data, &o.evidence) != nil {
			t.Fatal(err)
		}
		return o
	}
	file := func(o *pinnedOutput, name string) *RecipeFile {
		for i := range o.recipe.Files {
			if o.recipe.Files[i].Path == name {
				return &o.recipe.Files[i]
			}
		}
		t.Fatalf("no recipe entry %s", name)
		return nil
	}
	// The unchanged output re-encodes to an accepted archive.
	archive, evidence := read().encode(t, nil)
	if _, err := VerifyPinned(bytes.NewReader(archive), bytes.NewReader(evidence), r.want); err != nil {
		t.Fatal(err)
	}
	for name, alter := range map[string]func(o *pinnedOutput, want *PinnedSource) []byte{
		"omitted file": func(o *pinnedOutput, _ *PinnedSource) []byte {
			main := file(o, "workspace/Main.lean")
			o.recipe.Files = append(o.recipe.Files[:0:0], o.recipe.Files...)
			for i := range o.recipe.Files {
				if o.recipe.Files[i].Path == main.Path {
					o.recipe.Files = append(o.recipe.Files[:i], o.recipe.Files[i+1:]...)
					break
				}
			}
			return nil
		},
		"added overlay file": func(o *pinnedOutput, _ *PinnedSource) []byte {
			sum := sha256.Sum256([]byte("abc"))
			o.recipe.Files = append([]RecipeFile{{Path: "workspace/Extra.lean", Mode: 0644, Size: 3, SHA256: hex.EncodeToString(sum[:])}}, o.recipe.Files...)
			return []byte("abc")
		},
		"added link": func(o *pinnedOutput, _ *PinnedSource) []byte {
			o.recipe.Files = append(o.recipe.Files, RecipeFile{Path: "workspace/extra.lean", Mode: 0777, Link: "Main.lean"})
			return nil
		},
		"cleared executable bit": func(o *pinnedOutput, _ *PinnedSource) []byte {
			file(o, "workspace/tool.sh").Mode = 0644
			return nil
		},
		"retargeted link": func(o *pinnedOutput, _ *PinnedSource) []byte {
			file(o, "workspace/alias.lean").Link = "Main.lean"
			return nil
		},
		"swapped blob": func(o *pinnedOutput, _ *PinnedSource) []byte {
			main, other := file(o, "workspace/Main.lean"), file(o, "workspace/Lib/A.lean")
			main.GitBlob, main.SHA256, main.Size = other.GitBlob, other.SHA256, other.Size
			return nil
		},
		"dependency revision": func(o *pinnedOutput, _ *PinnedSource) []byte {
			for i := range o.recipe.Bases {
				if o.recipe.Bases[i].Prefix == "workspace/.lake/packages/dep" {
					o.recipe.Bases[i].Commit = r.want.Commit
				}
			}
			return nil
		},
		"package config": func(o *pinnedOutput, _ *PinnedSource) []byte {
			for i := range o.recipe.Bundle.Packages {
				if o.recipe.Bundle.Packages[i].Name == "dep" {
					o.recipe.Bundle.Packages[i].Config = "Dep.lean"
				}
			}
			return nil
		},
		"forged tree": func(o *pinnedOutput, _ *PinnedSource) []byte {
			tree, _ := commitTree(o.evidence.Objects[r.want.Commit])
			o.evidence.Objects[tree] = append([]byte("100644 Injected.lean\x00"+strings.Repeat("\x01", 20)), o.evidence.Objects[tree]...)
			return nil
		},
		"other commit":    func(_ *pinnedOutput, want *PinnedSource) []byte { want.Commit = strings.Repeat("1", 40); return nil },
		"other toolchain": func(_ *pinnedOutput, want *PinnedSource) []byte { want.Toolchain = "test/lean:v2"; return nil },
		"other repository": func(_ *pinnedOutput, want *PinnedSource) []byte {
			want.Repository = "https://example.invalid/fork/root.git"
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			o, want := read(), r.want
			overlay := alter(&o, &want)
			archive, evidence := o.encode(t, overlay)
			v, err := VerifyPinned(bytes.NewReader(archive), bytes.NewReader(evidence), want)
			if !errors.Is(err, ErrUnpinned) {
				t.Fatalf("accepted an altered source or did not mark the refusal: %+v %v", v, err)
			}
			t.Log(err)
		})
	}
}

func TestPinnedCaptureSelectsSourceToolchainWithoutAnInstalledCompiler(t *testing.T) {
	r := pinnedFixture(t, nil)
	r.want.Toolchain = ""
	r.tc = filepath.Join(r.base, "not-installed")
	v, _, err := r.capture(t.Context(), t)
	if err != nil || v.Toolchain != "test/lean:v1" {
		t.Fatalf("selected %q: %v", v.Toolchain, err)
	}
}
