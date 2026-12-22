package cacheservice

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

// Set CUENCA_TEST_LAKE to the absolute path of a stock Lake binary.
// Two packages define the same module with different contents. Both
// consumers start with an empty cache and use the same public URLs.
func TestStockLakeMonorepo(t *testing.T) {
	lake := os.Getenv("CUENCA_TEST_LAKE")
	if lake == "" {
		t.Skip("set CUENCA_TEST_LAKE for the stock Lake restore test")
	}
	root := t.TempDir()
	f := newFixture(t, Project{Store: "public", Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	g := addSibling(t, f)
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := f.store.Object(strings.TrimPrefix(r.URL.Path, "/"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/artifacts/") {
			downloads.Add(1)
		}
		w.Write(data)
	}))
	defer server.Close()
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(root, "config.toml")
	write(config, fmt.Sprintf(`[[cache.service]]
name = "cuenca"
kind = "s3"
artifactEndpoint = "%s/artifacts"
revisionEndpoint = "%s/revisions"
`, server.URL, server.URL))
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), lake, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + root, "PATH=" + filepath.Dir(lake) + ":" + os.Getenv("PATH"),
			"LAKE_CONFIG=" + config, "LAKE_CACHE_DIR=" + filepath.Join(dir, "cache"),
			"LAKE_ARTIFACT_CACHE=true", "LAKE_RESTORE_ARTIFACTS=true"}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("lake %v: %v\n%s", args, err, output)
		}
	}
	projects := []*fixture{f, g}
	var toolchain string
	for _, phase := range []string{"build", "restore"} {
		for i, p := range projects {
			dir := filepath.Join(root, phase, p.project)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(dir, "lakefile.toml"), fmt.Sprintf(`name = "%s"
defaultTargets = ["Common"]
[[lean_lib]]
name = "Common"
`, p.project))
			write(filepath.Join(dir, "Common.lean"), fmt.Sprintf("def answer : Nat := %d\n", i))
			if phase == "build" {
				run(dir, "build", "-o", "outputs.jsonl")
				outputs, err := lakemap.Parse(mustRead(t, filepath.Join(dir, "outputs.jsonl")))
				if err != nil || outputs.Len() != 1 {
					t.Fatalf("unexpected Lake outputs: %d, %v", outputs.Len(), err)
				}
				names, err := outputs.ArtifactNames()
				if err != nil || len(names) != 1 {
					t.Fatalf("expected one archive, got %v: %v", names, err)
				}
				f.hosts.head[names[0]] = mustRead(t, filepath.Join(dir, "cache", "artifacts", names[0]))
				toolchain = p.job(p.project, outputs, false, commit).Toolchain
				continue
			}
			downloads.Store(0)
			run(dir, "cache", "get", "--service=cuenca", "--mappings-only", "--repo=owner/repo",
				"--rev="+commit, "--platform="+f.config.Platform, "--toolchain="+toolchain)
			run(dir, "build", "--no-build")
			if downloads.Load() != 1 {
				t.Fatalf("%s fetched %d archives", p.project, downloads.Load())
			}
			write(filepath.Join(dir, "Check.lean"), fmt.Sprintf("import Common\nexample : answer = %d := rfl\n", i))
			run(dir, "env", "lean", "Check.lean")
		}
		if phase == "build" {
			f.once()
			if len(f.acks("published")) != 2 {
				t.Fatalf("publication failed: %+v", f.controller.acks)
			}
		}
	}
}
