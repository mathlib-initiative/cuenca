package setupjson

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

// A retained build recipe can validate the streaming path without recompiling
// the project or modifying the retained workspace.
func TestCapturedSetupRecipe(t *testing.T) {
	path := os.Getenv("CUENCA_SETUP_SAMPLE")
	if path == "" {
		t.Skip("set CUENCA_SETUP_SAMPLE and its head/worker Lake roots")
	}
	head, worker := os.Getenv("CUENCA_SETUP_HEAD_LAKE"), os.Getenv("CUENCA_SETUP_WORKER_LAKE")
	if head == "" || worker == "" {
		t.Fatal("sample Lake roots are required")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := pathmap.New("", head, "", "", pathmap.WorkerRoots{LakeDir: worker})
	if err := TranslateStream(io.Discard, artifactio.LimitReader(f, MaxBytes), tr); err != nil {
		t.Fatal(err)
	}
}

func TestTranslatedSetupSizeBoundary(t *testing.T) {
	tr := pathmap.New("/h", "/h/.lake", "", "", pathmap.WorkerRoots{Workspace: "/long-worker-root", LakeDir: "/long-worker-root/cache"})
	input := `["/h/.lake/A"]`
	want := `["/long-worker-root/cache/A"]`
	var out bytes.Buffer
	if err := translateStream(&out, strings.NewReader(input), tr, len(want)); err != nil || out.String() != want {
		t.Fatalf("exact output bound: %q %v", out.String(), err)
	}
	if err := translateStream(io.Discard, strings.NewReader(input), tr, len(want)-1); !errors.Is(err, artifactio.ErrTooLarge) {
		t.Fatalf("expanded output overflow must have typed size error: %v", err)
	}
}

func TestStreamTranslation(t *testing.T) {
	tr := pathmap.New("/head", "/head/.lake", "", "", pathmap.WorkerRoots{Workspace: "/worker", LakeDir: "/worker/cache"})
	input := `{"future":[9007199254740993,1.2300e+40,"/head/.lake/A",null,true,{"escaped":"\/head\/file"}]}`
	var out bytes.Buffer
	if err := TranslateStream(&out, strings.NewReader(input), tr); err != nil {
		t.Fatal(err)
	}
	want := `{"future":[9007199254740993,1.2300e+40,"/worker/cache/A",null,true,{"escaped":"/worker/file"}]}`
	if out.String() != want {
		t.Fatal(out.String())
	}
	for _, bad := range []string{`{"x":}`, `[] false`, `[1,]`, `"` + strings.Repeat("x", (1<<20)+1) + `"`, strings.Repeat("[", 130) + "0" + strings.Repeat("]", 130)} {
		if err := TranslateStream(io.Discard, strings.NewReader(bad), tr); err == nil {
			t.Fatal("accepted invalid or oversized JSON")
		}
	}
}
