package objectstore

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 records each request and answers like S3 for one object.
type fakeS3 struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
	objects  map[string][]byte
	etags    map[string]string
	version  int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, body)
	key := r.URL.Path
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		data, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if m := r.Header.Get("If-Match"); m != "" && m != f.etags[key] {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set("ETag", f.etags[key])
		w.Header().Set("x-amz-meta-publisher", "native-lake")
		w.Header().Set("Content-Length", itoa(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case http.MethodPut:
		_, exists := f.objects[key]
		if (r.Header.Get("If-None-Match") == "*" && exists) || (r.Header.Get("If-Match") != "" && r.Header.Get("If-Match") != f.etags[key]) {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><Error><Code>PreconditionFailed</Code></Error>`))
			return
		}
		f.objects[key] = body
		f.version++
		f.etags[key] = `"e` + itoa(f.version) + `"`
		w.Header().Set("ETag", f.etags[key])
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func newFake(t *testing.T, public bool) (*fakeS3, Store) {
	fake := &fakeS3{objects: map[string][]byte{}, etags: map[string]string{}}
	server := httptest.NewTLSServer(fake)
	t.Cleanup(server.Close)
	store, err := New(Config{Endpoint: server.URL, Bucket: "cache-bucket", Public: public, AccessKey: "AKIDEXAMPLE", SecretKey: "secret", HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return fake, store
}

func TestSigningRegionForRequestsAndGrants(t *testing.T) {
	t.Setenv("AWS_REGION", "ignored")
	fake := &fakeS3{}
	server := httptest.NewTLSServer(fake)
	defer server.Close()
	cfg := Config{Endpoint: server.URL, Bucket: "cache-bucket", AccessKey: "AKIDEXAMPLE", SecretKey: "secret", HTTPClient: server.Client()}
	for _, tc := range []struct{ configured, want string }{{"", "auto"}, {"eu-west-2", "eu-west-2"}, {"us-east-2", "us-east-2"}} {
		cfg.Region = tc.configured
		store, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		key := "artifacts/owner/repo/0123456789abcdef.art"
		if _, err := store.Head(t.Context(), key); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		fake.mu.Lock()
		auth := fake.requests[len(fake.requests)-1].Header.Get("Authorization")
		fake.mu.Unlock()
		scope := "/" + tc.want + "/s3/aws4_request"
		if !strings.Contains(auth, scope) {
			t.Errorf("HEAD did not sign for %s", tc.want)
		}
		read, err := store.PresignGet(t.Context(), key, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		a := Artifact{Bytes: 3, SHA256: strings.Repeat("a", 64), MD5Base64: "AAAAAAAAAAAAAAAAAAAAAA=="}
		write, err := store.PresignPut(t.Context(), key, a, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		for method, raw := range map[string]string{"GET": read, "PUT": write} {
			u, err := url.Parse(raw)
			if err != nil || !strings.HasSuffix(u.Query().Get("X-Amz-Credential"), scope) {
				t.Errorf("presigned %s did not sign for %s", method, tc.want)
			}
		}
	}
	cfg.Region = "bad/region"
	if _, err := New(cfg); err == nil {
		t.Fatal("accepted malformed signing region")
	}
}

func TestPresignedUploadSignsExactlyTheGrantHeaders(t *testing.T) {
	_, store := newFake(t, false)
	data := []byte("artifact bytes")
	sha := sha256.Sum256(data)
	sum := md5.Sum(data)
	a := Artifact{Bytes: int64(len(data)), SHA256: hex.EncodeToString(sha[:]), MD5Base64: base64.StdEncoding.EncodeToString(sum[:])}
	raw, err := store.PresignPut(context.Background(), "artifacts/owner/repo/0123456789abcdef.art", a, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path != "/cache-bucket/artifacts/owner/repo/0123456789abcdef.art" || u.Scheme != "https" {
		t.Fatalf("presigned URL %v %v", u, err)
	}
	q := u.Query()
	signed := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	for _, header := range []string{"content-md5", "content-type", "host", "if-none-match", "x-amz-meta-sha256"} {
		found := false
		for _, s := range signed {
			found = found || s == header
		}
		if !found {
			t.Errorf("the signature does not cover %s: %v", header, signed)
		}
	}
	for _, s := range signed {
		if strings.HasPrefix(s, "x-amz-checksum") || s == "x-amz-sdk-checksum-algorithm" {
			t.Errorf("an SDK checksum header is signed: %s", s)
		}
	}
	if q.Get("X-Amz-Expires") != "300" || q.Get("X-Amz-Credential") == "" || strings.Contains(raw, "secret") {
		t.Fatalf("presigned query %v", q)
	}
}

func TestPresignedReadNeedsNoHeader(t *testing.T) {
	_, store := newFake(t, false)
	raw, err := store.PresignGet(context.Background(), "artifacts/owner/repo/0123456789abcdef.art", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if got := u.Query().Get("X-Amz-SignedHeaders"); got != "host" {
		t.Fatalf("a download must sign only the host: %q", got)
	}
	if _, err := store.PresignGet(context.Background(), "k", time.Hour); err == nil {
		t.Fatal("a lifetime over 900 seconds is refused")
	}
}

func TestConditionalWritesAndReads(t *testing.T) {
	fake, store := newFake(t, false)
	ctx := context.Background()
	if _, err := store.Head(ctx, "revisions/a.jsonl"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing head: %v", err)
	}
	if err := store.Put(ctx, "revisions/a.jsonl", []byte("one"), PutOptions{IfNoneMatch: true, Metadata: map[string]string{"publisher": "native-lake"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "revisions/a.jsonl", []byte("two"), PutOptions{IfNoneMatch: true}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("second create: %v", err)
	}
	head, err := store.Head(ctx, "revisions/a.jsonl")
	if err != nil || head.Size != 3 || head.ETag == "" || head.Metadata["publisher"] != "native-lake" {
		t.Fatalf("head %+v %v", head, err)
	}
	if err := store.Put(ctx, "revisions/a.jsonl", []byte("two"), PutOptions{IfMatch: `"other"`}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("stale replace: %v", err)
	}
	if err := store.Put(ctx, "revisions/a.jsonl", []byte("three"), PutOptions{IfMatch: head.ETag}); err != nil {
		t.Fatal(err)
	}
	body, object, err := store.Get(ctx, "revisions/a.jsonl", "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := ReadAll(body, 10)
	if err != nil || string(data) != "three" || object.Size != 5 {
		t.Fatalf("read %q %+v %v", data, object, err)
	}
	if _, _, err := store.Get(ctx, "revisions/a.jsonl", head.ETag); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("pinned read of a replaced object: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for i, r := range fake.requests {
		if r.Method != http.MethodPut {
			continue
		}
		if r.Header.Get("Content-MD5") == "" || r.Header.Get("Authorization") == "" || !strings.HasPrefix(r.URL.Path, "/cache-bucket/") {
			t.Errorf("request %d lacks Content-MD5, a signature or the path-style bucket", i)
		}
		for name := range r.Header {
			if strings.HasPrefix(strings.ToLower(name), "x-amz-checksum") {
				t.Errorf("request %d carries an SDK checksum header %s", i, name)
			}
		}
	}
}

func TestEndpointMustBeExplicitHTTPS(t *testing.T) {
	for _, endpoint := range []string{"http://example.com", "https://user@example.com", "https://example.com/path", "https://example.com?x=1", ""} {
		if _, err := New(Config{Endpoint: endpoint, Bucket: "bucket", AccessKey: "a", SecretKey: "b"}); err == nil {
			t.Errorf("endpoint %q accepted", endpoint)
		}
	}
	if _, err := New(Config{Endpoint: "https://example.com", Bucket: "bucket"}); err == nil {
		t.Error("a store without an explicit credential is refused")
	}
}

func TestPublicArtifactUploadSignsCacheControl(t *testing.T) {
	_, store := newFake(t, true)
	a := Artifact{Bytes: 3, SHA256: strings.Repeat("a", 64), MD5Base64: "AAAAAAAAAAAAAAAAAAAAAA=="}
	raw, err := store.PresignPut(t.Context(), "artifacts/owner/repo/0123456789abcdef.art", a, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if !strings.Contains(u.Query().Get("X-Amz-SignedHeaders"), "cache-control") || UploadHeaders(a, true)["Cache-Control"] != ArtifactCacheControl {
		t.Fatal("public artifact grant lacks signed Cache-Control")
	}
	if _, ok := UploadHeaders(a, false)["Cache-Control"]; ok {
		t.Fatal("private grant has public caching")
	}
}
