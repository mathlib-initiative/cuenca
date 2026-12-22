package diskspace

import (
	"context"
	"slices"
	"testing"
	"time"
)

// fakeFS is a filesystem of total bytes whose free space rises by the size
// of each removed item.
type fakeFS struct {
	free, total uint64
}

func (f *fakeFS) measure(string) (uint64, uint64, error) { return f.free, f.total, nil }

// fakeItem is one item of a fake source.
type fakeItem struct {
	name  string
	at    time.Time
	bytes int64
}

// fakeSource lists its items in windows of size items, in their order, and
// keeps a listing position as a store does.
type fakeSource struct {
	fs      *fakeFS
	items   []fakeItem
	size    int
	skip    string
	limit   int64
	pos     int
	window  []fakeItem
	removed []string
	windows int
}

func (s *fakeSource) Window() Window {
	s.windows++
	if s.skip != "" {
		return Window{Skip: s.skip}
	}
	end := min(s.pos+s.size, len(s.items))
	s.window = slices.Clone(s.items[s.pos:end])
	w := Window{More: end < len(s.items), Limit: s.limit}
	s.pos = end
	if !w.More {
		s.pos = 0
	}
	for i, item := range s.window {
		w.Candidates = append(w.Candidates, Candidate{Time: item.at, Ref: i})
	}
	return w
}

func (s *fakeSource) Remove(c Candidate) (int64, string) {
	item := s.window[c.Ref]
	i := slices.IndexFunc(s.items, func(x fakeItem) bool { return x.name == item.name })
	if i < 0 {
		return 0, ""
	}
	s.items = slices.Delete(s.items, i, i+1)
	if s.pos > i {
		s.pos--
	}
	s.removed = append(s.removed, item.name)
	s.fs.free += uint64(item.bytes)
	return item.bytes, ""
}

var base = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// files makes n files of 1 GiB, the first at minute first, one minute apart.
func files(prefix string, first, n int) []fakeItem {
	var list []fakeItem
	for i := range n {
		list = append(list, fakeItem{name: prefix + string(rune('a'+i%26)) + string(rune('a'+i/26)), at: base.Add(time.Duration(first+i) * time.Minute), bytes: 1 << 30})
	}
	return list
}

func TestTarget(t *testing.T) {
	for total, want := range map[uint64]uint64{1 << 40: 60 << 30, 100 << 30: 25 << 30, 0: 0} {
		if got := Target(total); got != want {
			t.Fatalf("Target(%d) = %d, want %d", total, got, want)
		}
	}
}

// Above the target a pass removes nothing and is complete.
func TestPassAboveTargetRemovesNothing(t *testing.T) {
	fs := &fakeFS{free: 100 << 30, total: 1 << 40}
	store := &fakeSource{fs: fs, items: files("a", 0, 10), size: 4}
	l := &Loop{Path: "/data", Tasks: []Task{{"store", store}}, Measure: fs.measure, Now: func() time.Time { return base }}
	l.Pass(t.Context())
	s := l.Status()
	if store.windows != 0 || len(store.removed) != 0 || s.TargetBytes != 60<<30 || s.LastComplete != base || s.Tasks[0].Name != "store" {
		t.Fatalf("pass above the target: %+v, removed %v", s, store.removed)
	}
}

// Below the target a pass merges one window of each store in each round
// and removes the oldest files first until the removed bytes cover the
// need. The next pass continues from the listing position.
func TestPassRemovesOldestFilesAcrossStores(t *testing.T) {
	fs := &fakeFS{free: 55 << 30, total: 1 << 40}
	// Store a holds the even minutes, store b the odd ones, in windows of
	// four files.
	all := files("f", 0, 32)
	var a, b []fakeItem
	for i, f := range all {
		if i%2 == 0 {
			a = append(a, f)
		} else {
			b = append(b, f)
		}
	}
	sa, sb := &fakeSource{fs: fs, items: a, size: 4}, &fakeSource{fs: fs, items: b, size: 4}
	l := &Loop{Path: "/data", Tasks: []Task{{"a", sa}, {"b", sb}}, Measure: fs.measure, Now: func() time.Time { return base }}
	l.Pass(t.Context())
	removed := append(slices.Clone(sa.removed), sb.removed...)
	slices.Sort(removed)
	if fs.free != 60<<30 || !slices.Equal(removed, []string{all[0].name, all[1].name, all[2].name, all[3].name, all[4].name}) {
		t.Fatalf("free %d, removed %v", fs.free>>30, removed)
	}
	s := l.Status()
	if s.Tasks[0].RemovedBytes+s.Tasks[1].RemovedBytes != 5<<30 || s.LastComplete != base {
		t.Fatalf("status %+v", s)
	}
}

