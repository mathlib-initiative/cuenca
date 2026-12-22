package inputcache

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
)

func descriptor(path, content string) Descriptor {
	return Descriptor{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(content))), Size: int64(len(content))}
}

func openTestStore(t *testing.T, root string, limits Limits) *Store {
	t.Helper()
	store, err := Open(root, limits)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func assertContents(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Fatalf("contents of %s: %q (%v), want %q", path, data, err, want)
	}
}

func TestDescriptorEligibility(t *testing.T) {
	for _, suffix := range []string{".olean", ".olean.private", ".olean.server", ".ilean", ".ir", ".irsig", ".ir.sig", ".c", ".bc"} {
		if err := descriptor("lib/Module"+suffix, "bytes").Validate(); err != nil {
			t.Fatalf("suffix %s: %v", suffix, err)
		}
	}
	for _, suffix := range []string{".lean", ".trace", ".hash", ".OLEAN", ".olean.gz", ".ir.sig.tmp"} {
		if Eligible("lib/Module" + suffix) {
			t.Fatalf("accepted suffix %s", suffix)
		}
	}
	d := descriptor("lib/Module.olean", "bytes")
	for _, invalid := range []Descriptor{
		{Path: d.Path, SHA256: strings.ToUpper(d.SHA256), Size: d.Size},
		{Path: d.Path, SHA256: d.SHA256[:63], Size: d.Size},
		{Path: d.Path, SHA256: d.SHA256, Size: -1},
		{Path: d.Path, SHA256: d.SHA256, Size: artifactio.MaxSize + 1},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("accepted %+v", invalid)
		}
	}
}

func TestStoredBytesAreVerifiedAndPrivate(t *testing.T) {
	root := t.TempDir()
	limits := Limits{MaxBytes: 100, MaxEntries: 10}
	store := openTestStore(t, root, limits)
	work := t.TempDir()
	dst := filepath.Join(work, "Module.olean")
	d := descriptor("lib/Module.olean", "original")
	if n, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader("original")); err != nil || !stored || n != d.Size {
		t.Fatalf("receive: n=%d stored=%t err=%v", n, stored, err)
	}
	other := openTestStore(t, root, limits)
	restored := filepath.Join(work, "Other.olean")
	alias := d
	alias.Path = "alternate/Other.olean"
	if found, err := other.Restore(t.Context(), alias, restored); err != nil || !found {
		t.Fatalf("restore by digest after reopening: found=%t err=%v", found, err)
	}
	assertContents(t, restored, "original")
	for _, path := range []string{dst, restored} {
		if err := os.WriteFile(path, []byte("mutated!"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := other.Restore(t.Context(), d, dst); err != nil || !found {
		t.Fatalf("restore after workspace edits: found=%t err=%v", found, err)
	}
	assertContents(t, dst, "original")
	changed := descriptor(d.Path, "changed!")
	if found, err := store.Restore(t.Context(), changed, dst); err != nil || found {
		t.Fatalf("path reused with another digest: found=%t err=%v", found, err)
	}
	assertContents(t, dst, "original")
}

func TestInvalidOrCorruptBytesDoNotReplaceDestination(t *testing.T) {
	store := openTestStore(t, t.TempDir(), Limits{MaxBytes: 100, MaxEntries: 10})
	dst := filepath.Join(t.TempDir(), "Module.olean")
	if err := os.WriteFile(dst, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	d := descriptor("lib/Module.olean", "correct")
	for _, input := range []string{"correc", "correct+", "invalid"} {
		if _, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader(input)); err == nil || stored {
			t.Fatalf("accepted invalid input %q", input)
		}
		assertContents(t, dst, "previous")
	}
	if found, err := store.Restore(t.Context(), d, dst); err != nil || found {
		t.Fatalf("restored rejected network bytes: found=%t err=%v", found, err)
	}
	if _, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader("correct")); err != nil || !stored {
		t.Fatalf("receive: stored=%t err=%v", stored, err)
	}
	dir, _ := store.location(d.SHA256)
	if err := os.WriteFile(filepath.Join(dir, d.SHA256), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if found, err := store.Restore(t.Context(), d, dst); err != nil || found {
		t.Fatalf("restored corrupt cache object: found=%t err=%v", found, err)
	}
	assertContents(t, dst, "correct")
	if _, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader("correct")); err != nil || !stored {
		t.Fatalf("repair: stored=%t err=%v", stored, err)
	}
	if found, err := store.Restore(t.Context(), d, dst); err != nil || !found {
		t.Fatalf("repaired cache miss: found=%t err=%v", found, err)
	}
}

func TestCacheRefusalStillInstallsInput(t *testing.T) {
	root := t.TempDir()
	blocked := openTestStore(t, root, Limits{MaxBytes: 100, MaxEntries: 10})
	d := descriptor("Module.olean", "complete")
	shard, _ := blocked.location(d.SHA256)
	if err := os.WriteFile(shard, nil, 0600); err != nil {
		t.Fatal(err)
	}
	floor := openTestStore(t, t.TempDir(), Limits{MaxBytes: 100, MaxEntries: 10, MinFreeBytes: math.MaxUint64})
	small := openTestStore(t, t.TempDir(), Limits{MaxBytes: 1, MaxEntries: 10})
	for i, store := range []*Store{nil, blocked, floor, small} {
		dst := filepath.Join(t.TempDir(), "new", "Module.olean")
		if n, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader("complete")); err != nil || stored || n != d.Size {
			t.Fatalf("cache %d: n=%d stored=%t err=%v", i, n, stored, err)
		}
		assertContents(t, dst, "complete")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := store.Receive(ctx, descriptor(d.Path, "different"), dst, strings.NewReader("different")); err == nil {
			t.Fatal("installed input for a cancelled transfer")
		}
		assertContents(t, dst, "complete")
	}
}

