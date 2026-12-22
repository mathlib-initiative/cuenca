package closure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// leanSetup is a setup file as Lake 4.33.1 writes it: options is an object,
// plugins is an array of objects, imports? is omitted.
const leanSetup = `{"dynlibs":["/w/libfoo.so"],"importArts":{},"isModule":false,"name":"Chain.B","options":{"maxHeartbeats":"400000"},"package":"wrappedExecManifest","plugins":[{"path":"/w/plugin.so","opts":[]}]}`

func fillSetup(t *testing.T, arts map[string][][]string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := FillSetup(&out, []byte(leanSetup), arts); err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatalf("filled setup is not valid JSON: %v", err)
	}
	return v
}

func TestFillSetupMatchesLeanShape(t *testing.T) {
	arts := map[string][][]string{
		"Chain.A": {{"/w/A.olean", "/w/A.olean.server"}, {"/w/A.ir.sig", "/w/A.ir"}},
		"Init":    {{"/w/Init.olean"}, {}},
	}
	got := fillSetup(t, arts)
	var want map[string]any
	_ = json.Unmarshal([]byte(leanSetup), &want)
	want["importArts"] = map[string]any{
		"Chain.A": []any{[]any{"/w/A.olean", "/w/A.olean.server"}, []any{"/w/A.ir.sig", "/w/A.ir"}},
		"Init":    []any{[]any{"/w/Init.olean"}, []any{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("filled setup differs as parsed JSON:\n got %v\nwant %v", got, want)
	}
	// Other fields keep their JSON shape, not a re-typed one.
	if _, ok := got["options"].(map[string]any); !ok {
		t.Errorf("options is %T, want object", got["options"])
	}
	if plugins := got["plugins"].([]any); len(plugins) != 1 {
		t.Errorf("plugins = %v", got["plugins"])
	}
}

func TestFillSetupDoesNotModifyArts(t *testing.T) {
	arts := map[string][][]string{"M": {{"/w/M.olean"}, nil}}
	got := fillSetup(t, arts)
	if arts["M"][1] != nil {
		t.Errorf("FillSetup modified the caller's arts: %v", arts["M"])
	}
	if want := []any{[]any{"/w/M.olean"}, []any{}}; !reflect.DeepEqual(got["importArts"].(map[string]any)["M"], want) {
		t.Errorf("nil group encoded as %v", got["importArts"])
	}
}

func TestFillSetupEmptyArts(t *testing.T) {
	got := fillSetup(t, map[string][][]string{})
	if m, ok := got["importArts"].(map[string]any); !ok || len(m) != 0 {
		t.Errorf("importArts = %v", got["importArts"])
	}
}

func TestFillSetupGuards(t *testing.T) {
	arts := map[string][][]string{"M": {{"/w/M.olean"}}}
	cases := map[string]struct {
		content string
		want    string
	}{
		"invalid":          {`{"importArts": `, "invalid setup JSON"},
		"trailing":         {leanSetup + ` {}`, "trailing data"},
		"trailing garbage": {leanSetup + ` !`, "trailing data"},
		"no importArts":    {`{"name":"X","options":{}}`, "no importArts"},
		"importArts array": {`{"name":"X","importArts":[]}`, "invalid setup JSON"},
		"already filled":   {strings.Replace(leanSetup, `"importArts":{}`, `"importArts":{"M":[["/w/M.olean"],[]]}`, 1), "already non-empty"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := FillSetup(&out, []byte(tc.content), arts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("a refused fill wrote %d bytes", out.Len())
			}
		})
	}
}

func TestFillSetupStreamsBeyondUploadLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "B.setup.json")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	const modules = 16_384
	// Share this string across the input map. The file exceeds 64 MiB,
	// while the actual input occupies only a few MiB of memory.
	artifact := "/w/" + strings.Repeat("x", 4086) + ".olean"
	arts := make(map[string][][]string, modules)
	for i := range modules {
		arts[fmt.Sprintf("Large.M%05d", i)] = [][]string{{artifact}, nil}
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stop := make(chan struct{})
	peakResult := make(chan uint64, 1)
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		peak := before.HeapAlloc
		for {
			select {
			case <-stop:
				peakResult <- peak
				return
			case <-ticker.C:
				var sample runtime.MemStats
				runtime.ReadMemStats(&sample)
				if sample.HeapAlloc > peak {
					peak = sample.HeapAlloc
				}
			}
		}
	}()
	err = FillSetup(out, []byte(leanSetup), arts)
	close(stop)
	peak := <-peakResult
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if after.HeapAlloc > peak {
		peak = after.HeapAlloc
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 64<<20 {
		t.Fatalf("setup is only %d bytes", info.Size())
	}
	// A whole-map JSON buffer alone exceeds this allowance. Check peak
	// live heap rather than cumulative allocation because the race runtime
	// deliberately drops pooled encoding buffers and raises TotalAlloc.
	if growth := peak - before.HeapAlloc; growth > 32<<20 {
		t.Fatalf("FillSetup grew the heap by %d bytes for a streamed %d-byte setup", growth, info.Size())
	}
	t.Logf("streamed %d bytes; allocated %d bytes, sampled peak heap growth %d bytes", info.Size(), after.TotalAlloc-before.TotalAlloc, peak-before.HeapAlloc)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		t.Fatalf("opening setup: %v %v", token, err)
	}
	count := 0
	lastModule := ""
	for dec.More() {
		field, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		if field != "importArts" {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if token, err := dec.Token(); err != nil || token != json.Delim('{') {
			t.Fatalf("opening importArts: %v %v", token, err)
		}
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				t.Fatal(err)
			}
			module := name.(string)
			if module <= lastModule {
				t.Fatalf("module order is not deterministic: %q after %q", module, lastModule)
			}
			lastModule = module
			var groups [][]string
			if err := dec.Decode(&groups); err != nil {
				t.Fatal(err)
			}
			if len(groups) != 2 || len(groups[0]) != 1 || groups[0][0] != artifact || groups[1] == nil || len(groups[1]) != 0 {
				t.Fatalf("incorrect streamed artifacts for %q", module)
			}
			count++
		}
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("unexpected trailing content: %v", err)
	}
	if count != modules {
		t.Fatalf("decoded %d modules, want %d", count, modules)
	}
}

type failingSetupWriter struct{}

func (failingSetupWriter) Write([]byte) (int, error) { return 0, errors.New("synthetic write failure") }

func TestWriteSetupJSONReturnsFlushError(t *testing.T) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(leanSetup), &top); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupJSON(failingSetupWriter{}, top, nil); err == nil || !strings.Contains(err.Error(), "synthetic write failure") {
		t.Fatalf("write failure lost: %v", err)
	}
}
