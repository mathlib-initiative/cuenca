package stub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
)

// TestManifestV2Parsing tests the parsing of schema 2 manifests.
func TestManifestV2Parsing(t *testing.T) {
	headLake := t.TempDir()
	cfg := Config{Workspace: headLake, LakeDir: headLake}

	// Create a closure node.
	node := closure.Node{
		Schema: 1,
		Imports: []closure.Import{
			{
				Module: "Std",
				Node:   filepath.Join(headLake, ".lake", "dist", "closures", "std", "Std.json"),
				Arts: [][]string{
					{filepath.Join(headLake, ".lake", "build", "lib", "Std.olean")},
				},
			},
		},
	}
	nodeBytes, _ := json.Marshal(node)

	// Create the node file.
	nodeDir := filepath.Join(headLake, ".lake", "dist", "closures", "std")
	_ = os.MkdirAll(nodeDir, 0o755)
	nodePath := filepath.Join(nodeDir, "Std.json")
	_ = os.WriteFile(nodePath, nodeBytes, 0o644)

	// Create a schema 2 manifest.
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "test",
		"cmd":            "/bin/sh",
		"args":           []string{"-c", "echo test"},
		"env":            map[string]string{},
		"cwd":            "/tmp",
		"inputs":         []string{},
		"closure":        nodePath,
		"fill_setup":     false,
		"outputs":        []string{},
	}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)

	// Load and verify.
	manifest, _, err := loadManifest(manifestPath, cfg)
	if err != nil {
		t.Fatalf("load v2 manifest: %v", err)
	}
	if manifest.Schema != 2 {
		t.Errorf("schema: %d want 2", manifest.Schema)
	}
	if manifest.Closure != nodePath {
		t.Errorf("closure: %q want %q", manifest.Closure, nodePath)
	}
	if manifest.FillSetup {
		t.Errorf("fill_setup: %v want false", manifest.FillSetup)
	}
}

// TestManifestSchema1IsRefused tests that only the pinned schema is read.
func TestManifestSchema1IsRefused(t *testing.T) {
	headLake := t.TempDir()
	m := map[string]any{"schema_version": 1, "job_id": "test", "cmd": "/bin/sh", "args": []string{}, "env": map[string]string{},
		"cwd": "/tmp", "inputs": []string{}, "outputs": []string{}}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)
	if _, _, err := loadManifest(manifestPath, Config{Workspace: headLake, LakeDir: headLake}); err == nil {
		t.Fatal("a schema 1 manifest was accepted")
	}
}

// TestManifestUnknownFields tests that unknown fields are rejected.
func TestManifestUnknownFields(t *testing.T) {
	headLake := t.TempDir()
	cfg := Config{Workspace: headLake, LakeDir: headLake}

	// Create a manifest with an unknown field.
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "test",
		"cmd":            "/bin/sh",
		"args":           []string{},
		"env":            map[string]string{},
		"cwd":            "/tmp",
		"inputs":         []string{},
		"outputs":        []string{},
		"unknown_field":  "should fail",
	}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)

	// Try to load and expect an error.
	_, _, err := loadManifest(manifestPath, cfg)
	if err == nil {
		t.Fatal("expected error for unknown fields, got nil")
	}
	if err.Error() != "parse manifest v2: json: unknown field \"unknown_field\"" {
		t.Errorf("error: %v", err)
	}
}

// TestManifestV2MissingClosure tests that a schema 2 manifest without a
// closure is rejected.
func TestManifestV2MissingClosure(t *testing.T) {
	headLake := t.TempDir()
	cfg := Config{Workspace: headLake, LakeDir: headLake}

	// Create a schema 2 manifest without closure.
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "test",
		"cmd":            "/bin/sh",
		"args":           []string{},
		"env":            map[string]string{},
		"cwd":            "/tmp",
		"inputs":         []string{},
		"fill_setup":     false,
		"outputs":        []string{},
	}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)

	// Try to load and expect an error.
	_, _, err := loadManifest(manifestPath, cfg)
	if err == nil {
		t.Fatal("expected error for missing closure, got nil")
	}
	if err.Error() != "schema 2 manifest requires closure" {
		t.Errorf("error: %v", err)
	}
}

