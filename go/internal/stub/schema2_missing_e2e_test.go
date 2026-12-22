package stub_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
)

func TestSchema2MissingListPreservesFullModuleSetup(t *testing.T) {
	head, _ := filepath.EvalSymlinks(t.TempDir())
	remote, _ := filepath.EvalSymlinks(t.TempDir())
	const build = "schema2-full-setup"
	addr, cli := e2eCoord(t)
	e2eWorker(t, addr, cli, build, "worker", remote, remote)
	writeJSON := func(path string, value any) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	dep, root := filepath.Join(head, "Dep.json"), filepath.Join(head, "Root.json")
	writeJSON(dep, closure.Node{Schema: 1, Imports: []closure.Import{}})
	var paths []string
	for _, suffix := range []string{".olean", ".olean.server", ".olean.private", ".ir.sig", ".ir"} {
		path := filepath.Join(head, "Dep"+suffix)
		if err := os.WriteFile(path, []byte(suffix), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	writeJSON(root, closure.Node{Schema: 1, Imports: []closure.Import{{Module: "Dep", Node: dep, Arts: [][]string{paths[:3], paths[3:]}}}})
	setup, out := filepath.Join(head, "Root.setup.json"), filepath.Join(head, "Root.out")
	manifest := filepath.Join(t.TempDir(), "manifest.json")
	writeJSON(manifest, map[string]any{
		"schema_version": 2, "job_id": "Root", "cmd": "/bin/sh",
		"args":   []string{"-c", `cat "$1" > "$2"`, "copy", setup, out},
		"inputs": []string{setup}, "outputs": []string{out}, "closure": root, "fill_setup": false,
	})
	cfg := stub.Config{CoordinatorAddr: addr, AttemptID: build, Workspace: head, LakeDir: head}
	for run := range 3 {
		// Full module setup can use a public view even though schema 2 must
		// transfer all artifacts. Refresh options on the warm invocation.
		original := writeJSON(setup, map[string]any{
			"name": "Root", "isModule": true, "options": map[string]any{"test": min(run, 1)},
			"plugins": []string{}, "dynlibs": []string{},
			"importArts": map[string][][]string{"Dep": {paths[:2], paths[3:]}},
		})
		var log bytes.Buffer
		if code, _ := stub.Run(t.Context(), cfg, nil, slog.New(slog.NewTextHandler(&log, nil)), manifest, io.Discard, io.Discard); code != 0 {
			t.Fatalf("run=%d exit=%d\n%s", run, code, log.String())
		}
		got, err := os.ReadFile(filepath.Join(remote, "Root.out"))
		if err != nil {
			t.Fatal(err)
		}
		var expected, actual any
		if err := json.Unmarshal([]byte(strings.ReplaceAll(string(original), head, remote)), &expected); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got, &actual); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(expected, actual) {
			t.Fatalf("full setup changed: got %s", got)
		}
		unchanged, err := os.ReadFile(setup)
		if err != nil || !bytes.Equal(unchanged, original) {
			t.Fatal("head setup changed")
		}
		if run == 1 && logField(log.String(), "missing list complete", "missing") != 0 {
			t.Fatalf("warm worker requested artifacts\n%s", log.String())
		}
	}
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join(remote, filepath.Base(path)))
		if err != nil || len(data) == 0 {
			t.Fatalf("conservative artifact absent: %s: %v", path, err)
		}
	}
}
