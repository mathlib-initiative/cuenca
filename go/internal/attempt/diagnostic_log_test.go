package attempt

import (
	"archive/tar"
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

func TestBuildArchiveReassemblesBoundedDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stub.log")
	w, err := diaglog.Open(path, diaglog.Limits{Prefix: 64, Tail: 64})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(w, strings.Repeat("start", 20)+strings.Repeat("middle", 200)+"final compiler panic\n")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := addFile(tw, path, "stub.log"); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	tr := tar.NewReader(&archive)
	h, err := tr.Next()
	if err != nil || h.Name != "stub.log" {
		t.Fatal(h, err)
	}
	b, err := io.ReadAll(tr)
	if err != nil || !bytes.HasPrefix(b, []byte("start")) || !bytes.Contains(b, []byte("omitted")) || !bytes.HasSuffix(b, []byte("final compiler panic\n")) {
		t.Fatalf("archive lost retained diagnostics: %q %v", b, err)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatal("unexpected sidecar in archive", err)
	}
}
