package setupjson

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

func TestIsSetupJSON(t *testing.T) {
	if !IsSetupJSON("/x/y/foo.setup.json") {
		t.Error("expected positive match")
	}
	if !IsSetupJSON("/x/y/foo.irsetup.json") {
		t.Error("deferred compilation setup must also be translated")
	}
	if IsSetupJSON("/x/y/foo.olean") {
		t.Error("olean wrongly classified as setup.json")
	}
}

func TestTranslateEscapedRootsAndPreserveNumbers(t *testing.T) {
	head := "/head/quoted\"root"
	worker := "/worker/quoted\"root\\name"
	tr := pathmap.New(head, "", "", "", pathmap.WorkerRoots{Workspace: worker})
	input := []byte(`{"path":"/head/quoted\"root/Foo.olean","counter":9007199254740993}`)
	got, err := Translate(input, tr)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Path    string
		Counter uint64
	}
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("invalid JSON: %s: %v", got, err)
	}
	if parsed.Path != worker+"/Foo.olean" || parsed.Counter != 9007199254740993 {
		t.Fatalf("bad translation: %s", got)
	}
}

func TestTranslateRejectsInvalidJSON(t *testing.T) {
	tr := pathmap.New("", "", "", "", pathmap.WorkerRoots{})
	if _, err := Translate([]byte(`{"path":"unterminated`), tr); err == nil {
		t.Fatal("accepted invalid JSON")
	}
}

func TestTranslate_RewritesEmbeddedPaths(t *testing.T) {
	tr := pathmap.New(
		"/workspace", "/workspace/.lake", "/tc/bin", "/tc",
		pathmap.WorkerRoots{
			Workspace: "/workspace", LakeDir: "/tmp/w/lh", Toolchain: "/tc/bin", ToolchainRoot: "/tc",
		},
	)
	// A JSON object in Lake's shape: the importArts values are arrays of
	// absolute head paths.
	in := []byte(`{
  "name": "Mathlib.Foo",
  "importArts": {
    "Mathlib.Init": [
      "/workspace/.lake/build/lib/lean/Mathlib/Init.olean",
      "/workspace/.lake/build/lib/lean/Mathlib/Init.ir"
    ]
  }
}`)
	raw, err := Translate(in, tr)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.Contains(got, "/tmp/w/lh/build/lib/lean/Mathlib/Init.olean") {
		t.Errorf("expected worker LakeDir rewrite\n got=%s", got)
	}
	if strings.Contains(got, "/workspace/.lake") {
		t.Errorf("head LakeDir should have been rewritten everywhere\n got=%s", got)
	}
}

func TestTranslate_NoChangeReturnsOriginalBytes(t *testing.T) {
	tr := pathmap.New("/a", "/a/.lake", "/tc/bin", "/tc",
		pathmap.WorkerRoots{Workspace: "/a", LakeDir: "/a/.lake", Toolchain: "/tc/bin", ToolchainRoot: "/tc"},
	)
	in := []byte(`{"name":"X","importArts":{}}`)
	got, err := Translate(in, tr)
	if err != nil {
		t.Fatal(err)
	}
	// Identical content → returns the same backing array to save a copy.
	if &in[0] != &got[0] {
		t.Error("expected same byte slice when translation is a no-op")
	}
}
