package client

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSubmitSendsTheBuildRequest(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	var bodies, headers []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		headers = append(headers, fmt.Sprintf("%s %s %s|%s|%s|%d|%v", r.Method, r.URL.Path, r.Header.Get("Authorization"),
			r.Header.Get("Content-Type"), r.Header.Get("User-Agent"), r.ContentLength, r.TransferEncoding))
		w.Write([]byte(`{"state":"queued","request":{"request_id":"rh-1","targets":[]}}` + "\n"))
	}))
	defer server.Close()
	// Command options can come before, between and after the positionals.
	h.expect(0, "--url", server.URL+"/", "--token-file", token, "submit", "--target", "A", "rh", "--warnings-as-errors",
		testCommit, "--request-id", "rh-1", "--target", "B")
	h.expect(0, "--url", server.URL, "--token-file", token, "submit", "rh", testCommit, "--request-id", "rh-1")
	want := []string{
		`{"commit":"` + testCommit + `","project":"rh","request_id":"rh-1","targets":["A","B"],"warnings_as_errors":true}`,
		`{"commit":"` + testCommit + `","project":"rh","request_id":"rh-1","targets":[]}`,
	}
	for i := range want {
		if bodies[i] != want[i] {
			t.Errorf("body %d: %s", i, bodies[i])
		}
		header := fmt.Sprintf("POST /v1/repo-builds Bearer %s|application/json|cuenca-client/development|%d|[]",
			strings.Repeat("t", 40), len(want[i]))
		if headers[i] != header {
			t.Errorf("request %d: %s", i, headers[i])
		}
	}
	if h.stderr.String() != "request_id=rh-1\n" {
		t.Errorf("stderr %q", h.stderr)
	}
	if h.stdout.String() != "{\n  \"state\": \"queued\",\n  \"request\": {\n    \"request_id\": \"rh-1\",\n    \"targets\": []\n  }\n}\n" {
		t.Errorf("stdout %q", h.stdout)
	}
}

// sequence serves one reply after another and repeats the last one.
func sequence(replies ...string) http.HandlerFunc {
	var mu sync.Mutex
	next := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply := replies[min(next, len(replies)-1)]
		next++
		if status, ok := strings.CutPrefix(reply, "HTTP "); ok {
			var code int
			fmt.Sscan(status, &code)
			w.WriteHeader(code)
			return
		}
		w.Write([]byte(reply))
	}
}

// cacheFixture is a service with one terminal build and a published native
// cache, and an object store that serves the artifacts.
type cacheFixture struct {
	t           *testing.T
	api         *httptest.Server
	mu          sync.Mutex
	status      string
	mapping     string
	objects     map[string]string
	grantURL    string
	failOnce    map[string]int
	reads       [][]string
	fetches     []string
	objAuth     []string
	beforeFetch func()
	// served and tamper replace the bytes on the wire, not the declared ones.
	served string
	tamper map[string]string
}

const testMap = `"2026-03-17"
["0123456789abcdef", {"o": 1, "t": "fedcba9876543210.olean"}]
["1111111111111111", [true, null, 1, "aaaaaaaaaaaaaaaa", {"deep": [18446744073709551615]}]]
`

