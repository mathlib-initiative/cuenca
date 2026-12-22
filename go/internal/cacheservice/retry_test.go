package cacheservice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

var retrySource = strings.Repeat("5", 64)

func retryUpload(request, attempt string) controller.CacheUpload {
	return controller.CacheUpload{RequestID: request, Project: "rh", Toolchain: "leanprover/lean4:v4.37.0-rc1", Attempt: attempt,
		Machine: "head", Workers: []string{"w1"}, CacheKey: environment, ToolchainSHA256: strings.Repeat("d", 64), SourceSHA256: retrySource}
}

func retryQuery(request, source string) string {
	return "?" + url.Values{"request_id": {request}, "project": {"rh"}, "cache_key": {environment},
		"toolchain_sha256": {strings.Repeat("d", 64)}, "source_sha256": {source}}.Encode()
}

func (f *fixture) retryMap(attempt, query string) (int, retrymap.Map) {
	f.t.Helper()
	w := serve(f.t, f.service.ExportHandler(headerRole), "GET", "/v1/retries/"+attempt+query, "127.0.0.1", servicetls.RoleController, "")
	if w.Code != http.StatusOK {
		return w.Code, retrymap.Map{}
	}
	m, err := retrymap.Decode(w.Body.Bytes())
	if err != nil {
		f.t.Fatalf("retry map %s: %v", w.Body, err)
	}
	return w.Code, m
}

func rowsOf(m retrymap.Map) map[string]string {
	out := map[string]string{}
	for _, row := range m.Rows {
		out[row[0]] = row[1]
	}
	return out
}

func TestRetryRowsFromHeadWorkerWithoutRemotes(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	u := retryUpload("req1", "req1-a1")
	u.Workers = nil
	f.hosts.generation = new(string)
	known, fresh, live := []byte("known pack"), []byte("fresh pack"), []byte("store only")
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", known).entry()})
	f.hosts.outboxes[u.Machine] = map[string][]byte{"00000000000000a2": fresh}
	f.hosts.upper["00000000000000a2.ltar"] = fresh
	f.hosts.head["00000000000000a3.ltar"] = live
	f.hosts.hints = []cacheoutbox.Hint{
		{Hash: "00000000000000a1", Bytes: 10, Input: "00000000000000b1", SHA256: describe(known).SHA256, Next: 1},
		{Hash: "00000000000000a2", Bytes: 10, Input: "00000000000000b2", SHA256: describe(fresh).SHA256, Next: 2},
		{Hash: "00000000000000a3", Bytes: 10, Input: "00000000000000b3", SHA256: describe(live).SHA256, Next: 3},
	}

	// The head fails between Hints and Describe. The known row still survives.
	f.hosts.down[u.Machine] = true
	if _, _, err := f.service.earlyBatch(t.Context(), u); err == nil {
		t.Fatal("expected a describe error")
	}
	query := retryQuery(u.RequestID, retrySource)
	if code, m := f.retryMap(u.Attempt, query); code != http.StatusOK || len(m.Rows) != 1 || rowsOf(m)["00000000000000b1"] != "00000000000000a1.ltar" {
		t.Fatalf("retry map after describe failure: %d %+v", code, m)
	}

	f.hosts.down[u.Machine] = false
	f.controller.uploads = []controller.CacheUpload{u}
	f.once()
	code, m := f.retryMap(u.Attempt, query)
	if code != http.StatusOK || len(m.Rows) != 2 || rowsOf(m)["00000000000000b2"] != "00000000000000a2.ltar" || f.hosts.count("store-upload") != 0 {
		t.Fatalf("retry map after head outbox upload: %d %+v", code, m)
	}
}

