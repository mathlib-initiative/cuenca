package prep

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaptureResolvedDependencyNames(t *testing.T) {
	for _, kind := range []string{"git", "copied-path", "path"} {
		t.Run(kind, func(t *testing.T) {
			base, src, tc := fixture(t)
			location := filepath.Join(src, ".lake/packages/simplicial-rings")
			entry := map[string]any{"name": "«simplicial-rings»", "type": "git"}
			if kind != "git" {
				entry["type"] = "path"
				entry["dir"] = "../absent-origin"
				entry["copy"] = kind == "copied-path"
				if kind == "path" {
					entry["dir"] = "vendor/explicit-directory"
					location = filepath.Join(src, "vendor/explicit-directory")
				}
			}
			put(t, filepath.Join(src, ".gitignore"), ".lake/\n")
			runGit(t, src, "init", "-q")
			put(t, filepath.Join(location, "lakefile.toml"), "name = \"simplicial-rings\"\n")
			put(t, filepath.Join(location, "Dep.lean"), "def d := 1\n")
			if kind == "git" {
				runGit(t, location, "init", "-q")
				runGit(t, location, "add", ".")
			}
			put(t, filepath.Join(location, "Dep.lean"), "def d := 7\n")
			put(t, filepath.Join(location, "asset.txt"), "selected asset\n")
			put(t, filepath.Join(location, ".lake/build/stale.olean"), "omit")
			manifest, _ := json.Marshal(map[string]any{"version": "1.3.0", "packages": []any{entry}})
			put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
			digest, data, _ := recipeArchive(t, src, filepath.Join(base, "source.tar"), tc)
			put(t, filepath.Join(location, "Dep.lean"), "later live edit")
			dest := materialize(t, base, digest, data, tc)
			// The recipe retains the serialized name; only source lookup decodes it.
			prepared := filepath.Join(dest, "workspace/.lake/packages/simplicial-rings")
			for name, want := range map[string]string{"Dep.lean": "def d := 7\n", "asset.txt": "selected asset\n"} {
				got, err := os.ReadFile(filepath.Join(prepared, name))
				if err != nil || string(got) != want {
					t.Fatalf("%s: %q, %v", name, got, err)
				}
			}
			if _, err := os.Stat(filepath.Join(prepared, ".lake/build/stale.olean")); !os.IsNotExist(err) {
				t.Fatal("captured generated dependency output")
			}
			original, err := os.ReadFile(filepath.Join(dest, "workspace/lake-manifest.json"))
			if err != nil || !bytes.Equal(original, manifest) {
				t.Fatal("changed original manifest bytes", err)
			}
			overrides, err := os.ReadFile(filepath.Join(dest, "packages.json"))
			if err != nil || !bytes.Contains(overrides, []byte(`"name": "«simplicial-rings»"`)) || !bytes.Contains(overrides, []byte(prepared)) {
				t.Fatal("package overrides lost serialized identity or destination", err)
			}
		})
	}
}

func TestCaptureCopiedDependencyInIgnoredDirectory(t *testing.T) {
	for _, ownGit := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain-copy", true: "own-git"}[ownGit], func(t *testing.T) {
			base, src, tc := fixture(t)
			put(t, filepath.Join(src, ".gitignore"), ".lake/\n")
			runGit(t, src, "init", "-q")
			dep := filepath.Join(src, ".lake/packages/dep")
			put(t, filepath.Join(dep, "lakefile.toml"), "name = \"dep\"\n")
			put(t, filepath.Join(dep, "Dep.lean"), "def d := 7\n")
			put(t, filepath.Join(dep, ".gitignore"), "private.txt\n")
			put(t, filepath.Join(dep, "private.txt"), "package-local ignore\n")
			if ownGit {
				runGit(t, dep, "init", "-q")
			}
			put(t, filepath.Join(src, "lake-manifest.json"), `{"version":"1.3.0","packages":[{"name":"dep","type":"path","dir":"../absent","copy":true}]}`)
			digest, data, _ := recipeArchive(t, src, filepath.Join(base, "source.tar"), tc)
			dest := materialize(t, base, digest, data, tc)
			got, err := os.ReadFile(filepath.Join(dest, "workspace/.lake/packages/dep/Dep.lean"))
			if err != nil || string(got) != "def d := 7\n" {
				t.Fatalf("copied dependency: %q, %v", got, err)
			}
			_, err = os.Stat(filepath.Join(dest, "workspace/.lake/packages/dep/private.txt"))
			if ownGit && !os.IsNotExist(err) || !ownGit && err != nil {
				t.Fatalf("own Git selection=%v: %v", ownGit, err)
			}
		})
	}
}

func TestCaptureRejectsDependencyAliases(t *testing.T) {
	for _, pair := range [][2]string{{"dep", "«dep»"}, {"007", "7"}, {"a.b", "«a.b»"}} {
		t.Run(strings.Join(pair[:], "+"), func(t *testing.T) {
			base, src, _ := fixture(t)
			entries := []map[string]string{}
			for _, name := range pair {
				put(t, filepath.Join(src, ".lake/packages", name, "lakefile.toml"), "name = \"dep\"\n")
				entries = append(entries, map[string]string{"name": name, "type": "git"})
			}
			manifest, _ := json.Marshal(map[string]any{"version": "1.3.0", "packages": entries})
			put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
			_, err := CaptureRecipe(t.Context(), src, filepath.Join(base, "source.tar"))
			if err == nil || !strings.Contains(err.Error(), "duplicate") && !strings.Contains(err.Error(), "colliding") {
				t.Fatalf("expected ambiguous dependency rejection, got %v", err)
			}
		})
	}
}