func newCacheFixture(h *harness) *cacheFixture {
	f := &cacheFixture{t: h.t, mapping: testMap, grantURL: "https://objects.test/%s?signature=secret",
		failOnce: map[string]int{}, tamper: map[string]string{}, objects: map[string]string{
			"0000000000000001.art":   "first artifact",
			"aaaaaaaaaaaaaaaa":       "second",
			"fedcba9876543210.olean": "olean bytes",
			"ffffffffffffffff.art":   "largest",
		}}
	f.status = `{"request":{"request_id":"rh-1"},` +
		`"result":{"version":1,"request_id":"rh-1","state":"failed","failure":"build","settled":true},` +
		`"controller":{"state":"failed","cache":{"state":"published","ack":{"accepted_map_sha256":"` + f.digest() + `"}}}}`
	h.tlsServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.beforeFetch != nil {
			f.beforeFetch()
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		name := strings.TrimPrefix(r.URL.Path, "/")
		f.fetches = append(f.fetches, name)
		f.objAuth = append(f.objAuth, r.Header.Get("Authorization"))
		if r.URL.Query().Get("signature") != "secret" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if f.failOnce[name] > 0 {
			f.failOnce[name]--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if data, ok := f.tamper[name]; ok {
			w.Write([]byte(data))
			return
		}
		w.Write([]byte(f.objects[name]))
	}), "objects.test")
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/v1/repo-builds/rh-1":
			w.Write([]byte(f.status))
		case "/v1/repo-builds/rh-1/log":
			w.Write([]byte("line one\n"))
		case "/v1/repo-builds/rh-1/cache":
			fmt.Fprintf(w, `{"version":1,"request_id":"rh-1","private_cache_only":true,"accepted_map_sha256":%q,`+
				`"map_schema":"2026-03-17","map_bytes":%d,"artifact_count":%d}`, f.digest(), len(f.mapping), len(f.objects))
		case "/v1/repo-builds/rh-1/cache/map":
			if f.served != "" {
				w.Write([]byte(f.served))
				return
			}
			w.Write([]byte(f.mapping))
		case "/v1/repo-builds/rh-1/cache/read":
			body, _ := io.ReadAll(r.Body)
			reply, err := decodeObject(body, "")
			if err != nil {
				f.t.Errorf("read body %s", body)
				return
			}
			var batch, grants []string
			for _, item := range reply["artifacts"].([]any) {
				name := item.(string)
				batch = append(batch, name)
				data := f.objects[name]
				sum := sha256.Sum256([]byte(data))
				grants = append(grants, fmt.Sprintf(`{"name":%q,"method":"GET","lake_hash":%q,"bytes":%d,"sha256":%q,"url":%q,"expires_in":300}`,
					name, strings.SplitN(name, ".", 2)[0], len(data), hex.EncodeToString(sum[:]), fmt.Sprintf(f.grantURL, name)))
			}
			f.reads = append(f.reads, batch)
			fmt.Fprintf(w, `{"version":1,"accepted_map_sha256":%q,"artifacts":[%s]}`, f.digest(), strings.Join(grants, ","))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	h.t.Cleanup(f.api.Close)
	return f
}

func (f *cacheFixture) digest() string {
	sum := sha256.Sum256([]byte(f.mapping))
	return hex.EncodeToString(sum[:])
}

