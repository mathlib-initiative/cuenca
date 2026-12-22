package controller

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func request(name string) Request {
	return Request{RequestID: name, Project: "tauceti", Commit: strings.Repeat("c", 40), Targets: []string{"TauCeti"}}
}

// stored is a new record of the request, as Submit gives it to the store.
func stored(name string) Record {
	return Record{Request: request(name), Principal: "agent", Owner: "agent", Toolchain: "leanprover/lean4:v4.36.0-rc2", Priority: 5}
}

func TestStoreKeepsRequestsAcrossARestart(t *testing.T) {
	root := t.TempDir()
	s, err := OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(root); err == nil {
		t.Fatal("two controllers opened one state directory")
	}
	now := time.Unix(1_800_000_000, 0)
	a, created, err := s.Submit(stored("a"), now)
	if err != nil || !created || a.State != StateQueued || a.Sequence != 1 {
		t.Fatalf("submit: %+v %v %v", a, created, err)
	}
	// The same name with the same content is the same request; other content is refused.
	again, created, err := s.Submit(stored("a"), now.Add(time.Hour))
	if err != nil || created || again.Sequence != 1 || !again.Submitted.Equal(now) {
		t.Fatalf("second submit: %+v %v %v", again, created, err)
	}
	other := stored("a")
	other.Request.Targets = []string{"Mathlib"}
	if _, _, err := s.Submit(other, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("submit with other content: %v", err)
	}
	b, _, err := s.Submit(stored("b"), now)
	if err != nil || b.Sequence != 2 {
		t.Fatalf("second request: %+v %v", b, err)
	}
	a.State = StateRunning
	a.Attempts = []Attempt{{Name: "a-a1", Machine: "m1", Started: now}}
	if err := s.Save(a); err != nil {
		t.Fatal(err)
	}
	b.State, b.Ended = StateSucceeded, now
	if err := s.Save(b); err != nil {
		t.Fatal(err)
	}
	// A crash left an active mark without a record, and an active mark of a
	// request that ended.
	for _, name := range []string{"ghost", "b"} {
		if err := os.WriteFile(filepath.Join(root, "active", name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A record that cannot be read does not hold the others back.
	if err := os.WriteFile(filepath.Join(root, "active", "broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.requestDir("broken"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.requestDir("broken"), "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	active, damaged, err := s.Active()
	if len(damaged) != 1 || damaged[0] != "broken" {
		t.Fatalf("damaged: %v", damaged)
	}
	if err != nil || len(active) != 1 || active[0].Request.RequestID != "a" || active[0].Current() == nil || active[0].Current().Machine != "m1" {
		t.Fatalf("active after the restart: %+v %v", active, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "active")); len(entries) != 2 {
		t.Fatalf("the active list was not repaired: %v", entries)
	}
	if got, err := s.Load("b"); err != nil || got.State != StateSucceeded {
		t.Fatalf("ended request: %+v %v", got, err)
	}
	if _, err := s.Load("absent"); !os.IsNotExist(err) {
		t.Fatalf("load of an unknown request: %v", err)
	}
	if _, err := s.Load("../a"); !os.IsNotExist(err) {
		t.Fatalf("load of a path: %v", err)
	}
	// Arrival numbers go on after the restart.
	c, _, err := s.Submit(stored("c"), now)
	if err != nil || c.Sequence != 3 {
		t.Fatalf("request after the restart: %+v %v", c, err)
	}
}

func TestRequestEnvelope(t *testing.T) {
	if err := request("ok-1").Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Request){
		"name with a slash": func(r *Request) { r.RequestID = "a/b" },
		"name too long":     func(r *Request) { r.RequestID = strings.Repeat("a", 55) },
		"no project":        func(r *Request) { r.Project = "" },
		"short commit":      func(r *Request) { r.Commit = "abc1234" },
		"upper commit":      func(r *Request) { r.Commit = strings.Repeat("C", 40) },
		"empty target":      func(r *Request) { r.Targets = []string{""} },
		"option":            func(r *Request) { r.Targets = []string{"-R"} },
		"configuration":     func(r *Request) { r.Targets = []string{"-Kfoo=bar"} },
		"space":             func(r *Request) { r.Targets = []string{"Tau Ceti"} },
		"too many":          func(r *Request) { r.Targets = slices.Repeat([]string{"T"}, MaxTargets+1) },
		"wfail too many":    func(r *Request) { r.WarningsAsErrors, r.Targets = true, slices.Repeat([]string{"T"}, MaxTargets) },
	} {
		r := request("x")
		change(&r)
		if err := r.Validate(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	// Targets pass as they are; warnings_as_errors adds --wfail before them.
	r := request("x")
	r.Targets, r.WarningsAsErrors = []string{"TauCeti:docs", "+Mod.Name"}, true
	if err := r.Validate(); err != nil || !slices.Equal(r.LakeArguments(), []string{"--wfail", "TauCeti:docs", "+Mod.Name"}) {
		t.Fatal(r.LakeArguments(), err)
	}
}

func TestNameThatACrashCutShortMatchesNoOtherName(t *testing.T) {
	root := t.TempDir()
	s, err := OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.addTombstone("foo-bar"); err != nil {
		t.Fatal(err)
	}
	// A crash cut short the line of another name, "foo-ba". The file name is a
	// hash of the request name, so the rename puts the cut line in the file
	// of "foo-ba".
	f, err := os.OpenFile(s.tombstoneFile("foo-bar"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\nfoo-ba"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Rename(s.tombstoneFile("foo-bar"), s.tombstoneFile("foo-ba")); err != nil {
		t.Fatal(err)
	}
	if used, err := s.hasTombstone("foo-ba"); err != nil || used {
		t.Fatal("a line without its end counts as a name: ", used, err)
	}
	// The next removal writes the whole line after the cut one.
	if err := s.addTombstone("foo-ba"); err != nil {
		t.Fatal(err)
	}
	if used, err := s.hasTombstone("foo-ba"); err != nil || !used {
		t.Fatal(used, err)
	}
}

func TestStoreOfAnotherFormatIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	for range 2 {
		s, err := OpenStore(root)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "2\n" {
		t.Fatalf("%q %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(root, "version"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(root); err == nil || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), `"1"`) || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("a store of version 1 is opened: %v", err)
	}
	// A directory with content and no version file.
	older := t.TempDir()
	if err := os.Mkdir(filepath.Join(older, "orphans"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(older); err == nil || !strings.Contains(err.Error(), older) || !strings.Contains(err.Error(), "no version file") {
		t.Fatalf("a store without a version file is opened: %v", err)
	}
	if _, err := os.Stat(filepath.Join(older, "requests")); !os.IsNotExist(err) {
		t.Fatal("the refused store was changed: ", err)
	}
	// An empty directory is a new store.
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func TestNewStoreAfterAnInterruptedOpeningAndWithOpenersAtOnce(t *testing.T) {
	// An opener stopped before it renamed its temporary version file.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".version-123"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(root)
	if err != nil {
		t.Fatal("a store with a temporary version file alone is refused: ", err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(root, ".version-123")); !os.IsNotExist(err) {
		t.Fatal("the temporary version file stays: ", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "2\n" {
		t.Fatalf("%q %v", b, err)
	}
	// An opener stopped after it linked its temporary version file.
	if err := os.Link(filepath.Join(root, "version"), filepath.Join(root, ".version-456")); err != nil {
		t.Fatal(err)
	}
	if s, err = OpenStore(root); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(root, ".version-456")); !os.IsNotExist(err) {
		t.Fatal("the temporary version file stays beside the version file: ", err)
	}
	// Content beside it is still content.
	older := t.TempDir()
	for _, file := range []string{".version-123", "sequence"} {
		if err := os.WriteFile(filepath.Join(older, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := OpenStore(older); err == nil || !strings.Contains(err.Error(), "no version file") {
		t.Fatalf("a store with content and without a version file is opened: %v", err)
	}
	// The store takes its lock after the version, so the version step is
	// tested alone: openers of one new directory at once all pass it, also
	// beside the temporary version file of an opener that died. None of them
	// leaves a temporary version file.
	for round := range 50 {
		root := filepath.Join(t.TempDir(), "state")
		if round%2 == 1 {
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".version-died"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		begin := make(chan struct{})
		errs := make(chan error, 16)
		for range 16 {
			wg.Go(func() {
				<-begin
				errs <- openVersion(root, StoreVersion)
			})
		}
		close(begin)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal("an opener at the same time as others failed: ", err)
			}
		}
		if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "2\n" {
			t.Fatalf("%q %v", b, err)
		}
		if left, _ := filepath.Glob(filepath.Join(root, ".version-*")); len(left) != 0 {
			t.Fatalf("temporary version files stay: %v", left)
		}
	}
}

// takeTurns makes two openers take turns at each write of a temporary version
// file: the other opener runs until its own write or to its end. An opener
// calls wait before it begins, and end at its end. Opener 0 begins.
func takeTurns(t *testing.T) (wait func(opener int), end func()) {
	var mu sync.Mutex
	wake := [2]chan struct{}{make(chan struct{}, 1), make(chan struct{}, 1)}
	var finished [2]bool
	current := 0
	pass := func(last bool) {
		mu.Lock()
		me, other := current, 1-current
		finished[me] = finished[me] || last
		if finished[other] {
			mu.Unlock()
			return
		}
		current = other
		mu.Unlock()
		wake[other] <- struct{}{}
		if !last {
			<-wake[me]
		}
	}
	publishing = func() { pass(false) }
	t.Cleanup(func() { publishing = func() {} })
	return func(opener int) {
		if opener == 1 {
			<-wake[1]
		}
	}, func() { pass(true) }
}

// Each opener runs between the write and the link of the other one's
// temporary version file. Both open the store.
func TestTwoOpenersThatTakeTurnsBothOpenTheStore(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	wait, end := takeTurns(t)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			wait(i)
			errs[i] = openVersion(root, StoreVersion)
			end()
		})
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("the openers: %v, %v", errs[0], errs[1])
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "2\n" {
		t.Fatalf("%q %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".version-*")); len(left) != 0 {
		t.Fatalf("temporary version files stay: %v", left)
	}
}
