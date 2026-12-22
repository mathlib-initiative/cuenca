package preparation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// Run on Linux with the installed runtime and toolchain. Seed both stores
// separately so neither needs to fetch from a live origin.
func TestNativePreparation(t *testing.T) {
	tc := os.Getenv("CUENCA_TEST_LEAN")
	if tc == "" {
		t.Skip("set CUENCA_TEST_LEAN, CUENCA_TEST_RUNTIME and CUENCA_TEST_BWRAP")
	}
	f := newFixture(t, 1)
	s := f.store
	s.Now = time.Now
	const pin = "leanprover/lean4:v4.34.1"
	digest := strings.Repeat("b", 64)
	n := &Native{
		Cgroup:  os.Getenv("CUENCA_TEST_CGROUP"),
		Mirrors: filepath.Join(f.base, "trusted"), Runtime: "test",
		Toolchains: buildcontext.ToolchainTable{pin: {Directory: tc, SHA256: digest}},
		Executor:   execution.Profile{Mode: "offline", RootFS: os.Getenv("CUENCA_TEST_RUNTIME"), Bubblewrap: os.Getenv("CUENCA_TEST_BWRAP")},
	}
	s.config.Native = n
	commit := func(repo, url string) string {
		run(t, repo, "init", "-q")
		run(t, repo, "add", ".")
		run(t, repo, "commit", "-qm", "fixture")
		for _, dir := range []string{n.Mirrors, f.mirrors} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			run(t, dir, "clone", "--no-local", "--bare", repo, fmt.Sprintf("%x", sha256.Sum256([]byte(url))))
		}
		return run(t, repo, "rev-parse", "HEAD")
	}
	const depURL = "https://github.com/fixture/dep-pkg.git"
	dep := filepath.Join(f.base, "dep")
	put(t, filepath.Join(dep, "lean/lakefile.toml"), "name = \"dep-pkg\"\n", 0644)
	rev := commit(dep, depURL)
	const url = "https://github.com/fixture/root.git"
	s.config.Projects.Projects["root"] = policy.HostProject{Repository: url, PackageDir: "lean", Prepare: "post_update"}
	p := filepath.Join(f.repo, "lean")
	put(t, filepath.Join(f.repo, "patch.txt"), "def x := 1\n", 0644)
	put(t, filepath.Join(p, "lean-toolchain"), pin+"\n", 0644)
	put(t, filepath.Join(p, "lake-manifest.json"), fmt.Sprintf(`{"version":"1.2.0","name":"Fixture","lakeDir":".lake","packagesDir":".lake/packages","fixedToolchain":true,"packages":[{"name":"«dep-pkg»","type":"git","url":"%s","rev":"%s","inputRev":"%s","subDir":"lean","configFile":"lakefile.toml","manifestFile":"lake-manifest.json","scope":"","inherited":false}]}`, depURL, rev, rev), 0644)
	put(t, filepath.Join(p, "lakefile.lean"), fmt.Sprintf(`import Lake
open Lake DSL
package Fixture where
  fixedToolchain := true
require «dep-pkg» from git "%s" @ "%s" / "lean"
run_cmd do
  let file := ".lake/packages/dep-pkg/lean/lakefile.toml"
  let old ← IO.FS.readFile file
  unless old.contains "# configured" do
    IO.FS.writeFile file (old ++ "# configured\n")
post_update _pkg do
  let file := ".lake/packages/dep-pkg/lean/Generated.lean"
  if (← IO.FS.readFile "../patch.txt") == "reject" then error "hook refused patch"
  if ← System.FilePath.pathExists file then error "duplicate hook"
  IO.FS.writeFile file (← IO.FS.readFile "../patch.txt")
`, depURL, rev), 0644)
	spec := f.spec("native-first", 0)
	spec.Frontend = frontend.Name(os.Getenv("CUENCA_TEST_FRONTEND")).Effective()
	spec.Commit = commit(f.repo, url)
	prepare := func() *Result {
		t.Helper()
		if st := f.accept(spec); st.State != StateStarting {
			t.Fatal("unexpected reuse", st)
		}
		if err := f.sandbox(spec.Name, prep.PinnedSource{Repository: url, Commit: spec.Commit, PackageDir: "lean"}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if result := f.inspect(spec.Name).Result; result != nil {
				return result
			}
		}
		t.Fatal("no result")
		return nil
	}
	check := func(want string) string {
		t.Helper()
		result := prepare()
		if result.State != Succeeded || !result.FixedToolchain || result.ToolchainSHA256 != digest {
			t.Fatalf("%+v", result)
		}
		file, err := os.Open(filepath.Join(f.sources, result.SourceSHA256))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		dest := filepath.Join(f.base, spec.Name)
		root, err := spec.Frontend.Root(tc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := prep.MaterializeRecipe(t.Context(), file, result.SourceSHA256, dest, root, n.Mirrors); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(dest, "workspace/lean/.lake/packages/dep-pkg/lean")
		for name, text := range map[string]string{"Generated.lean": want, "lakefile.toml": "name = \"dep-pkg\"\n# configured\n"} {
			got, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil || string(got) != text {
				t.Fatalf("%s: %q, %v", name, got, err)
			}
		}
		return result.SourceSHA256
	}
	first := check("def x := 1\n")
	spec.Name = "native-again"
	if r := f.accept(spec).Result; r == nil || !r.Reused || r.SourceSHA256 != first {
		t.Fatal("missed reuse", r)
	}
	patch := func(name, text string) {
		t.Helper()
		spec.Name = name
		put(t, filepath.Join(f.repo, "patch.txt"), text, 0644)
		data, _, err := prep.LocalPatch(t.Context(), f.repo, spec.Commit)
		if err != nil {
			t.Fatal(err)
		}
		spec.Patch = fmt.Sprintf("%x", sha256.Sum256(data))
		put(t, filepath.Join(f.sources, spec.Patch), string(data), 0600)
	}
	patch("native-patch", "def x := 2\n")
	if first == check("def x := 2\n") {
		t.Fatal("reused hooks across a patch")
	}
	patch("native-hook-error", "reject")
	r := prepare()
	var log bytes.Buffer
	if err := s.Log(spec.Name, &log); err != nil || r.State != Failed || r.Reason != ReasonSource || !strings.Contains(log.String(), "hook refused patch") {
		t.Fatalf("hook result %+v, log %q, error %v", r, log.String(), err)
	}
}