func digestText(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCollectWithCacheWritesTheCacheLayout(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	f := newCacheFixture(h)
	f.failOnce["aaaaaaaaaaaaaaaa"] = 1
	output := filepath.Join(h.dir, "result")
	// A failed build is collected completely and keeps its failure status.
	h.expect(1, "--url", f.api.URL, "--token-file", token, "--cache-origin", "https://OBJECTS.test:443",
		"collect", "rh-1", "--output", output, "--cache")

	names := make([]string, 0, len(f.objects))
	var total int
	for name, data := range f.objects {
		names = append(names, name)
		total += len(data)
		if got := readFile(t, filepath.Join(output, "cache", "artifacts", name)); got != data {
			t.Errorf("artifact %s: %q", name, got)
		}
	}
	sort.Strings(names)
	if len(f.reads) != 2 || strings.Join(f.reads[0], ",") != strings.Join(names, ",") || strings.Join(f.reads[1], ",") != "aaaaaaaaaaaaaaaa" {
		t.Errorf("grant batches %v", f.reads)
	}
	for _, auth := range f.objAuth {
		if auth != "" {
			t.Fatalf("an object request carried an Authorization header")
		}
	}
	if len(f.fetches) != len(names)+1 {
		t.Errorf("object fetches %v", f.fetches)
	}
	if readFile(t, filepath.Join(output, "result.json")) != f.status || readFile(t, filepath.Join(output, "build.log")) != "line one\n" ||
		readFile(t, filepath.Join(output, "cache", "outputs.jsonl")) != f.mapping {
		t.Errorf("collected files differ")
	}
	cache := fmt.Sprintf(`{"accepted_map_sha256":%q,"artifact_bytes":%d,"artifact_count":4,"map_bytes":%d,"private_cache_only":true,"version":1}`,
		f.digest(), total, len(f.mapping))
	files := fmt.Sprintf(`{"build.log":{"bytes":9,"sha256":%q},"result.json":{"bytes":%d,"sha256":%q}}`,
		digestText("line one\n"), len(f.status), digestText(f.status))
	collection := fmt.Sprintf(`{"cache":%s,"cache_state":"published","files":%s,"log":"available","request_id":"rh-1","state":"failed","version":1}`+"\n",
		cache, files)
	if got := readFile(t, filepath.Join(output, "collection.json")); got != collection {
		t.Errorf("collection.json\n%s\nwant\n%s", got, collection)
	}
	var artifacts []string
	for _, name := range names {
		artifacts = append(artifacts, fmt.Sprintf(`%q:{"bytes":%d,"sha256":%q}`, name, len(f.objects[name]), digestText(f.objects[name])))
	}
	manifest := fmt.Sprintf(`{"accepted_map_sha256":%q,"artifact_bytes":%d,"artifact_count":4,"artifacts":{%s},"map_bytes":%d,"private_cache_only":true,"version":1}`+"\n",
		f.digest(), total, strings.Join(artifacts, ","), len(f.mapping))
	if got := readFile(t, filepath.Join(output, "cache", "manifest.json")); got != manifest {
		t.Errorf("manifest.json\n%s\nwant\n%s", got, manifest)
	}
	stdout := fmt.Sprintf(`{
  "version": 1,
  "request_id": "rh-1",
  "state": "failed",
  "log": "available",
  "files": {
    "result.json": {
      "bytes": %d,
      "sha256": %q
    },
    "build.log": {
      "bytes": 9,
      "sha256": %q
    }
  },
  "cache_state": "published",
  "cache": {
    "version": 1,
    "accepted_map_sha256": %q,
    "map_bytes": %d,
    "private_cache_only": true,
    "artifact_count": 4,
    "artifact_bytes": %d
  }
}
`, len(f.status), digestText(f.status), digestText("line one\n"), f.digest(), len(f.mapping), total)
	if h.stdout.String() != stdout {
		t.Errorf("stdout\n%s", h.stdout)
	}
	entries, err := os.ReadDir(filepath.Join(output, "cache", "artifacts"))
	if err != nil || len(entries) != len(names) {
		t.Errorf("artifact directory has temporary files: %v", entries)
	}
}

func TestCollectRefusesUnverifiedCacheData(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(f *cacheFixture)
		want   string
		code   int
	}{
		{name: "artifact bytes", change: func(f *cacheFixture) { f.tamper["aaaaaaaaaaaaaaaa"] = "SECOND" },
			want: "cache artifact bytes differ", code: 7},
		{name: "artifact length", change: func(f *cacheFixture) { f.tamper["aaaaaaaaaaaaaaaa"] = "longer bytes" },
			want: "cache artifact response length differs", code: 7},
		{name: "unconfigured grant origin", change: func(f *cacheFixture) { f.grantURL = "https://elsewhere.test/%s?signature=secret" },
			want: "cache grant origin is not configured; supply --cache-origin", code: 7},
		{name: "persistent failure", change: func(f *cacheFixture) { f.failOnce["aaaaaaaaaaaaaaaa"] = 2 },
			want: "native cache download failed", code: 5},
		{name: "mapping bytes", change: func(f *cacheFixture) { f.served = strings.Replace(testMap, "1111", "2222", 1) },
			want: "native cache mapping bytes differ", code: 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			token := h.tokenFile(strings.Repeat("t", 40))
			f := newCacheFixture(h)
			// The metadata and grants keep the accepted values; only the served data changes.
			c.change(f)
			output := filepath.Join(h.dir, "result")
			h.expect(c.code, "--url", f.api.URL, "--token-file", token, "--cache-origin", "https://objects.test",
				"collect", "rh-1", "--output", output, "--cache")
			if h.stderr.String() != "cuenca-client: "+c.want+"\n" {
				t.Errorf("stderr %q", h.stderr)
			}
			// A failed collect removes the directory that it created, so
			// that the same command can run again.
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Errorf("a failed collect left its output directory: %v", err)
			}
		})
	}
}

