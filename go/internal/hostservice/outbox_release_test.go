package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
)

func outboxReleaseInput() string {
	return `{"cache_key":"` + environment + `","authority_sha256":"` + strings.Repeat("a", 64) + `","ack_sha256":"` + strings.Repeat("b", 64) + `","instance_id":"` + outboxInstance + `"}`
}

// The controller's abandoned-outbox release is a control API route that the
// role cache does not reach. It runs the guarded cleanup for the named
// attempt alone, and answers 404 for a binding that is not about this outbox.
func TestOutboxReleaseIsAControlRoute(t *testing.T) {
	s, p, h := outboxHost(t)
	dir := filepath.Join(s.State, "cache-outbox", environment)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("abandoned archive")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	archive := filepath.Join(dir, digest+".ltar")
	receipt := filepath.Join(dir, fmt.Sprintf("%x-%s.json", sha256.Sum256([]byte("r-a1\x00job")), digest))
	body, err := json.Marshal(cacheoutbox.Receipt{Schema: cacheoutbox.ReceiptSchema, AttemptID: "r-a1", JobID: "job",
		SourceOutput: "build/module.ltar", SHA256: digest, Size: int64(len(data)), Path: digest + ".ltar"})
	if err != nil {
		t.Fatal(err)
	}
	write(t, archive, string(data), 0600)
	write(t, receipt, string(body), 0600)
	realHandle := p.handle
	var got map[string]any
	p.handle = func(ctx context.Context, operation string, body []byte) ([]byte, error) {
		if lock, e := buildcontext.Lock(s.MaintenanceLock, true, true); e == nil {
			lock.Close()
			t.Fatal("root maintenance overlaps the release")
		}
		if operation != cacheoutbox.Cleanup || json.Unmarshal(body, &got) != nil {
			t.Fatalf("%s %s", operation, body)
		}
		return realHandle(ctx, operation, body)
	}
	const path = "/v1/attempts/r-a1/outbox-release"
	for _, role := range []string{"", asCache, asObserver, "unknown"} {
		if w := outboxRequest(t, h, path, role, outboxReleaseInput()); w.Code != 403 {
			t.Fatalf("role %q: %d", role, w.Code)
		}
	}
	if got != nil {
		t.Fatal("a refused call reached the outbox")
	}
	if w := outboxRequest(t, h, path, asController, outboxReleaseInput()); w.Code != 200 || !strings.Contains(w.Body.String(), `"complete":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, path := range []string{archive, receipt} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("abandoned output was not reclaimed: %s: %v", path, err)
		}
	}
	items, _ := got["items"].(map[string]any)
	if len(items) != 1 || items["r-a1"] == nil || got["cache_key"] != environment {
		t.Fatalf("%v", got)
	}
	if w := outboxRequest(t, h, "/v1/attempts/../outbox-release", asController, outboxReleaseInput()); w.Code == 200 {
		t.Fatal("an invalid attempt name was served")
	}
	if w := outboxRequest(t, h, path, asController, `{"authority_sha256":"x"}`); w.Code != 400 {
		t.Fatal("an incomplete binding: ", w.Code)
	}
	lock, err := buildcontext.Lock(s.MaintenanceLock, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if w := outboxRequest(t, h, path, asController, outboxReleaseInput()); w.Code != 503 {
		t.Fatal("the release overlaps root maintenance: ", w.Code)
	}
	lock.Close()
	p.handle = func(context.Context, string, []byte) ([]byte, error) {
		return nil, cacheoutbox.ErrInvalidRequest
	}
	if w := outboxRequest(t, h, path, asController, outboxReleaseInput()); w.Code != 404 {
		t.Fatal("another installation's binding: ", w.Code)
	}
}

// The client reports completion, and os.ErrNotExist for a binding that is
// not about the host's outbox.
func TestOutboxReleaseClient(t *testing.T) {
	s, p, _ := outboxHost(t)
	client := serveTLS(t, s).clients[asController]
	release := OutboxRelease{CacheKey: environment, AuthoritySHA256: strings.Repeat("a", 64), AckSHA256: strings.Repeat("b", 64), InstanceID: outboxInstance}
	p.handle = func(context.Context, string, []byte) ([]byte, error) {
		return []byte(`{"complete":false,"blocked":"limit"}`), nil
	}
	if done, err := client.ReleaseOutbox(t.Context(), "r-a1", release); err != nil || done {
		t.Fatal(done, err)
	}
	p.handle = func(context.Context, string, []byte) ([]byte, error) { return []byte(`{"complete":true}`), nil }
	if done, err := client.ReleaseOutbox(t.Context(), "r-a1", release); err != nil || !done {
		t.Fatal(done, err)
	}
	p.handle = func(context.Context, string, []byte) ([]byte, error) { return nil, cacheoutbox.ErrInvalidRequest }
	if _, err := client.ReleaseOutbox(t.Context(), "r-a1", release); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