func TestNativeLakeFailure(t *testing.T) {
	f := newFixture(t, 1)
	spec := f.spec("native-failure", 0)
	f.accept(spec)
	for _, test := range []struct {
		name, script, reason, diagnostic string
		verify                           bool
	}{
		{"hook", `echo 'hook failed' >&2; echo '{"exit-code":1}' >&3; exit 1`, ReasonSource, "hook failed", false},
		{"resolve", `echo 'lock mismatch'; echo '{"exit-code":2}' >&3; exit 2`, ReasonSource, "lock mismatch", true},
		{"launcher", `echo 'hook failed' >&2; exit 1`, ReasonInfrastructure, "", false},
		{"mismatch", `echo '{"exit-code":2}' >&3; exit 1`, ReasonInfrastructure, "", true},
		{"compile loader", `echo '{"exit-code":125}' >&3; exit 125`, ReasonInfrastructure, "", false},
		{"killed", `echo '{"exit-code":137}' >&3; exit 137`, ReasonInfrastructure, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", test.script)
			err := runLake(t.Context(), cmd, test.verify)
			if err == nil {
				t.Fatal("accepted failed sandbox")
			}
			r := f.store.derivationFailure(spec.Name, err)
			if r.State != Failed || r.Reason != test.reason {
				t.Fatalf("%+v", r)
			}
			if test.reason == ReasonSource {
				var log bytes.Buffer
				if err := f.store.Log(spec.Name, &log); err != nil || !strings.Contains(log.String(), r.Message) || !strings.Contains(r.Message, test.diagnostic) {
					t.Fatalf("log %q, result %+v, error %v", log.String(), r, err)
				}
			}
		})
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	expired := runLake(ctx, exec.CommandContext(ctx, "/bin/false"), false)
	for _, err := range []error{expired, os.ErrPermission, exec.ErrNotFound} {
		if r := f.store.derivationFailure(spec.Name, err); r.Reason != ReasonInfrastructure {
			t.Fatal(r)
		}
	}
	if r := f.store.derivationFailure(spec.Name, errDiverged); r.Reason != ReasonSource || r.Message != errDiverged.Error() {
		t.Fatal(r)
	}
}