// Rows come only from hints with an input hash whose archive the ledger
// holds as hinted; an interrupted describe gives no row until the archive
// is verified.
func TestRetryRowsComeOnlyFromVerifiedEarlyUploads(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	known, fresh, late, sized := []byte("known pack"), []byte("fresh pack"), []byte("not yet in place"), []byte("other size")
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", known).entry(), artifactOf("00000000000000a4.ltar", sized).entry()})
	f.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a2": fresh, "00000000000000a3": late}
	f.hosts.upper["00000000000000a1.ltar"] = known
	f.hosts.upper["00000000000000a4.ltar"] = sized
	f.hosts.upper["00000000000000a2.ltar"] = fresh
	f.hosts.generation = new(string)
	f.hosts.hints = []cacheoutbox.Hint{
		{Hash: "00000000000000a1", Bytes: 10, Input: "00000000000000b1", SHA256: describe(known).SHA256, Next: 1},
		{Hash: "00000000000000a2", Bytes: 10, Input: "00000000000000b2", SHA256: describe(fresh).SHA256, Next: 2},
		{Hash: "00000000000000a3", Bytes: 16, Input: "00000000000000b3", SHA256: describe(late).SHA256, Next: 3},
		// The ledger holds a4 with another size: no row.
		{Hash: "00000000000000a4", Bytes: 99, Input: "00000000000000b4", SHA256: describe(sized).SHA256, Next: 4},
		// The producing pack has the same Lake hash and size but different bytes.
		{Hash: "00000000000000a1", Bytes: 10, Input: "00000000000000b5", SHA256: describe(fresh).SHA256, Next: 5},
		// A hint without an input hash is an upload hint only.
		{Hash: "00000000000000a2", Bytes: 10, Next: 6},
	}
	f.controller.uploads = []controller.CacheUpload{retryUpload("req1", "req1-a1")}
	// The first pass holds its cursor for the missing archive: an
	// retry can already use the verified prefix.
	f.once()
	query := retryQuery("req1", retrySource)
	if _, ok := f.service.retryBinding(f.controller.uploads[0], nil); ok {
		t.Fatal("missing frozen profile")
	}
	otherGeneration := strings.Repeat("f", 32)
	if _, ok := f.service.retryBinding(f.controller.uploads[0], &otherGeneration); ok {
		t.Fatal("stale producer generation")
	}
	if code, partial := f.retryMap("req1-a1", query); code != http.StatusOK || len(partial.Rows) != 2 {
		t.Fatalf("verified prefix before the batch completed: %d (%d rows)", code, len(partial.Rows))
	}
	// The late archive arrives, is described and uploaded; the batch then
	// gives the rows of every verified archive it passed.
	f.hosts.upper["00000000000000a3.ltar"] = late
	f.once()
	code, m := f.retryMap("req1-a1", query)
	rows := rowsOf(m)
	if code != http.StatusOK || len(m.Rows) != 3 || rows["00000000000000b1"] != "00000000000000a1.ltar" || rows["00000000000000b2"] != "00000000000000a2.ltar" ||
		rows["00000000000000b3"] != "00000000000000a3.ltar" || m.RequestID != "req1" || m.Attempt != "req1-a1" || m.SourceSHA256 != retrySource || m.CatalogGeneration != "" {
		t.Fatalf("retry map %d %+v", code, m)
	}
	// Only the controller on loopback, only the same request, source and
	// attempt, and only the binding's exact query.
	h := f.service.ExportHandler(headerRole)
	for _, c := range []struct{ remote, role string }{{"127.0.0.1", servicetls.RoleCache}, {"127.0.0.1", ""}, {"10.79.0.10", servicetls.RoleController}} {
		if w := serve(t, h, "GET", "/v1/retries/req1-a1"+query, c.remote, c.role, ""); w.Code != http.StatusForbidden {
			t.Fatalf("%+v: %d", c, w.Code)
		}
	}
	for _, c := range []struct{ attempt, query string }{
		{"req2-a1", retryQuery("req2", retrySource)},
		{"req1-a1", retryQuery("req2", retrySource)},
		{"req1-a1", retryQuery("req1", strings.Repeat("6", 64))},
		{"req1-a2", query},
		{"req1-a1", query + "&extra=1"},
		{"req1-a1", "?request_id=req1"},
	} {
		if code, _ := f.retryMap(c.attempt, c.query); code != http.StatusNotFound {
			t.Fatalf("%+v: %d", c, code)
		}
	}
	// A catalog that started over makes the rows unusable.
	var p map[string]any
	path := filepath.Join(f.projectDir(), "profile.json")
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &p)
	p["catalog_generation"] = strings.Repeat("7", 32)
	data, _ = json.Marshal(p)
	os.WriteFile(path, data, 0o644)
	if code, _ := f.retryMap("req1-a1", query); code != http.StatusNotFound {
		t.Fatalf("another catalog generation: %d", code)
	}
}

