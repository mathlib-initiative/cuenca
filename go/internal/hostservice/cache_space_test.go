package hostservice

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
)

// cacheDirectory makes a cache directory with cuenca.lock and files of 10
// bytes each, the oldest first, one minute apart.
func cacheDirectory(t *testing.T, root, entries string, names ...string) string {
	t.Helper()
	dir := filepath.Join(root, entries)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cuenca.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	for i, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func present(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// removeAll removes every candidate of one window, oldest first, releases
// the window and returns it.
func removeAll(t *testing.T, s diskspace.Source) diskspace.Window {
	t.Helper()
	w := s.Window()
	slices.SortFunc(w.Candidates, func(a, b diskspace.Candidate) int { return a.Time.Compare(b.Time) })
	for _, c := range w.Candidates {
		if freed, skip := s.Remove(c); freed <= 0 || skip != "" {
			t.Fatalf("remove %+v: %d %q", c, freed, skip)
		}
	}
	if w.Release != nil {
		w.Release()
	}
	return w
}

// A cache source lists only cache file names, keeps a file with an unsafe
// mode, lists nothing while a build holds the lock, and holds the lock from
// a window to its release.
func TestCacheSourceRules(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(root, "store")
	dir := cacheDirectory(t, store, "artifacts", "0000000000000001.ltar", "0000000000000002.olean", "not-an-artifact", "0000000000000004.ilean", "0000000000000005.olean.tmp")
	if err := os.Chmod(filepath.Join(dir, "0000000000000004.ilean"), 0o666); err != nil {
		t.Fatal(err)
	}
	s := newCacheSource(store, "artifacts", nativeArtifact, nil)
	// A build holds the store.
	lock, err := buildcontext.Lock(filepath.Join(store, "cuenca.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if w := s.Window(); w.Skip != "store_busy" {
		t.Fatalf("window of a busy store: %+v", w)
	}
	lock.Close()
	w := s.Window()
	if w.Skip != "" || w.More || w.Kept != 1 || len(w.Candidates) != 3 {
		t.Fatalf("window: %+v", w)
	}
	// The window holds the lock until its release.
	if _, err := buildcontext.Lock(filepath.Join(store, "cuenca.lock"), true, false); err == nil {
		t.Fatal("a build took the lock of a window")
	}
	for _, c := range w.Candidates {
		if freed, skip := s.Remove(c); skip != "" || freed <= 0 {
			t.Fatalf("remove %+v: %d %q", c, freed, skip)
		}
	}
	if got := present(t, dir); !slices.Equal(got, []string{"0000000000000004.ilean", "not-an-artifact"}) {
		t.Fatalf("left %v", got)
	}
	w.Release()
	if lock, err := buildcontext.Lock(filepath.Join(store, "cuenca.lock"), true, false); err != nil {
		t.Fatal(err)
	} else {
		lock.Close()
	}
	// A directory that does not exist gives nothing, and no skip.
	if w := newCacheSource(filepath.Join(root, "absent"), "", mathlibArchive, nil).Window(); w.Skip != "" || w.More || len(w.Candidates) != 0 {
		t.Fatalf("absent directory: %+v", w)
	}
}

// A cache source keeps its listing position between windows, and starts a
// new listing after the end. A Mathlib directory holds its archives itself.
func TestCacheSourceListsInWindows(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for i := range WindowNames + 10 {
		names = append(names, fmt.Sprintf("%016x.ltar", i))
	}
	cacheDirectory(t, root, "", names...)
	s := newCacheSource(root, "", mathlibArchive, nil)
	first := s.Window()
	first.Release()
	second := s.Window()
	second.Release()
	if !first.More || second.More || len(first.Candidates)+len(second.Candidates) != WindowNames+10 {
		t.Fatalf("windows of %d and %d files, more %v %v", len(first.Candidates), len(second.Candidates), first.More, second.More)
	}
	if again := removeAll(t, s); len(again.Candidates) != len(first.Candidates) || !again.More {
		t.Fatalf("a new listing: %d files, more %v", len(again.Candidates), again.More)
	}
	if got, want := len(present(t, root)), 1+WindowNames+10-len(first.Candidates); got != want {
		t.Fatalf("%d entries left, want %d", got, want)
	}
	// A directory that another one replaces during a listing gives no more
	// names; the next listing opens the new one.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	cacheDirectory(t, root, "", "0000000000000001.ltar")
	if w := removeAll(t, s); len(w.Candidates) != 0 || w.More {
		t.Fatalf("window of a removed directory: %+v", w)
	}
	if w := removeAll(t, s); len(w.Candidates) != 1 || w.More {
		t.Fatalf("window of a new directory: %+v", w)
	}
}

// The head's store keeps everything while an attempt of its cache key runs,
// and the files that the output map of a retained ended attempt names, also
// when they are older than the attempt. Other files go, and a released
// attempt protects nothing.
func TestHeadStoreKeepsThePublishableOutputsOfRetainedAttempts(t *testing.T) {
	client, _, service, store, spec := attemptService(t)
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(root, "native-lake-cache", environment)
	dir := cacheDirectory(t, head, "artifacts", "0000000000000001.olean", "0000000000000002.olean", "0000000000000003.art", "0000000000000004.ilean")
	tasks := CacheTasks(environment, Stores{Head: head, WorkerNative: filepath.Join(root, "worker"), Mathlib: MathlibGlob(root, environment)}, service.Attempts)
	if len(tasks) != 3 || tasks[0].Name != "head-native/"+environment {
		t.Fatalf("tasks %+v", tasks)
	}
	s := tasks[0].Source
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// The artifacts of the builds that do not publish need no protection.
	patches := cacheDirectory(t, head, filepath.Join(buildcontext.UnpublishedDirectoryName, "artifacts"), "0000000000000001.olean")
	if w := removeAll(t, s); len(w.Candidates) != 1 || !w.More || len(present(t, patches)) != 0 {
		t.Fatalf("window of the unpublished artifacts: %+v", w)
	}
	if w := s.Window(); w.Skip != "attempt_running" {
		t.Fatalf("window while an attempt runs: %+v", w)
	}
	// The output map names a file and an integer output (<hash>.art).
	write(t, filepath.Join(store.ResultDirectory(spec.Name), "lake-outputs.jsonl"),
		"\"2026-03-17\"\n[\"00000000000000aa\",{\"o\":\"0000000000000002.olean\",\"r\":3}]\n", 0600)
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(patches)); err != nil {
		t.Fatal(err)
	}
	w := removeAll(t, s)
	if w.Kept != 2 || len(w.Candidates) != 2 {
		t.Fatalf("window with a retained attempt: %+v", w)
	}
	if got := present(t, dir); !slices.Equal(got, []string{"0000000000000002.olean", "0000000000000003.art"}) {
		t.Fatalf("left %v", got)
	}
	write(t, filepath.Join(dir, "0000000000000005"), "0123456789", 0600)
	// After its release the attempt protects nothing.
	if _, err := client.ReleaseAttempt(t.Context(), spec.Name, false); err != nil {
		t.Fatal(err)
	}
	if w := removeAll(t, s); w.Kept != 0 || len(w.Candidates) != 3 {
		t.Fatalf("window after the release: %+v", w)
	}
	// A record that cannot be read protects the whole store.
	write(t, filepath.Join(store.StartDirectory(), "..", "records", "r-damaged", "record.json"), "{", 0600)
	if w := s.Window(); w.Skip != "attempt_records_unreadable" {
		t.Fatalf("window with a damaged record: %+v", w)
	}
}

// The free-space loop with the cache sources: free space returns above the
// target, the oldest files go first across stores, a busy Mathlib directory
// stays, and the status shows a complete pass.
func TestFreeSpaceLoopEvictsCachesOldestFirst(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := environment
	head := filepath.Join(root, "native-lake-cache", key)
	worker := filepath.Join(root, "host", "workspaces", "native-cache", key)
	mathlib := filepath.Join(root, "artifact-cache", "mathlib", key)
	busy := filepath.Join(root, "artifact-cache", "mathlib-zbusy", key)
	var a, b, m, x []string
	for i := range 40 {
		a = append(a, fmt.Sprintf("%016x.olean", 4*i))
		b = append(b, fmt.Sprintf("%016x.olean", 4*i+1))
		m = append(m, fmt.Sprintf("%016x.ltar", 4*i+2))
		x = append(x, fmt.Sprintf("%016x.ltar", 4*i+3))
	}
	cacheDirectory(t, head, "artifacts", a...)
	cacheDirectory(t, worker, "artifacts", b...)
	cacheDirectory(t, mathlib, "", m...)
	cacheDirectory(t, busy, "", x...)
	lock, err := buildcontext.Lock(filepath.Join(busy, "cuenca.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	attempts, err := attempt.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tasks := CacheTasks(key, Stores{Head: head, WorkerNative: worker, Mathlib: MathlibGlob(root, key)}, attempts)
	// The filesystem: the target is a quarter of it, and the stores hold
	// all that is not free.
	var used int64
	for _, dir := range []string{filepath.Join(head, "artifacts"), filepath.Join(worker, "artifacts"), mathlib, busy} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			info, _ := e.Info()
			used += blocks(info)
		}
	}
	// The target is twice the stores, and other data leaves free half of
	// the stores below the target.
	removed := int64(0)
	total, other := 8*used, 11*used/2
	measure := func(string) (uint64, uint64, error) {
		return uint64(total - other - (used - removed)), uint64(total), nil
	}
	loop := &diskspace.Loop{Path: root, Tasks: tasks, Measure: measure}
	// Each removal frees its bytes.
	for i, task := range tasks {
		loop.Tasks[i].Source = counting{task.Source, &removed}
	}
	loop.Pass(t.Context())
	if free, _, _ := measure(""); free < diskspace.Target(uint64(total)) {
		t.Fatalf("free %d is below the target %d", free, diskspace.Target(uint64(total)))
	}
	status := loop.Status()
	left := map[string][]string{}
	for _, dir := range []string{filepath.Join(head, "artifacts"), filepath.Join(worker, "artifacts"), mathlib, busy} {
		left[dir] = present(t, dir)
	}
	if len(left[busy]) != 41 {
		t.Fatalf("the busy store lost files: %d", len(left[busy]))
	}
	if status.LastComplete.IsZero() {
		t.Fatalf("status %+v", status)
	}
	for _, task := range status.Tasks {
		if task.Removed == 0 || task.Skip != "" {
			t.Fatalf("status %+v", task)
		}
	}
	// The oldest files of each store went: what is left is the newest.
	for _, dir := range []string{filepath.Join(head, "artifacts"), filepath.Join(worker, "artifacts")} {
		files := slices.DeleteFunc(left[dir], func(n string) bool { return n == "cuenca.lock" })
		if len(files) == 0 || len(files) == 40 || !slices.IsSorted(files) || files[len(files)-1] != fmt.Sprintf("%016x.olean", 4*39+map[bool]int{true: 0, false: 1}[dir == filepath.Join(head, "artifacts")]) {
			t.Fatalf("%s holds %v", dir, files)
		}
	}
}

// The Mathlib source finds the directories of a cache key at the start of
// each listing and lists them one after another; a busy directory skips it.
func TestMathlibSourceFindsNewDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cacheDirectory(t, filepath.Join(root, "artifact-cache", "mathlib", environment), "", "0000000000000001.ltar", "0000000000000002.ltar")
	cacheDirectory(t, filepath.Join(root, "artifact-cache", "other", environment), "", "0000000000000003.ltar")
	s := CacheTasks(environment, Stores{WorkerNative: filepath.Join(root, "worker"), Mathlib: MathlibGlob(root, environment)}, nil)[1].Source
	if w := s.Window(); len(w.Candidates) != 2 || w.More {
		t.Fatalf("window: %+v", w)
	} else {
		w.Release()
	}
	added := filepath.Join(root, "artifact-cache", "mathlib-new", environment)
	cacheDirectory(t, added, "", "0000000000000004.ltar")
	// The archives of the builds that do not publish.
	cacheDirectory(t, added, buildcontext.UnpublishedDirectoryName, "0000000000000005.ltar", "0000000000000006.ltar", "0000000000000007.ltar")
	for _, want := range []int{2, 3, 1} {
		w := s.Window()
		if len(w.Candidates) != want || w.More != (want != 1) {
			t.Fatalf("window: %+v, want %d candidates", w, want)
		}
		w.Release()
	}
	lock, err := buildcontext.Lock(filepath.Join(added, "cuenca.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	s.Window().Release()
	if w := s.Window(); w.Skip != "store_busy" {
		t.Fatalf("window of a busy directory: %+v", w)
	}
}

// counting adds the bytes of each removal to a total, as a filesystem frees them.
type counting struct {
	diskspace.Source
	total *int64
}

func (c counting) Remove(candidate diskspace.Candidate) (int64, string) {
	freed, skip := c.Source.Remove(candidate)
	if freed > 0 {
		*c.total += freed
	}
	return freed, skip
}

func blocks(info os.FileInfo) int64 { return info.Sys().(*syscall.Stat_t).Blocks * 512 }
