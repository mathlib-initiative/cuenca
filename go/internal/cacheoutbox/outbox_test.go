package cacheoutbox

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testEnvironment = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	testInstance    = "00000000-0000-4000-8000-000000000001"
	testHash        = "0123456789abcdef"
)

var testEndpoint = "https://" + strings.Repeat("a", 32) + ".r2.cloudflarestorage.com"

func testConfig() Config {
	return Config{Version: 1, CacheKey: testEnvironment, Destinations: []Destination{{Endpoint: testEndpoint, Bucket: "private-cache"}},
		InstanceID: testInstance}
}

func testOutbox(t *testing.T) (*Outbox, string) {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o, err := New(testConfig(), state)
	if err != nil {
		t.Fatal(err)
	}
	o.delays = []time.Duration{time.Millisecond, time.Millisecond}
	dir := filepath.Join(state, "cache-outbox", testEnvironment)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return o, dir
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// preserve writes an archive the way a worker does; it returns its digest.
func preserve(t *testing.T, dir string, data []byte) string {
	t.Helper()
	sha := digest(data)
	if err := os.WriteFile(filepath.Join(dir, sha+".ltar"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return sha
}

func encode(t *testing.T, operation string, items map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"operation": operation, "cache_key": testEnvironment, "items": items})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func grantFor(data []byte, scope string) map[string]any {
	sum := md5.Sum(data)
	encoded := base64.StdEncoding.EncodeToString(sum[:])
	sha := digest(data)
	return map[string]any{
		"ticket_id": strings.Repeat("b", 64), "status": "prepared", "method": "PUT", "expires_in": 300,
		"url": testEndpoint + "/private-cache/artifacts/" + scope + "/" + testHash + ".art?X-Amz-Signature=secret",
		"headers": map[string]string{"Content-Type": "application/octet-stream", "Content-Length": fmt.Sprint(len(data)),
			"Content-MD5": encoded, "If-None-Match": "*", "x-amz-meta-sha256": sha},
		"artifact": map[string]any{"lake_hash": testHash, "bytes": len(data), "sha256": sha, "md5_base64": encoded},
	}
}

func TestLargeDestinationList(t *testing.T) {
	c := testConfig()
	c.Destinations = nil
	for i := range 256 {
		c.Destinations = append(c.Destinations, Destination{Endpoint: testEndpoint, Bucket: fmt.Sprintf("cache-%03d", i)})
	}
	if data := mustJSON(t, c); len(data) <= 16<<10 || len(data) > configLimit {
		t.Fatalf("unexpected policy size: %d", len(data))
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigAcceptsOnlyTheFixedDestination(t *testing.T) {
	valid, _ := json.Marshal(testConfig())
	if _, err := ParseConfig(valid); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(map[string]any){
		"unknown field":         func(c map[string]any) { c["credentials_file"] = "/secret" },
		"case variant":          func(c map[string]any) { c["destinations"].([]any)[0].(map[string]any)["Bucket"] = "private-cache" },
		"no destinations":       func(c map[string]any) { c["destinations"] = []any{} },
		"repeated destinations": func(c map[string]any) { ds := c["destinations"].([]any); c["destinations"] = append(ds, ds[0]) },
		"default port alias": func(c map[string]any) {
			c["destinations"] = []any{
				map[string]any{"endpoint": testEndpoint, "bucket": "private-cache"},
				map[string]any{"endpoint": testEndpoint + ":443", "bucket": "private-cache"},
			}
		},
		"trailing slash alias": func(c map[string]any) {
			c["destinations"] = []any{
				map[string]any{"endpoint": testEndpoint, "bucket": "private-cache"},
				map[string]any{"endpoint": testEndpoint + "/", "bucket": "private-cache"},
			}
		},
		"no instance":   func(c map[string]any) { delete(c, "instance_id") },
		"zero instance": func(c map[string]any) { c["instance_id"] = "00000000-0000-0000-0000-000000000000" },
		"uppercase endpoint": func(c map[string]any) {
			c["destinations"].([]any)[0].(map[string]any)["endpoint"] = "https://Example.com"
		},
		"single label": func(c map[string]any) {
			c["destinations"].([]any)[0].(map[string]any)["endpoint"] = "https://localhost"
		},
		"invalid port": func(c map[string]any) {
			c["destinations"].([]any)[0].(map[string]any)["endpoint"] = testEndpoint + ":0"
		},
		"malformed endpoint": func(c map[string]any) { c["destinations"].([]any)[0].(map[string]any)["endpoint"] = "https://[::1" },
		"plain endpoint": func(c map[string]any) {
			c["destinations"].([]any)[0].(map[string]any)["endpoint"] = strings.Replace(testEndpoint, "https", "http", 1)
		},
		"endpoint path": func(c map[string]any) {
			c["destinations"].([]any)[0].(map[string]any)["endpoint"] = testEndpoint + "/bucket"
		},
		"removed scope":      func(c map[string]any) { c["scope"] = "owner/base" },
		"removed projects":   func(c map[string]any) { c["project_scopes"] = []string{"b/b", "a/a"} },
		"old version":        func(c map[string]any) { c["version"] = 0 },
		"float version":      func(c map[string]any) { c["version"] = 1.5 },
		"removed prefix key": func(c map[string]any) { c["scope_prefix"] = "x" },
	} {
		var c map[string]any
		_ = json.Unmarshal(valid, &c)
		edit(c)
		data, _ := json.Marshal(c)
		if _, err := ParseConfig(data); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Any owner-fixed HTTPS provider authority is accepted.
	for _, endpoint := range []string{"https://s3.us-east-1.amazonaws.com", "https://objects.example.org:8443"} {
		var c map[string]any
		_ = json.Unmarshal(valid, &c)
		c["destinations"].([]any)[0].(map[string]any)["endpoint"] = endpoint
		data, _ := json.Marshal(c)
		if _, err := ParseConfig(data); err != nil {
			t.Errorf("%s refused: %v", endpoint, err)
		}
	}
	path := filepath.Join(t.TempDir(), "cache-publisher.json")
	if err := os.WriteFile(path, valid, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("configuration that a non-root user can replace accepted")
	}
}

func TestLocateRejectsLinksAndSizeMismatch(t *testing.T) {
	o, dir := testOutbox(t)
	data := []byte("archive")
	sha := preserve(t, dir, data)
	other := strings.Repeat("c", 64)
	if err := os.Symlink(filepath.Join(dir, sha+".ltar"), filepath.Join(dir, other+".ltar")); err != nil {
		t.Fatal(err)
	}
	items := map[string]any{
		"0000000000000001.ltar": map[string]any{"bytes": len(data), "sha256": sha},
		"0000000000000002.ltar": map[string]any{"bytes": len(data) + 1, "sha256": sha},
		"0000000000000003.ltar": map[string]any{"bytes": len(data), "sha256": other},
		"0000000000000004.ltar": map[string]any{"bytes": len(data), "sha256": strings.Repeat("d", 64)},
	}
	out, err := o.Handle(t.Context(), Locate, encode(t, Locate, items))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"0000000000000001.ltar":true,"0000000000000002.ltar":false,"0000000000000003.ltar":false,"0000000000000004.ltar":false}`
	if string(out) != want {
		t.Fatal(string(out))
	}
	// A readiness probe needs no outbox.
	if err := os.RemoveAll(filepath.Join(o.state, "cache-outbox")); err != nil {
		t.Fatal(err)
	}
	if out, err := o.Handle(t.Context(), Locate, encode(t, Locate, map[string]any{})); err != nil || string(out) != "{}" {
		t.Fatal(string(out), err)
	}
}

func TestMalformedAndOutOfScopeRequestsAreInvalid(t *testing.T) {
	o, dir := testOutbox(t)
	data := []byte("archive")
	preserve(t, dir, data)
	upload := func(edit func(g map[string]any)) []byte {
		g := grantFor(data, "owner/base")
		edit(g)
		return encode(t, Upload, map[string]any{testHash + ".ltar": map[string]any{"grant": g}})
	}
	for name, body := range map[string][]byte{
		"other environment": []byte(strings.Replace(string(encode(t, Locate, map[string]any{})), testEnvironment, strings.Repeat("f", 64), 1)),
		"other operation":   encode(t, Upload, map[string]any{}),
		"null items":        []byte(`{"operation":"locate","cache_key":"` + testEnvironment + `","items":null}`),
		"caller path":       encode(t, Locate, map[string]any{testHash + ".ltar": map[string]any{"bytes": 1, "sha256": digest(data), "path": "/etc/passwd"}}),
		"bad archive name":  encode(t, Locate, map[string]any{"../x.ltar": map[string]any{"bytes": 1, "sha256": digest(data)}}),
		"oversized":         encode(t, Locate, map[string]any{testHash + ".ltar": map[string]any{"bytes": MaxArtifactBytes + 1, "sha256": digest(data)}}),
		"other host":        upload(func(g map[string]any) { g["url"] = strings.Replace(g["url"].(string), "aaaa", "bbbb", 1) }),
		"scope traversal": upload(func(g map[string]any) {
			g["url"] = strings.Replace(g["url"].(string), "owner/base", "owner/../base", 1)
		}),
		"other bucket": upload(func(g map[string]any) {
			g["url"] = strings.Replace(g["url"].(string), "private-cache", "public-cache", 1)
		}),
		"escaped path":      upload(func(g map[string]any) { g["url"] = strings.Replace(g["url"].(string), "owner/base", "owner%2Fbase", 1) }),
		"user info":         upload(func(g map[string]any) { g["url"] = strings.Replace(g["url"].(string), "https://", "https://user@", 1) }),
		"fragment":          upload(func(g map[string]any) { g["url"] = g["url"].(string) + "#x" }),
		"other hash":        upload(func(g map[string]any) { g["artifact"].(map[string]any)["lake_hash"] = "fedcba9876543210" }),
		"extra header":      upload(func(g map[string]any) { g["headers"].(map[string]string)["Authorization"] = "x" }),
		"other md5":         upload(func(g map[string]any) { g["headers"].(map[string]string)["Content-MD5"] = "AAAAAAAAAAAAAAAAAAAAAA==" }),
		"long grant":        upload(func(g map[string]any) { g["expires_in"] = 901 }),
		"verified grant":    upload(func(g map[string]any) { g["status"] = "verified" }),
		"extra grant field": upload(func(g map[string]any) { g["receipt"] = map[string]any{} }),
		"artifact field":    upload(func(g map[string]any) { g["artifact"].(map[string]any)["path"] = "/etc/passwd" }),
		"no items":          encode(t, Upload, map[string]any{}),
		"two cleanups":      encode(t, Cleanup, map[string]any{"a": map[string]any{}, "b": map[string]any{}}),
	} {
		operation := Locate
		if strings.Contains(string(body), `"upload"`) {
			operation = Upload
		} else if strings.Contains(string(body), `"cleanup"`) {
			operation = Cleanup
		}
		if name == "other operation" {
			operation = Locate
		}
		if _, err := o.Handle(t.Context(), operation, body); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A new project scope needs no worker policy update.
	g := grantFor(data, "Other/project")
	if _, err := o.grant(testHash+".ltar", mustJSON(t, map[string]any{"grant": g})); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestUploadBatchBounds(t *testing.T) {
	o, _ := testOutbox(t)
	items := map[string]any{}
	for i := range UploadLimit + 1 {
		items[fmt.Sprintf("%016x.ltar", i)] = map[string]any{}
	}
	if _, err := o.Handle(context.Background(), Upload, encode(t, Upload, items)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal(err)
	}
}