// A clean build and an upload without a source keep no rows.
func TestRetryRowsSkipCleanBuilds(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", []byte("known pack")).entry()})
	f.hosts.generation = new(string)
	f.hosts.hints = []cacheoutbox.Hint{{Hash: "00000000000000a1", Bytes: 10, Input: "00000000000000b1", SHA256: describe([]byte("known pack")).SHA256, Next: 1}}
	clean, sourceless := retryUpload("req1", "req1-a1"), retryUpload("req2", "req2-a1")
	clean.CleanProject, sourceless.SourceSHA256 = true, ""
	f.controller.uploads = []controller.CacheUpload{clean, sourceless}
	f.once()
	f.once()
	if len(f.service.retries.requests) != 0 {
		t.Fatalf("rows of a clean or sourceless build: %+v", f.service.retries.requests)
	}
}

// Two archives for one input hash exclude it for the request; another
// binding starts over; rows expire with their TTL and with the request.
func TestRetryRowsRejectConflictsAndExpire(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	s, now := f.service, time.Now()
	b := retrymap.Binding{RequestID: "req1", Project: "rh", CacheKey: environment, ToolchainSHA256: strings.Repeat("d", 64), SourceSHA256: retrySource}
	s.retries.learn(b, "req1-a1", []retryRow{{"00000000000000b1", "00000000000000a1.ltar"}, {"00000000000000b2", "00000000000000a2.ltar"}}, now)
	s.retries.learn(b, "req1-a2", []retryRow{{"00000000000000b1", "00000000000000ff.ltar"}, {"00000000000000b9", "../x"}}, now)
	s.retries.learn(b, "req1-a2", []retryRow{{"00000000000000b1", "00000000000000a1.ltar"}}, now)
	query := retryQuery("req1", retrySource)
	for _, attempt := range []string{"req1-a1", "req1-a2"} {
		if _, m := f.retryMap(attempt, query); len(m.Rows) != 1 || rowsOf(m)["00000000000000b2"] != "00000000000000a2.ltar" {
			t.Fatalf("%s: %+v", attempt, m)
		}
	}
	if s.retries.rows != 2 { // The conflict still occupies space.
		t.Fatalf("row count %d", s.retries.rows)
	}
	other := b
	other.SourceSHA256 = strings.Repeat("6", 64)
	s.retries.learn(other, "req1-a3", []retryRow{{"00000000000000b5", "00000000000000a5.ltar"}}, now)
	if code, _ := f.retryMap("req1-a1", query); code != http.StatusNotFound || s.retries.rows != 1 {
		t.Fatalf("rows of another source survived: %d %d", code, s.retries.rows)
	}
	// TTL, an ended request and a request that left the controller.
	for i, name := range []string{"old", "ended", "gone", "running"} {
		nb := b
		nb.RequestID = name
		s.retries.learn(nb, name+"-a1", []retryRow{{"00000000000000c" + string(rune('0'+i)), "00000000000000a1.ltar"}}, now)
	}
	s.retries.requests["old"].touched = now.Add(-retryTTL - time.Minute)
	f.controller.records["ended"] = controller.Record{State: controller.StateFailed}
	f.controller.records["running"] = controller.Record{State: controller.StateQueued}
	f.controller.records["req1"] = controller.Record{State: controller.StateRunning}
	// Placement can wait well past the inactivity timeout.
	now = now.Add(24 * time.Hour)
	s.pruneRetries(context.Background(), now)
	if code, _ := f.retryMap("running-a1", retryQuery("running", retrySource)); code != http.StatusOK || !s.retries.requests["running"].touched.Equal(now) {
		t.Fatal("lost packs while waiting for a replacement head")
	}
	if len(s.retries.requests) != 2 || s.retries.requests["running"] == nil || s.retries.requests["req1"] == nil || s.retries.rows != 2 {
		t.Fatalf("after prune %+v rows %d", s.retries.requests, s.retries.rows)
	}
	// A timeout ends the controller calls but cannot skip expiration.
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	s.pruneRetries(ctx, now.Add(retryTTL+time.Minute))
	if len(s.retries.requests) != 0 || s.retries.rows != 0 {
		t.Fatal("expired rows survived a controller timeout")
	}
}