func TestCollectWithoutLogOrCache(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	status := statusJSON("rh-1", `"state":"cancelled","settled":true`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/repo-builds/rh-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(status))
	}))
	defer server.Close()
	output := filepath.Join(h.dir, "out")
	h.expect(3, "--url", server.URL, "--token-file", token, "collect", "rh-1", "--output", output)
	want := fmt.Sprintf(`{"cache_state":"unavailable","files":{"result.json":{"bytes":%d,"sha256":%q}},"log":"unavailable",`+
		`"request_id":"rh-1","state":"cancelled","version":1}`+"\n", len(status), digestText(status))
	if got := readFile(t, filepath.Join(output, "collection.json")); got != want {
		t.Errorf("collection.json %s", got)
	}
	if _, err := os.Stat(filepath.Join(output, "build.log")); !os.IsNotExist(err) {
		t.Errorf("a missing log created build.log")
	}
	if mode(t, output) != 0o700 {
		t.Errorf("output mode %v", mode(t, output))
	}
	h.expect(7, "--url", server.URL, "--token-file", token, "collect", "rh-1", "--output", output)
	if h.stderr.String() != "cuenca-client: the output directory "+output+" already exists\n" {
		t.Errorf("existing output stderr %q", h.stderr)
	}
	status = statusJSON("rh-1", `"state":"running","settled":false`)
	h.expect(7, "--url", server.URL, "--token-file", token, "collect", "rh-1", "--output", output+"2")
	if h.stderr.String() != "cuenca-client: the build has not ended\ncuenca-client: next: cuenca-client --url "+server.URL+" wait rh-1\n" {
		t.Errorf("running stderr %q", h.stderr)
	}
	status = statusJSON("rh-2", `"state":"failed","settled":true`)
	h.expect(5, "--url", server.URL, "--token-file", token, "collect", "rh-1", "--output", output+"3")
	if h.stderr.String() != "cuenca-client: service returned another request\n" {
		t.Errorf("other request stderr %q", h.stderr)
	}
}

func TestReadMapNames(t *testing.T) {
	dir := realDir(t)
	read := func(content string) ([]string, error) {
		path := filepath.Join(dir, "map")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return readMapNames(path)
	}
	names, err := read(testMap)
	want := "0000000000000001.art,aaaaaaaaaaaaaaaa,fedcba9876543210.olean,ffffffffffffffff.art"
	if err != nil || strings.Join(names, ",") != want {
		t.Fatalf("names %v, %v", names, err)
	}
	if names, err := read(`"2026-03-17"` + "\n" + `["0123456789abcdef", null]`); err != nil || len(names) != 0 {
		t.Errorf("a last line without newline: %v, %v", names, err)
	}
	deep := strings.Repeat("[", 66) + strings.Repeat("]", 66)
	for _, content := range []string{
		`"2026-01-01"` + "\n",
		"",
		`"2026-03-17"` + "\n\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", 1] []` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789ABCDEF", 1]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", 1]` + "\n" + `["0123456789abcdef", 2]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", -1]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", 1.0]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", 18446744073709551616]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", "../escape"]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", ` + deep + `]` + "\n",
		`"2026-03-17"` + "\n" + `["0123456789abcdef", "` + strings.Repeat("a", 8<<20) + `"]` + "\n",
	} {
		if _, err := read(content); err == nil || message(err) != "invalid native cache mapping" {
			t.Errorf("%.60q: error %v", content, err)
		}
	}
}

func TestCollectBatchesGrantsAndDownloadsConcurrently(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	f := newCacheFixture(h)
	f.objects = map[string]string{}
	var mapping strings.Builder
	mapping.WriteString("\"2026-03-17\"\n")
	for i := range 19 {
		name := fmt.Sprintf("%016x.art", i+1)
		f.objects[name] = "artifact " + name
		fmt.Fprintf(&mapping, "[\"%016x\",%q]\n", i+1, name)
	}
	f.mapping = mapping.String()
	f.status = strings.ReplaceAll(f.status, digestText(testMap), f.digest())
	f.failOnce["0000000000000001.art"] = 1
	f.failOnce["0000000000000002.art"] = 1
	// The first batch cannot finish unless all 16 downloads run together.
	var mu sync.Mutex
	entered := 0
	ready := make(chan struct{})
	f.beforeFetch = func() {
		mu.Lock()
		entered++
		if entered == 16 {
			close(ready)
		}
		mu.Unlock()
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			t.Error("downloads did not run concurrently")
		}
	}
	output := filepath.Join(h.dir, "result")
	h.expect(1, "--url", f.api.URL, "--token-file", token, "--cache-origin", "https://objects.test",
		"collect", "rh-1", "--output", output, "--cache")
	if len(f.reads) != 3 || len(f.reads[0]) != 16 || len(f.reads[1]) != 2 || len(f.reads[2]) != 3 {
		t.Fatalf("grant batches %v", f.reads)
	}
	for name, data := range f.objects {
		if got := readFile(t, filepath.Join(output, "cache", "artifacts", name)); got != data {
			t.Errorf("artifact %s differs", name)
		}
	}
}
