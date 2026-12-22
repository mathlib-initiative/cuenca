package attempt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProgressRoundTripAndClamp(t *testing.T) {
	s, c := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	dir := s.ResultDirectory("r-a1")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Progress("r-a1"); ok {
		t.Fatal("missing progress reported")
	}
	want := Progress{ObservedAt: c.t, Head: ProgressGroup{Workers: 1, Capacity: 8, Assigned: 3, JobsDone: 7}, Workers: ProgressGroup{Workers: 2, Capacity: 32, Assigned: -4, JobsDone: 1 << 40}}
	if err := WriteProgress(dir, want); err != nil {
		t.Fatal(err)
	}
	got, ok := s.Progress("r-a1")
	if !ok || !got.ObservedAt.Equal(c.t) || got.Head != want.Head || got.Workers.Assigned != 0 || got.Workers.JobsDone != maxProgressCount || got.Version != ProgressVersion {
		t.Fatalf("%+v %v", got, ok)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
	if _, ok := s.Progress("../r-a1"); ok {
		t.Fatal("invalid name accepted")
	}
}

func TestProgressRefusesUntrustedFiles(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	dir := s.ResultDirectory("r-a1")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ProgressFile)
	valid := `{"version":1,"observed_at":"2026-11-13T12:00:00Z","head":{"workers":1,"capacity":1,"assigned":0,"jobs_done":0},"workers":{"workers":0,"capacity":0,"assigned":0,"jobs_done":0}}`
	for label, content := range map[string]string{
		"oversized":     valid + strings.Repeat(" ", MaxProgressBytes),
		"malformed":     `{"version":1,`,
		"unknown field": strings.Replace(valid, `"version":1`, `"version":1,"secret":"x"`, 1),
		"other version": strings.Replace(valid, `"version":1`, `"version":2`, 1),
		"zero time":     strings.Replace(valid, `"2026-11-13T12:00:00Z"`, `"0001-01-01T00:00:00Z"`, 1),
		"two objects":   valid + `{}`,
		"stray bracket": valid + `]`,
		"stray brace":   valid + "\n}",
		"garbage":       valid + ` x`,
		"array":         `[` + valid + `]`,
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, ok := s.Progress("r-a1"); ok {
			t.Errorf("%s progress accepted", label)
		}
	}
	// Trailing white space is no second value.
	if err := os.WriteFile(path, []byte(valid+"\n \t\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Progress("r-a1"); !ok {
		t.Fatal("valid progress refused")
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Progress("r-a1"); ok {
		t.Fatal("linked progress accepted")
	}
}

func TestWriteProgressFailureIsReported(t *testing.T) {
	if err := WriteProgress(filepath.Join(t.TempDir(), "missing"), Progress{ObservedAt: time.Now()}); err == nil {
		t.Fatal("write into a missing directory succeeded")
	}
}

func TestObserveNeverChangesAttempts(t *testing.T) {
	s, c := open(t)
	for _, name := range []string{"r-a1", "r-a2", "r-a3"} {
		s.MaxRunningAttempts = 3
		if _, err := s.Accept(t.Context(), spec(name)); err != nil {
			t.Fatal(err)
		}
	}
	// r-a1 runs, r-a2 waits to start, r-a3's process is gone.
	running, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	defer running.End()
	gone, err := s.Begin("r-a3")
	if err != nil {
		t.Fatal(err)
	}
	gone.lock.Close()
	list, err := s.Observe()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "r-a1" || list[0].State != StateRunning || list[1].Name != "r-a2" || list[1].State != StateStarting {
		t.Fatalf("%+v", list)
	}
	for _, name := range []string{"r-a1", "r-a2", "r-a3"} {
		if exists(filepath.Join(s.dir(name), "ended")) {
			t.Fatalf("observation ended %s", name)
		}
	}
	// Past its start limit, a waiting attempt is not listed, and Observe
	// does not mark it as ended.
	c.t = c.t.Add(time.Hour)
	if list, err := s.Observe(); err != nil || len(list) != 1 || list[0].Name != "r-a1" {
		t.Fatalf("%+v %v", list, err)
	}
	if exists(filepath.Join(s.dir("r-a2"), "ended")) {
		t.Fatal("observation ended r-a2")
	}
}