// TestNodePathValidation tests that node paths outside lake_dir are rejected.
func TestNodePathValidation(t *testing.T) {
	headLake := t.TempDir()
	cfg := Config{Workspace: headLake, LakeDir: headLake}

	// Create a closure node with a path outside lake_dir.
	node := closure.Node{
		Schema: 1,
		Imports: []closure.Import{
			{
				Module: "BadModule",
				Node:   "/tmp/BadNode.json", // Outside lake_dir
				Arts: [][]string{
					{filepath.Join(headLake, ".lake", "build", "lib", "Bad.olean")},
				},
			},
		},
	}
	nodeBytes, _ := json.Marshal(node)

	// Create the node file.
	nodeDir := filepath.Join(headLake, ".lake", "dist", "closures", "std")
	_ = os.MkdirAll(nodeDir, 0o755)
	nodePath := filepath.Join(nodeDir, "Bad.json")
	_ = os.WriteFile(nodePath, nodeBytes, 0o644)

	// Create a manifest.
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "test",
		"cmd":            "/bin/sh",
		"args":           []string{},
		"env":            map[string]string{},
		"cwd":            "/tmp",
		"inputs":         []string{},
		"closure":        nodePath,
		"fill_setup":     false,
		"outputs":        []string{},
	}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)

	// Try to load and expect an error about bad node path.
	_, _, err := loadManifest(manifestPath, cfg)
	if err == nil {
		t.Fatal("expected error for node path outside lake_dir, got nil")
	}
	if err.Error() != "validate closure node: import 0: node path \"/tmp/BadNode.json\" outside lake_dir or contains traversal" {
		t.Errorf("error: %v", err)
	}
}

// TestNodePathTraversalValidation tests that node paths with ".." are
// rejected.
func TestNodePathTraversalValidation(t *testing.T) {
	headLake := t.TempDir()
	cfg := Config{Workspace: headLake, LakeDir: headLake}

	// Create a closure node with a ".." in the path.
	node := closure.Node{
		Schema: 1,
		Imports: []closure.Import{
			{
				Module: "BadModule",
				Node:   filepath.Join(headLake, "..", "Escape.json"), // Contains ".."
				Arts: [][]string{
					{filepath.Join(headLake, ".lake", "build", "lib", "Bad.olean")},
				},
			},
		},
	}
	nodeBytes, _ := json.Marshal(node)

	// Create the node file.
	nodeDir := filepath.Join(headLake, ".lake", "dist", "closures", "std")
	_ = os.MkdirAll(nodeDir, 0o755)
	nodePath := filepath.Join(nodeDir, "Escape.json")
	_ = os.WriteFile(nodePath, nodeBytes, 0o644)

	// Create a manifest.
	m := map[string]any{
		"schema_version": 2,
		"job_id":         "test",
		"cmd":            "/bin/sh",
		"args":           []string{},
		"env":            map[string]string{},
		"cwd":            "/tmp",
		"inputs":         []string{},
		"closure":        nodePath,
		"fill_setup":     false,
		"outputs":        []string{},
	}
	data, _ := json.Marshal(m)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	_ = os.WriteFile(manifestPath, data, 0o644)

	// Try to load and expect an error about traversal.
	_, _, err := loadManifest(manifestPath, cfg)
	if err == nil {
		t.Fatal("expected error for node path with traversal, got nil")
	}
	if err.Error() != "validate closure node: import 0: node path \""+filepath.Join(headLake, "..", "Escape.json")+"\" outside lake_dir or contains traversal" {
		t.Errorf("error: %v", err)
	}
}
