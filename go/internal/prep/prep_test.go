package prep

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func put(t *testing.T, filename, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (base, src, tc string) {
	t.Helper()
	base = t.TempDir()
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	src = filepath.Join(base, "src")
	tc = filepath.Join(base, "toolchain")
	put(t, filepath.Join(src, "lakefile.toml"), "name = \"sample\"\n")
	put(t, filepath.Join(src, "lake-manifest.json"), `{"version":"1.2.0","packages":[]}`)
	put(t, filepath.Join(src, "Main.lean"), "def x := 1\n")
	for _, name := range []string{"lean", "lake"} {
		p := filepath.Join(tc, "bin", name)
		put(t, p, "#!/bin/sh\necho 'test toolchain 1'\n")
		if err := os.Chmod(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	return base, src, tc
}

// materialize materializes a captured recipe at the new directory base/ready
// and returns that directory.
func materialize(t *testing.T, base, digest string, data []byte, tc string) string {
	t.Helper()
	dest := filepath.Join(base, "ready")
	if _, err := MaterializeRecipe(t.Context(), bytes.NewReader(data), digest, dest, tc, filepath.Join(base, "mirrors")); err != nil {
		t.Fatal(err)
	}
	return dest
}
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git: %v: %s", err, out)
	}
}

func TestCaptureChanges(t *testing.T) {
	for _, change := range []string{"modify", "delete", "add", "rename", "dependency"} {
		t.Run(change, func(t *testing.T) {
			base, src, _ := fixture(t)
			dep := filepath.Join(base, "dep")
			put(t, filepath.Join(dep, "lakefile.toml"), "name = \"dep\"\n")
			put(t, filepath.Join(dep, "Dep.lean"), "before")
			put(t, filepath.Join(src, "lake-manifest.json"), `{"version":"1.2.0","packages":[{"name":"dep","type":"path","dir":"../dep"}]}`)
			out := filepath.Join(base, "source.tar")
			_, err := captureUsing(t.Context(), src, out, func() {
				switch change {
				case "modify":
					put(t, filepath.Join(src, "Main.lean"), "changed")
				case "delete":
					if err := os.Remove(filepath.Join(src, "Main.lean")); err != nil {
						t.Fatal(err)
					}
				case "add":
					put(t, filepath.Join(src, "New.lean"), "new")
				case "rename":
					if err := os.Rename(filepath.Join(src, "Main.lean"), filepath.Join(src, "Renamed.lean")); err != nil {
						t.Fatal(err)
					}
				case "dependency":
					put(t, filepath.Join(dep, "Dep.lean"), "changed")
				}
			}, captureRecipePass)
			if !errors.Is(err, ErrChanged) {
				t.Fatalf("got %v", err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("published changed capture")
			}
		})
	}
}

func TestDependencyLayouts(t *testing.T) {
	for _, kind := range []string{"git-subdir", "copied-path", "nested-path"} {
		t.Run(kind, func(t *testing.T) {
			base, src, tc := fixture(t)
			entry := map[string]any{"name": "dep", "type": "path", "dir": "vendor/dep"}
			location := filepath.Join(src, "vendor/dep")
			switch kind {
			case "git-subdir":
				entry = map[string]any{"name": "dep", "type": "git", "subDir": "project"}
				location = filepath.Join(src, ".lake/packages/dep/project")
			case "copied-path":
				entry["dir"] = "../missing-original"
				entry["copy"] = true
				location = filepath.Join(src, ".lake/packages/dep")
			}
			put(t, filepath.Join(location, "lakefile.toml"), "name = \"dep\"\n")
			put(t, filepath.Join(location, "Dep.lean"), "def d := 7\n")
			manifest, _ := json.Marshal(map[string]any{"version": "1.3.0", "packages": []any{entry}})
			put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
			digest, data, _ := recipeArchive(t, src, filepath.Join(base, "source.tar"), tc)
			workspace := filepath.Join(materialize(t, base, digest, data, tc), "workspace")
			got, err := os.ReadFile(filepath.Join(workspace, ".lake/packages/dep/Dep.lean"))
			if err != nil || string(got) != "def d := 7\n" {
				t.Fatalf("dependency: %s %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "vendor/dep")); !os.IsNotExist(err) {
				t.Fatal("nested dependency copied twice")
			}
		})
	}
}