func TestConfinedInputWrites(t *testing.T) {
	lake, outside := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(lake)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	outsideFile := filepath.Join(outside, "Module.olean")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(lake, "escape")); err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t, t.TempDir(), Limits{MaxBytes: 100, MaxEntries: 10})
	d := descriptor("Module.olean", "verified")
	if _, stored, err := store.ReceiveIn(t.Context(), d, root, "actual/Module.olean", strings.NewReader("verified")); err != nil || !stored {
		t.Fatalf("confined receive: stored=%t err=%v", stored, err)
	}
	if err := os.Symlink("actual", filepath.Join(lake, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(lake, "actual", "Copy.olean")); err != nil {
		t.Fatal(err)
	}
	if found, err := store.RestoreIn(t.Context(), d, root, "alias/Copy.olean"); err != nil || !found {
		t.Fatalf("confined symlink restore: found=%t err=%v", found, err)
	}
	assertContents(t, filepath.Join(lake, "actual", "Copy.olean"), "verified")
	assertContents(t, outsideFile, "outside")
	if found, _ := store.RestoreIn(t.Context(), d, root, "escape/Module.olean"); found {
		t.Fatal("restored beyond the Lake directory")
	}
	if _, _, err := store.ReceiveIn(t.Context(), d, root, "escape/nested/Module.olean", strings.NewReader("verified")); err == nil {
		t.Fatal("verified receive followed an escaping directory symlink")
	}
	assertContents(t, outsideFile, "outside")
	if _, err := os.Stat(filepath.Join(outside, "nested")); !os.IsNotExist(err) {
		t.Fatalf("verified receive created a directory outside the root: %v", err)
	}
}

type changeOnRead struct {
	once   sync.Once
	read   io.Reader
	change func()
}

func (r *changeOnRead) Read(p []byte) (int, error) {
	r.once.Do(r.change)
	return r.read.Read(p)
}

func TestConfinedReceiveDoesNotFollowParentSwitchedAfterStaging(t *testing.T) {
	lake, outside := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(lake)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	out := filepath.Join(outside, "Module.olean")
	if err := os.WriteFile(out, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(lake, "parent")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	body := &changeOnRead{read: strings.NewReader("verified"), change: func() {
		if err := os.Rename(parent, filepath.Join(lake, "moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, parent); err != nil {
			t.Fatal(err)
		}
	}}
	var store *Store
	d := descriptor("Module.olean", "verified")
	if _, _, err := store.ReceiveIn(t.Context(), d, root, "parent/Module.olean", body); err == nil {
		t.Fatal("verified receive published through a replaced parent")
	}
	assertContents(t, out, "outside")
}

func TestQuotaAndInterruptedLedgerRecovery(t *testing.T) {
	root := t.TempDir()
	limits := Limits{MaxBytes: 9, MaxEntries: 2}
	store := openTestStore(t, root, limits)
	dst := filepath.Join(t.TempDir(), "Module.olean")
	remember := func(content string) Descriptor {
		t.Helper()
		d := descriptor("Module.olean", content)
		if _, stored, err := store.Receive(t.Context(), d, dst, strings.NewReader(content)); err != nil || !stored {
			t.Fatalf("receive %q: stored=%t err=%v", content, stored, err)
		}
		return d
	}
	old := remember("abcde")
	stillHere := remember("fghi")
	shard, _ := store.location(old.SHA256)
	if err := os.Chtimes(filepath.Join(shard, old.SHA256), time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{".usage": "torn ledger", incoming: "abandoned"} {
		if err := os.WriteFile(filepath.Join(shard, name), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store = openTestStore(t, root, limits)
	last := remember("jklmn")
	if found, err := store.Restore(t.Context(), old, dst); err != nil || found {
		t.Fatalf("oldest entry should be evicted: found=%t err=%v", found, err)
	}
	for _, d := range []Descriptor{stillHere, last} {
		if found, err := store.Restore(t.Context(), d, dst); err != nil || !found {
			t.Fatalf("remaining entry: found=%t err=%v", found, err)
		}
	}
	if _, err := os.Stat(filepath.Join(shard, incoming)); !os.IsNotExist(err) {
		t.Fatalf("abandoned stage remains: %v", err)
	}
	if _, err := Open(root, Limits{MaxBytes: 10, MaxEntries: 2}); err == nil {
		t.Fatal("mismatched limits opened the same cache")
	}
}

func TestConcurrentInstancesShareQuota(t *testing.T) {
	root, work := t.TempDir(), t.TempDir()
	limits := Limits{MaxBytes: 90, MaxEntries: 4}
	stores := []*Store{openTestStore(t, root, limits), openTestStore(t, root, limits)}
	var calls sync.WaitGroup
	for i := range 30 {
		calls.Go(func() {
			content := fmt.Sprintf("object-%02d", i)
			d := descriptor("lib/Module.olean", content)
			path := filepath.Join(work, fmt.Sprintf("%d.olean", i))
			if _, _, err := stores[i%2].Receive(t.Context(), d, path, strings.NewReader(content)); err != nil {
				t.Error(err)
				return
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != content {
				t.Errorf("contents of %s: %q (%v), want %q", path, data, err, content)
			}
		})
	}
	calls.Wait()
	shard := filepath.Join(root, "00")
	entries, err := os.ReadDir(shard)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	var total int64
	for _, entry := range entries {
		if !validDigest(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		count++
		total += info.Size()
	}
	if count == 0 || count > limits.MaxEntries || total > limits.MaxBytes {
		t.Fatalf("cache contains %d objects and %d bytes", count, total)
	}
}
