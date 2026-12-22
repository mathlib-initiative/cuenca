package worker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func TestSetupUploadLargerThanOld128MiBLimit(t *testing.T) {
	s := executionWorker(t)
	rd, wr := io.Pipe()
	defer rd.Close()
	go func() {
		_, err := io.WriteString(wr, `{"paths":[`)
		entry := `"/head/.lake/` + strings.Repeat("x", 768<<10) + `"`
		for i := 0; i < 192 && err == nil; i++ {
			if i > 0 {
				_, err = io.WriteString(wr, ",")
			}
			if err == nil {
				_, err = io.WriteString(wr, entry)
			}
		}
		if err == nil {
			_, err = io.WriteString(wr, ` ]}`)
		}
		_ = wr.CloseWithError(err)
	}()
	r := httptest.NewRequest(http.MethodPut, "/artifact/Aggregator.setup.json", rd)
	r.Header.Set("X-Head-Lake-Dir", "/head/.lake")
	w := httptest.NewRecorder()
	s.BlobMux().ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("large setup: %d %s", w.Code, w.Body)
	}
	f, err := os.Open(filepath.Join(s.cfg.LakeDir, "Aggregator.setup.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= 128<<20 {
		t.Fatalf("expected setup larger than old cap: %v %v", st, err)
	}
	prefix := make([]byte, len(s.cfg.LakeDir)+32)
	n, _ := f.Read(prefix)
	if !bytes.Contains(prefix[:n], []byte(s.cfg.LakeDir+"/")) {
		t.Fatal("large setup paths not translated")
	}
}

func TestLargeSetupUploadTranslatesImportClosure(t *testing.T) {
	s := executionWorker(t)
	var payload bytes.Buffer
	payload.WriteString(`{"importArts":{`)
	for i := range 70000 {
		if i != 0 {
			payload.WriteByte(',')
		}
		fmt.Fprintf(&payload, `"M%d":[["/head/.lake/%sM%d.olean"]]`, i, strings.Repeat("long/", 50), i)
	}
	payload.WriteString(`}}`)
	if payload.Len() <= 16<<20 {
		t.Fatal("fixture must exceed the old setup limit")
	}
	r := httptest.NewRequest(http.MethodPut, "/artifact/FinalCheck.setup.json", bytes.NewReader(payload.Bytes()))
	r.Header.Set("X-Head-Lake-Dir", "/head/.lake")
	w := httptest.NewRecorder()
	s.BlobMux().ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	got, err := os.ReadFile(filepath.Join(s.cfg.LakeDir, "FinalCheck.setup.json"))
	if err != nil || !json.Valid(got) || bytes.Contains(got, []byte("/head/.lake/")) || !bytes.Contains(got, []byte(s.cfg.LakeDir+"/long/")) {
		t.Fatalf("large import closure was not translated: %v", err)
	}
}

func TestOversizedSetupUploadPreservesFile(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		s := executionWorker(t)
		dst := filepath.Join(s.cfg.LakeDir, "M.setup.json")
		if err := os.WriteFile(dst, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		payload := bytes.Repeat([]byte(" "), setupUploadLimit+1)
		copy(payload, "[]")
		if compressed {
			enc, err := zstd.NewWriter(nil)
			if err != nil {
				t.Fatal(err)
			}
			payload = enc.EncodeAll(payload, nil)
			enc.Close()
		}
		r := httptest.NewRequest(http.MethodPut, "/artifact/M.setup.json", bytes.NewReader(payload))
		r.Header.Set("X-Head-Lake-Dir", "/head/.lake")
		if compressed {
			r.Header.Set("Content-Encoding", "zstd")
		}
		w := httptest.NewRecorder()
		s.BlobMux().ServeHTTP(w, r)
		if w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("compressed=%v: got %d: %s", compressed, w.Code, w.Body)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != "original" {
			t.Fatalf("replaced artifact with truncated data: %q, %v", got, err)
		}
	}
}

func TestOfflineSetupAndCommandUseTheSameToolchainPath(t *testing.T) {
	s := executionWorker(t)
	s.cfg.Executor.Mode = "offline"
	s.cfg.ToolchainRoot = t.TempDir()
	s.cfg.Toolchain = filepath.Join(s.cfg.ToolchainRoot, "bin")
	library := filepath.Join(s.cfg.ToolchainRoot, "lib", "plugin.so")
	if err := os.MkdirAll(filepath.Dir(library), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(library, []byte("plugin"), 0644); err != nil {
		t.Fatal(err)
	}
	roots := &pb.HeadRoots{Workspace: "/head", LakeHome: "/head/.lake", Toolchain: "/opt/lean/bin", ToolchainRoot: "/opt/lean"}
	payload := `{"plugins":["/opt/lean/lib/plugin.so"],"source":"/head/Main.lean"}`
	request := httptest.NewRequest(http.MethodPut, "/artifact/Main.setup.json", strings.NewReader(payload))
	request.Header.Set("X-Head-Workspace", roots.Workspace)
	request.Header.Set("X-Head-Lake-Dir", roots.LakeHome)
	request.Header.Set("X-Head-Toolchain", roots.Toolchain)
	request.Header.Set("X-Head-Toolchain-Root", roots.ToolchainRoot)
	response := httptest.NewRecorder()
	s.BlobMux().ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatal(response.Code, response.Body)
	}
	content, err := os.ReadFile(filepath.Join(s.cfg.LakeDir, "Main.setup.json"))
	if err != nil || !bytes.Contains(content, []byte(`/opt/lean/lib/plugin.so`)) || bytes.Contains(content, []byte(s.cfg.ToolchainRoot)) {
		t.Fatalf("setup: %s %v", content, err)
	}
	tr := s.translatorFor(roots)
	if tr.TranslateString("/opt/lean/bin/lean") != "/opt/lean/bin/lean" || tr.TranslateArgs([]string{"--plugin=/opt/lean/lib/plugin.so"})[0] != "--plugin=/opt/lean/lib/plugin.so" || tr.TranslateEnv(map[string]string{"LEAN_SYSROOT": "/opt/lean"})["LEAN_SYSROOT"] != "/opt/lean" {
		t.Fatal("command and setup paths differ")
	}
	if !s.pathCache(roots).has("/opt/lean/lib/plugin.so") {
		t.Fatal("host cannot read installed input")
	}
}
