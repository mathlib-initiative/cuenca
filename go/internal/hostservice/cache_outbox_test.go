package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
)

const outboxInstance = "00000000-0000-4000-8000-000000000001"

func outboxHost(t *testing.T) (*Service, *OutboxPublisher, http.Handler) {
	t.Helper()
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	policy := cacheoutbox.Config{Version: 1, CacheKey: environment, Destinations: []cacheoutbox.Destination{{Endpoint: "https://" + strings.Repeat("a", 32) + ".r2.cloudflarestorage.com", Bucket: "private-cache"}}, InstanceID: outboxInstance}
	outbox, err := cacheoutbox.New(policy, service.State)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewOutboxPublisher(outbox)
	if err != nil {
		t.Fatal(err)
	}
	service.Publisher = p
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return service, p, handler
}

func outboxRequest(t *testing.T, handler http.Handler, path, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234" // a caller on this machine
	r.Header.Set("Test-Role", role)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func outboxInput() string {
	return fmt.Sprintf(`{"operation":"locate","cache_key":%q,"items":{"0123456789abcdef.ltar":{"bytes":4,"sha256":%q}}}`, environment, strings.Repeat("a", 64))
}

func TestOutboxRoutesServeOnlyTheCacheRole(t *testing.T) {
	_, _, handler := outboxHost(t)
	for _, check := range []struct {
		path, role string
		want       int
	}{
		{"/v1/cache-outbox/locate", asCache, 200},
		{"/v1/cache-outbox/locate", asAdmin, 200},
		{"/v1/cache-outbox/locate", asController, 403},
		{"/v1/cache-outbox/locate", asHead, 403},
		{"/v1/cache-outbox/locate", asObserver, 403},
		{"/v1/cache-outbox/locate", "", 403},
		{"/v1/workspaces", asCache, 403},
		{"/v1/attempts", asCache, 403},
		{"/v1/cache-outbox/delete", asCache, 404},
		{"/v1/cache-outbox/locate?path=/etc/passwd", asCache, 404},
	} {
		w := outboxRequest(t, handler, check.path, check.role, outboxInput())
		if w.Code != check.want {
			t.Fatalf("%s as %q: %d %s", check.path, check.role, w.Code, w.Body.String())
		}
	}
}

// The route runs the host's own outbox code: a preserved archive is located.
func TestOutboxLocateReadsTheHostOutbox(t *testing.T) {
	s, _, handler := outboxHost(t)
	data := []byte("archive")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	dir := filepath.Join(s.State, "cache-outbox", environment)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, digest+".ltar"), string(data), 0600)
	body := fmt.Sprintf(`{"operation":"locate","cache_key":%q,"items":{"0123456789abcdef.ltar":{"bytes":7,"sha256":%q}}}`, environment, digest)
	w := outboxRequest(t, handler, "/v1/cache-outbox/locate", asCache, body)
	if w.Code != 200 || w.Body.String() != `{"0123456789abcdef.ltar":true}` {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestOutboxPublisherBoundsAndNoCallerCommands(t *testing.T) {
	_, p, handler := outboxHost(t)
	for _, body := range []string{
		strings.Repeat("x", cacheoutbox.RequestLimit+1),
		strings.Replace(outboxInput(), environment, strings.Repeat("f", 64), 1),
		strings.Replace(outboxInput(), `"operation":"locate"`, `"operation":"upload"`, 1),
		strings.TrimSuffix(outboxInput(), "}") + `,"command":"/bin/sh"}`,
		strings.Replace(outboxInput(), `"bytes":4`, `"bytes":4,"path":"/etc/passwd"`, 1),
		outboxInput() + `{}`,
	} {
		if w := outboxRequest(t, handler, "/v1/cache-outbox/locate", asCache, body); w.Code != 400 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	p.handle = func(context.Context, string, []byte) ([]byte, error) { return nil, fmt.Errorf("secret signed URL") }
	w := outboxRequest(t, handler, "/v1/cache-outbox/locate", asCache, outboxInput())
	if w.Code != 502 || strings.Contains(w.Body.String(), "secret") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestOutboxPublisherCancellationAndHostConcurrency(t *testing.T) {
	_, p, handler := outboxHost(t)
	started := make(chan struct{})
	p.handle = func(ctx context.Context, operation string, input []byte) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > outboxRequestLimit {
			t.Error("unbounded operation")
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/cache-outbox/locate", strings.NewReader(outboxInput())).WithContext(ctx)
	r.Header.Set("Test-Role", asCache)
	done := make(chan struct{})
	go func() { defer close(done); handler.ServeHTTP(httptest.NewRecorder(), r) }()
	<-started
	if w := outboxRequest(t, handler, "/v1/cache-outbox/locate", asCache, outboxInput()); w.Code != 503 {
		t.Fatal(w.Code)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("operation did not cancel")
	}
	if len(p.busy) != 0 {
		t.Fatal("operation slot retained")
	}
}

func TestOutboxReadOnlyLocateDuringMaintenance(t *testing.T) {
	s, _, handler := outboxHost(t)
	lock, err := buildcontext.Lock(s.MaintenanceLock, true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if w := outboxRequest(t, handler, "/v1/cache-outbox/locate", asCache, outboxInput()); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := outboxRequest(t, handler, "/v1/cache-outbox/upload", asCache, strings.Replace(outboxInput(), "locate", "upload", 1)); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestHeadStoreRoutesUseTheCacheRole(t *testing.T) {
	s, p, handler := outboxHost(t)
	body := fmt.Sprintf(`{"operation":"describe","cache_key":%q,"items":{"0123456789abcdef.olean":{}}}`, environment)
	if w := outboxRequest(t, handler, "/v1/cache-store/describe", asCache, body); w.Code != http.StatusNotFound {
		t.Fatalf("a host without a store: %d", w.Code)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "artifacts", "0123456789abcdef.olean"), []byte("olean"), 0o444); err != nil {
		t.Fatal(err)
	}
	outbox, _ := cacheoutbox.New(cacheoutbox.Config{Version: 1, CacheKey: environment, Destinations: []cacheoutbox.Destination{{Endpoint: "https://objects.example.org", Bucket: "private-cache"}}, InstanceID: outboxInstance}, s.State)
	store, err := cacheoutbox.NewStore(outbox, root, s)
	if err != nil {
		t.Fatal(err)
	}
	p.SetStore(store)
	sum := sha256.Sum256([]byte("olean"))
	w := outboxRequest(t, handler, "/v1/cache-store/describe", asCache, body)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), hex.EncodeToString(sum[:])) {
		t.Fatalf("describe: %d %s", w.Code, w.Body)
	}
	if w := outboxRequest(t, handler, "/v1/cache-store/describe", asController, body); w.Code != http.StatusForbidden {
		t.Fatalf("the controller on a store route: %d", w.Code)
	}
	if w := outboxRequest(t, handler, "/v1/cache-store/delete", asCache, body); w.Code != http.StatusNotFound {
		t.Fatalf("unknown store operation: %d", w.Code)
	}
}
