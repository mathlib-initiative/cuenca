package closure_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
)

// sampleFile is the sample.json of a sample directory (CUENCA_SETUP_SAMPLE).
type sampleFile struct {
	V2LakeDir string `json:"v2_lake_dir"`
	V2Data    string `json:"v2_data"`
	V1Data    string `json:"v1_data"`
	NodesDir  string `json:"nodes_dir"`
	Modules   []struct {
		JobID   string `json:"job_id"`
		Module  string `json:"module"`
		Node    string `json:"node"`
		SetupV2 string `json:"setup_v2"`
		SetupV1 string `json:"setup_v1"`
	} `json:"modules"`
}

// TestFillMatchesSampledSetups checks FillSetup on a sampled build: for every sampled
// module without the module system, filling the schema 2 setup file from
// the captured closure nodes gives the schema 1 setup file as parsed JSON,
// on the head (identity translation) and on a worker with other roots
// (compared with the schema 1 file translated the way the worker translates
// uploads). The schema 1 files come from a schema 1 build and the nodes
// from a schema 2 build of the same workspace, so the head paths of the
// fill are rewritten from the schema 2 data directory of the workspace manager to the
// schema 1 one before the comparison. It runs when CUENCA_SETUP_SAMPLE
// names a sample directory.
func TestFillMatchesSampledSetups(t *testing.T) {
	dir := os.Getenv("CUENCA_SETUP_SAMPLE")
	if dir == "" {
		t.Skip("CUENCA_SETUP_SAMPLE not set")
	}
	data, err := os.ReadFile(filepath.Join(dir, "sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sample sampleFile
	if err := json.Unmarshal(data, &sample); err != nil {
		t.Fatal(err)
	}
	if len(sample.Modules) == 0 {
		t.Fatal("empty sample")
	}

	// Nodes were captured under NodesDir at their path relative to the
	// schema 2 lake_dir; the loader maps a worker path back to that copy.
	loaderFor := func(workerLakeDir string) closure.Loader {
		return func(workerPath string) ([]byte, error) {
			rel, err := filepath.Rel(workerLakeDir, workerPath)
			if err != nil {
				return nil, err
			}
			return os.ReadFile(filepath.Join(sample.NodesDir, rel))
		}
	}
	identity := pathmap.New("", "", "", "", pathmap.WorkerRoots{})
	headCache := closure.NewCache(identity, sample.V2LakeDir, loaderFor(sample.V2LakeDir))
	v2Workspace := filepath.Dir(sample.V2LakeDir)
	workerRoots := pathmap.WorkerRoots{Workspace: "/w/ws", LakeDir: "/w/ws/.lake", Toolchain: "/w/tc/bin", ToolchainRoot: "/w/tc"}
	worker := pathmap.New(v2Workspace, sample.V2LakeDir, "/head/tc/bin", "/head/tc", workerRoots)
	workerCache := closure.NewCache(worker, sample.V2LakeDir, loaderFor(workerRoots.LakeDir))

	parsed := func(data []byte) map[string]any {
		t.Helper()
		var v map[string]any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		return v
	}
	fill := func(setup []byte, arts map[string][][]string) []byte {
		t.Helper()
		var out bytes.Buffer
		if err := closure.FillSetup(&out, setup, arts); err != nil {
			t.Fatalf("fill: %v", err)
		}
		return out.Bytes()
	}

	checked, mismatches, maxModules := 0, 0, 0
	for _, m := range sample.Modules {
		v1, err := os.ReadFile(m.SetupV1)
		if err != nil {
			t.Fatal(err)
		}
		v2, err := os.ReadFile(m.SetupV2)
		if err != nil {
			t.Fatal(err)
		}
		want := parsed(v1)
		if want["isModule"] == true {
			t.Errorf("%s: sampled module has the module system", m.Module)
			continue
		}
		if arts, _ := parsed(v2)["importArts"].(map[string]any); len(arts) != 0 {
			t.Errorf("%s: schema 2 setup file has a non-empty importArts", m.Module)
			continue
		}

		// Head: identity translation, paths rewritten to the schema 1 run.
		exp, err := headCache.Expand(m.Node)
		if err != nil {
			t.Fatal(err)
		}
		if !exp.Complete() {
			t.Errorf("%s: unknown nodes %v", m.Module, exp.Unknown)
			continue
		}
		if len(exp.Arts) > maxModules {
			maxModules = len(exp.Arts)
		}
		filled := strings.ReplaceAll(string(fill(v2, exp.Arts)), sample.V2Data, sample.V1Data)
		if !reflect.DeepEqual(parsed([]byte(filled)), want) {
			mismatches++
			if mismatches <= 3 {
				t.Errorf("%s: head fill differs from the schema 1 setup (%d modules filled, %d in schema 1)",
					m.Module, len(exp.Arts), len(want["importArts"].(map[string]any)))
			}
		}

		// Worker: translated roots, compared with the translated upload.
		v1AsV2 := []byte(strings.ReplaceAll(string(v1), sample.V1Data, sample.V2Data))
		translated, err := setupjson.Translate(v1AsV2, worker)
		if err != nil {
			t.Fatal(err)
		}
		wexp, err := workerCache.Expand(m.Node)
		if err != nil {
			t.Fatal(err)
		}
		v2Translated, err := setupjson.Translate(v2, worker)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(parsed(fill(v2Translated, wexp.Arts)), parsed(translated)) {
			mismatches++
			if mismatches <= 3 {
				t.Errorf("%s: worker fill differs from the translated schema 1 setup", m.Module)
			}
		}
		checked++
	}
	t.Logf("sample: %d modules checked, %d mismatches, largest fill %d modules, nodes parsed %d (%d bytes interned)",
		checked, mismatches, maxModules, headCache.Nodes(), headCache.Bytes())
	if mismatches > 0 {
		t.Errorf("%d of %d sampled modules differ", mismatches, checked)
	}
}
