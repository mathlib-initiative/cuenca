package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

func releasedFixture(t *testing.T, p *Local, name string) (Record, string) {
	t.Helper()
	s := Spec{Version: Version, AttemptID: name, ParticipantID: "worker-1", CacheKey: strings.Repeat("a", 64), ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	r := Record{Version: RecordVersion, Handle: s.Handle(), State: "released", Spec: s}
	dir := filepath.Join(p.root, r.Handle)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := save(dir, r); err != nil {
		t.Fatal(err)
	}
	lock, err := buildcontext.Lock(filepath.Join(dir, "use.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	finishMutation(lock)
	return r, dir
}

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	past := time.Now().Add(-by)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

// A release moves the workspace to released/, where its record keeps the
// handle used until it expires.
func TestReleaseRetiresTheHandleUntilItsRecordExpires(t *testing.T) {
	p, spec := fixture(t)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.root, r.Handle)); !os.IsNotExist(err) {
		t.Fatal("active directory remained")
	}
	p, err = NewLocal(p.root, p.materialize)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := p.Inspect(t.Context(), r.Handle); err != nil || r.State != "released" {
		t.Fatalf("inspect: %+v %v", r, err)
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), spec); err == nil {
		t.Fatal("retired handle reused")
	}
	if n, err := p.ExpireReleased(t.Context()); err != nil || n != (Expiry{}) {
		t.Fatalf("early expiry: %+v %v", n, err)
	}
	age(t, filepath.Join(p.root, "released", r.Handle, "record.json"), diskspace.RecordLifetime+time.Hour)
	if n, err := p.ExpireReleased(t.Context()); err != nil || n.Removed != 1 {
		t.Fatalf("expiry: %+v %v", n, err)
	}
	if _, err := p.Inspect(t.Context(), r.Handle); !os.IsNotExist(err) {
		t.Fatal("an expired record stayed", err)
	}
}

// Expiry keeps the active records, removes old released records in the
// active inventory, counts the stale workspaces and skips an unreadable
// entry alone.
func TestExpiryCountsStaleAndSkipsUnreadable(t *testing.T) {
	p, _ := NewLocal(t.TempDir(), nil)
	_, oldReleased := releasedFixture(t, p, "old-released")
	age(t, filepath.Join(oldReleased, "record.json"), diskspace.RecordLifetime+time.Hour)
	_, recentReleased := releasedFixture(t, p, "recent-released")
	var active []string
	for state, by := range map[string]time.Duration{"ready": 2 * StaleAge, "preparing": time.Minute, "releasing": 2 * StaleAge} {
		r, dir := releasedFixture(t, p, state)
		r.State = state
		if err := save(dir, r); err != nil {
			t.Fatal(err)
		}
		age(t, filepath.Join(dir, "record.json"), by)
		active = append(active, dir)
	}
	_, broken := releasedFixture(t, p, "broken")
	if err := os.WriteFile(filepath.Join(broken, "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// A crash of a preparation between its directory and its record: the
	// directory goes after StaleAge and counts once as unreadable.
	empty := filepath.Join(p.root, strings.Repeat("e", 64))
	if err := os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(empty, "use.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	age(t, empty, 2*StaleAge)
	// A released directory without its record ages by its own time.
	bare := filepath.Join(p.root, "released", strings.Repeat("b", 64))
	if err := os.MkdirAll(bare, 0700); err != nil {
		t.Fatal(err)
	}
	age(t, bare, diskspace.RecordLifetime+time.Hour)
	if n, err := p.ExpireReleased(t.Context()); err != nil || n != (Expiry{Removed: 2, Stale: 1, Unreadable: 2}) {
		t.Fatalf("expiry: %+v %v", n, err)
	}
	for _, dir := range []string{oldReleased, empty, bare} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("an old entry stayed", dir)
		}
	}
	if n, err := p.ExpireReleased(t.Context()); err != nil || n != (Expiry{Stale: 1, Unreadable: 1}) {
		t.Fatalf("second expiry: %+v %v", n, err)
	}
	for _, dir := range append(active, recentReleased, broken) {
		if _, err := os.Stat(dir); err != nil {
			t.Fatal("an entry went", dir, err)
		}
	}
}