// A short listing starts again in the next round until the need is covered
// or a listing removes nothing.
func TestPassRemovesAllOfAShortListing(t *testing.T) {
	fs := &fakeFS{free: 30 << 30, total: 1 << 40}
	store := &fakeSource{fs: fs, items: files("a", 0, 20), size: 8}
	l := &Loop{Path: "/data", Tasks: []Task{{"store", store}}, Measure: fs.measure, Now: func() time.Time { return base }}
	l.Pass(t.Context())
	if len(store.items) != 0 || store.removed[0] != files("a", 0, 20)[0].name || l.Status().LastComplete != base {
		t.Fatalf("left %d, removed %v", len(store.items), store.removed)
	}
}

// A skipped source keeps its files and counts its skips; the others go on.
func TestPassSkipsABusyStore(t *testing.T) {
	fs := &fakeFS{free: 10 << 30, total: 1 << 40}
	busy := &fakeSource{fs: fs, items: files("b", 0, 10), size: 4, skip: "store_busy"}
	idle := &fakeSource{fs: fs, items: files("i", 100, 10), size: 4}
	l := &Loop{Path: "/data", Tasks: []Task{{"busy", busy}, {"idle", idle}}, Measure: fs.measure, Now: func() time.Time { return base }}
	l.Pass(t.Context())
	l.Pass(t.Context())
	s := l.Status()
	if len(busy.removed) != 0 || len(idle.items) != 0 || s.Tasks[0].Skip != "store_busy" || s.Tasks[0].Skips != 2 || s.Tasks[1].Skips != 0 {
		t.Fatalf("status %+v, removed %v", s, idle.removed)
	}
	busy.skip = ""
	l.Pass(t.Context())
	if s := l.Status(); s.Tasks[0].Skips != 0 || s.Tasks[0].Removed == 0 {
		t.Fatalf("status after the store is free: %+v", s)
	}
}

// A source with a limit of one, such as the templates, gives at most one
// candidate in a pass. Its removal counts also when it frees no bytes now.
// A window's Release comes after the removals of its round.
func TestPassRespectsTheLimitOfASource(t *testing.T) {
	fs := &fakeFS{free: 50 << 30, total: 1 << 40}
	store := &fakeSource{fs: fs, items: files("f", 60, 8), size: 100}
	templates := &fakeSource{fs: fs, size: 100, limit: 1, items: []fakeItem{
		{name: "t-a", at: base.Add(-2 * time.Minute)}, {name: "t-b", at: base.Add(-time.Minute)}}}
	var released []int
	held := releasing{templates, func() { released = append(released, len(templates.removed)) }}
	l := &Loop{Path: "/data", Tasks: []Task{{"templates", held}, {"store", store}}, Measure: fs.measure, Now: func() time.Time { return base }}
	l.Pass(t.Context())
	s := l.Status()
	if !slices.Equal(templates.removed, []string{"t-a"}) || len(store.removed) != 8 || s.Tasks[0].Removed != 1 || s.Tasks[0].Skip != "" {
		t.Fatalf("templates %v, files %v, status %+v", templates.removed, store.removed, s)
	}
	if len(released) == 0 || released[0] != 1 {
		t.Fatalf("releases %v", released)
	}
	l.Pass(t.Context())
	if !slices.Equal(templates.removed, []string{"t-a", "t-b"}) {
		t.Fatalf("templates %v", templates.removed)
	}
}

// releasing adds a Release to each window of a source.
type releasing struct {
	*fakeSource
	release func()
}

func (r releasing) Window() Window {
	w := r.fakeSource.Window()
	w.Release = r.release
	return w
}

// The time stops new rounds. The removals of a listed round go on within
// the need, so a pass with slow windows still removes files.
func TestPassStopsAtItsTime(t *testing.T) {
	fs := &fakeFS{free: 0, total: 1 << 40}
	now := base
	clock := func() time.Time { now = now.Add(5 * time.Second); return now }
	store := &fakeSource{fs: fs, items: files("f", 0, 400), size: 8}
	l := &Loop{Path: "/data", Tasks: []Task{{"store", store}}, Measure: fs.measure, Now: clock}
	l.Pass(t.Context())
	if n := len(store.removed); n == 0 || n >= 400 {
		t.Fatalf("removed %d files in one pass", n)
	}
	if s := l.Status(); !s.LastComplete.IsZero() {
		t.Fatalf("an incomplete pass is complete: %+v", s)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := len(store.removed)
	l.Pass(ctx)
	if len(store.removed) != before {
		t.Fatal("a pass ran after its context ended")
	}
}

// slowSource takes the whole time of a pass to list a window.
type slowSource struct {
	*fakeSource
	now *time.Time
}

func (s slowSource) Window() Window {
	*s.now = s.now.Add(PassTime)
	return s.fakeSource.Window()
}

func TestPassRemovesFromASlowWindow(t *testing.T) {
	fs := &fakeFS{free: 58 << 30, total: 1 << 40}
	now := base
	store := &fakeSource{fs: fs, items: files("f", 0, 40), size: 8}
	l := &Loop{Path: "/data", Tasks: []Task{{"store", slowSource{store, &now}}}, Measure: fs.measure, Now: func() time.Time { return now }}
	l.Pass(t.Context())
	if len(store.removed) != 2 || store.windows != 1 {
		t.Fatalf("removed %v in %d windows", store.removed, store.windows)
	}
}
