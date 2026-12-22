package stub

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
)

// writeTestManifest writes a job's closure node without imports below
// lakeDir, and at path a manifest of the pinned schema that names it. fields
// holds the job's own fields (job_id, cmd, args, env, cwd, inputs, outputs).
func writeTestManifest(t testing.TB, lakeDir, path string, fields map[string]any) {
	t.Helper()
	node := filepath.Join(lakeDir, ".lake", "dist", "closures", "test", fields["job_id"].(string)+".json")
	if err := os.MkdirAll(filepath.Dir(node), 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(closure.Node{Schema: closure.NodeSchema, Imports: []closure.Import{}})
	if err := os.WriteFile(node, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{"schema_version": ManifestSchema, "closure": node, "fill_setup": false}
	maps.Copy(m, fields)
	data, _ = json.Marshal(m)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// WriteTestManifest gives the external test package the same helper.
var WriteTestManifest = writeTestManifest
