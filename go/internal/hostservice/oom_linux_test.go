package hostservice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// TestLocalOOM runs only in the control container of an idle cuenca-local
// experiment with the cli profile and four slots each on head and worker.
// Set MemoryMax to 1800M for cuenca-attempt@ and 1600M for the worker's
// cuenca-host. Cross-compile with go test -c ./internal/hostservice and run
// CUENCA_LOCAL_OOM=1 ./hostservice.test -test.run '^TestLocalOOM$' -test.v
func TestLocalOOM(t *testing.T) {
	if os.Getenv("CUENCA_LOCAL_OOM") != "1" {
		t.Skip("requires cuenca-local")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("requires a local test container")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	const keys = "/var/lib/cuenca-control/identity/controller/"
	identity, err := servicetls.LoadIdentity(servicetls.ServiceController, keys+"key.pem", keys+"cert.pem")
	check(err)
	data, err := os.ReadFile("/etc/cuenca-controller/controller.json")
	check(err)
	var config struct {
		Machines []struct {
			Name string
			Endpoint
		}
	}
	check(json.Unmarshal(data, &config))
	connect := func(name, url string) *Client {
		for _, m := range config.Machines {
			if m.Name == name && m.URL == url {
				client, err := NewClient(identity, m.Endpoint)
				check(err)
				return client
			}
		}
		t.Fatalf("missing local %s", name)
		return nil
	}
	head, worker := connect("head", "https://10.79.0.20:8090"), connect("worker", "https://10.79.0.30:8090")
	status := func(c *Client) Status {
		t.Helper()
		v, err := c.Status(ctx)
		check(err)
		return v
	}
	h, w := status(head), status(worker)
	if len(h.Attempts)+len(h.Workers)+len(w.Workers) != 0 {
		t.Fatal("test cluster is busy")
	}
	const toolchain = "leanprover/lean4:v4.37.0-rc2"
	tc := h.Info.Toolchains[toolchain]
	src := t.TempDir()
	write(t, filepath.Join(src, "lean-toolchain"), toolchain+"\n", 0600)
	write(t, filepath.Join(src, "lakefile.toml"), "name = \"Pressure\"\n[[lean_lib]]\nname = \"Pressure\"\n", 0600)
	write(t, filepath.Join(src, "lake-manifest.json"), `{"version":"1.1.0","packages":[],"name":"Pressure","packagesDir":".lake/packages","lakeDir":".lake"}`, 0600)
	var imports strings.Builder
	for i := range 8 {
		fmt.Fprintf(&imports, "import Pressure.Test%d\n", i)
		// Array.replicate writes 650 MiB of pointers. Keep them live until
		// the other seven elaborators have time to allocate their arrays.
		write(t, filepath.Join(src, "Pressure", fmt.Sprintf("Test%d.lean", i)), fmt.Sprintf(`def allocate%[1]d (n : Nat) : IO Unit := do
  let data := Array.replicate n (%[1]d : Nat)
  IO.sleep 2200
  if data.back! != %[1]d then throw (IO.userError "bad array")
#eval allocate%[1]d (650 * 131072)
`, i), 0600)
	}
	write(t, filepath.Join(src, "Pressure.lean"), imports.String(), 0600)
	bundle := filepath.Join(t.TempDir(), "source.tar")
	digest, err := prep.CaptureRecipe(ctx, src, bundle)
	check(err)
	check(head.Upload(ctx, digest, bundle))
	name := fmt.Sprintf("pressure-%d", time.Now().UnixNano())
	a, err := head.StartAttempt(ctx, attempt.Spec{
		Version: attempt.Version, Name: name, Project: "cli", SourceFormat: prep.RecipeFormat, SourceSHA256: digest,
		ToolchainSHA256: tc.SHA256, CacheKey: tc.CacheKey, WorkerCache: true, CleanProject: true,
		DeadlineSeconds: 150, Workers: []string{"worker"}, WorkerSlots: 4, LakeArguments: []string{"Pressure"},
	})
	check(err)
	for a.State != attempt.StateEnded {
		time.Sleep(500 * time.Millisecond)
		a, err = head.Attempt(ctx, name)
		check(err)
	}
	var log bytes.Buffer
	check(head.AttemptLog(ctx, name, &log))
	t.Logf("%s on %s\n%s", name, h.Info.CuencaRevision, log.String())
	var result struct{ State string }
	check(json.Unmarshal(a.Result, &result))
	headRetries, workerRetries := status(head).OOMRetries-h.OOMRetries, status(worker).OOMRetries-w.OOMRetries
	t.Logf("OOM retries on head %d, worker %d", headRetries, workerRetries)
	if result.State != "succeeded" || headRetries == 0 || workerRetries == 0 || strings.Contains(log.String(), "retried alone") {
		t.Fatalf("expected success with retries on both hosts and no retry notice in the build log, got %s", a.Result)
	}
	_, err = head.ReleaseAttempt(ctx, name, false)
	check(err)
}
