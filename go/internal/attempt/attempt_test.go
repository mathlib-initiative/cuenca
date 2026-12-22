package attempt

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"golang.org/x/sys/unix"
)

const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func spec(name string) Spec {
	return Spec{Version: Version, Name: name, SourceFormat: "git-recipe-v2", SourceSHA256: digest, CacheKey: digest,
		LakeArguments: []string{"Pilot"}, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func open(t *testing.T) (*Store, *clock) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)}
	s.Now = c.now
	return s, c
}

func state(t *testing.T, s *Store, name string) string {
	t.Helper()
	status, err := s.Inspect(name)
	if err != nil {
		t.Fatal(err)
	}
	return status.State
}

func TestAttemptRunsOnceFromAcceptanceToEnd(t *testing.T) {
	s, _ := open(t)
	status, err := s.Accept(t.Context(), spec("r-a1"))
	if err != nil || status.State != StateStarting {
		t.Fatal(status, err)
	}
	if !exists(filepath.Join(s.StartDirectory(), "r-a1")) {
		t.Fatal("no start file")
	}
	run, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	if got := state(t, s, "r-a1"); got != StateRunning {
		t.Fatal(got)
	}
	if err := s.Remove("r-a1"); !errors.Is(err, ErrRunning) {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.ResultDirectory("r-a1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.ResultDirectory("r-a1"), "result.json"), []byte(`{"state":"succeeded"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"build.log": "built", "worker-1.log": "run done", "stub.log": "job complete", "artifacts.tar": "outputs"} {
		if err := os.WriteFile(filepath.Join(s.ResultDirectory("r-a1"), file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RuntimeLogs("r-a1", io.Discard); !errors.Is(err, ErrRunning) {
		t.Fatal(err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	status, err = s.Inspect("r-a1")
	if err != nil || status.State != StateEnded || !strings.Contains(string(status.Result), "succeeded") {
		t.Fatal(status, err)
	}
	// RuntimeLogs holds the runtime logs; the build log has its own resource.
	var archive bytes.Buffer
	if err := s.RuntimeLogs("r-a1", &archive); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for r := tar.NewReader(&archive); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		got[h.Name] = string(b)
	}
	if len(got) != 2 || got["worker-1.log"] != "run done" || got["stub.log"] != "job complete" {
		t.Fatal(got)
	}
	// Begin refuses an attempt that has ended.
	if _, err := s.Begin("r-a1"); !errors.Is(err, ErrOver) {
		t.Fatal(err)
	}
	if err := s.Remove("r-a1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Inspect("r-a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if exists(filepath.Join(s.StartDirectory(), "r-a1")) {
		t.Fatal("the start file stays")
	}
	if err := s.Remove("r-a1"); err != nil {
		t.Fatal(err)
	}
	// A start of the removed attempt that arrives late makes no new attempt.
	if _, err := s.Accept(t.Context(), spec("r-a1")); !errors.Is(err, ErrUsed) {
		t.Fatal(err)
	}
	if _, err := s.Begin("r-a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestReleaseOfANameThatIsNotHereUsesTheNameUp(t *testing.T) {
	s, c := open(t)
	// The caller abandoned the attempt before this machine answered its start.
	if err := s.Remove("r-a1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(t.Context(), spec("r-a1")); !errors.Is(err, ErrUsed) {
		t.Fatal(err)
	}
	// The store deletes the tombstone when no start of the name can still arrive.
	c.t = c.t.Add(TombstoneLifetime + time.Hour)
	if err := os.Chtimes(filepath.Join(s.root, "tombstones", "r-a1"), c.t.Add(-TombstoneLifetime-time.Minute), c.t.Add(-TombstoneLifetime-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(t.Context(), spec("r-a2")); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(s.root, "tombstones", "r-a1")) {
		t.Fatal("the tombstone stays for ever")
	}
}

func TestRemoveAndAcceptExcludeEachOther(t *testing.T) {
	s, _ := open(t)
	s.MaxRunningAttempts = 1000
	// A holder of the store's lock stands for an Accept that is at work.
	held, err := s.lockStore()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Remove("r-a1") }()
	select {
	case err := <-done:
		t.Fatalf("Remove did not wait for the store's lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	held.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// A start and a release of one name at the same time: the release either
	// finds the attempt, which has not ended, or uses the name up first.
	for i := range 100 {
		name := fmt.Sprintf("s-a%d", i)
		var accepted, removed error
		var both sync.WaitGroup
		both.Add(2)
		go func() {
			defer both.Done()
			_, accepted = s.Accept(t.Context(), spec(name))
		}()
		go func() {
			defer both.Done()
			removed = s.Remove(name)
		}()
		both.Wait()
		switch {
		case accepted == nil && errors.Is(removed, ErrRunning):
		case errors.Is(accepted, ErrUsed) && removed == nil:
		default:
			t.Fatalf("%s: accept %v, remove %v", name, accepted, removed)
		}
	}
}

func TestLeftoversOfAStoppedProcessAreDeleted(t *testing.T) {
	s, _ := open(t)
	records := filepath.Join(s.root, "records")
	// A process stopped inside an Accept and inside a Remove.
	for _, dir := range []string{".new-123", ".removed-old-a1"} {
		if err := os.MkdirAll(filepath.Join(records, dir, "result"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// It also stopped between the temporary file of a start file and its rename.
	if err := os.WriteFile(filepath.Join(s.root, ".start-456"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(records, ".new-123")) {
		t.Fatal("the record without a name remained")
	}
	if exists(filepath.Join(s.root, ".start-456")) {
		t.Fatal("the temporary file of a start file remained")
	}
	if err := s.Remove("other-a1"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(records, ".removed-old-a1")) {
		t.Fatal("the directory of a removed attempt remained")
	}
	if state(t, s, "r-a1") != StateStarting {
		t.Fatal("the attempt did not stay")
	}
}

// The host removes every entry of the start directory that does not name an
// attempt. So the start directory shows no other entry while attempts arrive.
func TestStartDirectoryHoldsOnlyAttemptNames(t *testing.T) {
	s, _ := open(t)
	s.MaxRunningAttempts = 1000
	stop := make(chan struct{})
	seen := make(chan string, 1)
	go func() {
		defer close(seen)
		for {
			select {
			case <-stop:
				return
			default:
			}
			entries, _ := os.ReadDir(s.StartDirectory())
			for _, e := range entries {
				if !strings.HasPrefix(e.Name(), "r") || !ValidName(e.Name()) {
					seen <- e.Name()
					return
				}
			}
		}
	}()
	for i := range 100 {
		if _, err := s.Accept(t.Context(), spec(fmt.Sprintf("r%d-a1", i))); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if other, found := <-seen; found {
		t.Fatalf("the start directory showed %q", other)
	}
}

func TestCallerThatWentAwayGetsNoAttempt(t *testing.T) {
	s, _ := open(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Accept(ctx, spec("r-a1")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Load("r-a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the attempt exists: ", err)
	}
	if active, err := s.Active(); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
}

func TestStartsAtTheSameMomentDoNotPassTheLimit(t *testing.T) {
	for round := range 20 {
		s, _ := open(t)
		s.MaxRunningAttempts = 2
		var wg sync.WaitGroup
		var mu sync.Mutex
		taken := 0
		for i := range 8 {
			wg.Go(func() {
				// Each caller has its own store on the directory, as two processes have.
				other, err := Open(s.root)
				if err != nil {
					t.Error(err)
					return
				}
				other.MaxRunningAttempts, other.Now = 2, s.Now
				_, err = other.Accept(t.Context(), spec(fmt.Sprintf("r%d-a1", i)))
				if err == nil {
					mu.Lock()
					taken++
					mu.Unlock()
				} else if !errors.Is(err, ErrFull) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if active, err := s.Active(); err != nil || len(active) != 2 || taken != 2 {
			t.Fatalf("round %d: %d accepted, %d active, %v", round, taken, len(active), err)
		}
	}
}

func TestInspectionsAtTheSameMomentAgree(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	run.lock.Close() // the process is gone
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if status, err := s.Inspect("r-a1"); err != nil || status.State != StateEnded {
				t.Errorf("%+v %v", status, err)
			}
		})
	}
	wg.Wait()
}

func TestAcceptIsRepeatableAndRefusesOtherContent(t *testing.T) {
	s, c := open(t)
	first, err := s.Accept(t.Context(), spec("r-a1"))
	if err != nil {
		t.Fatal(err)
	}
	// The host removed the start file and stopped before it started the
	// unit; a second send asks again.
	if err := os.Remove(filepath.Join(s.StartDirectory(), "r-a1")); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Second)
	retry := spec("r-a1")
	retry.Frontend = "default"
	again, err := s.Accept(t.Context(), retry)
	if err != nil || !again.Accepted.Equal(first.Accepted) {
		t.Fatal(again, err)
	}
	if !exists(filepath.Join(s.StartDirectory(), "r-a1")) {
		t.Fatal("no start file after the second send")
	}
	other := spec("r-a1")
	other.LakeArguments = []string{"Other"}
	if _, err := s.Accept(t.Context(), other); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := s.Accept(t.Context(), spec("r-a2")); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	long := spec("r-a3")
	long.DeadlineSeconds = int(MaxDeadline/time.Second) + 1
	if _, err := s.Accept(t.Context(), long); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	bad := spec("Bad")
	if _, err := s.Accept(t.Context(), bad); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestProcessThatDiedLeavesAnEndedAttempt(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	// The kernel frees the lock of a process that is gone.
	run.lock.Close()
	status, err := s.Inspect("r-a1")
	if err != nil || status.State != StateEnded || status.Result != nil {
		t.Fatal(status, err)
	}
	// The ended attempt does not count against MaxRunningAttempts.
	if _, err := s.Accept(t.Context(), spec("r-a2")); err != nil {
		t.Fatal(err)
	}
}

func TestAttemptThatDidNotStartInTimeNeverRuns(t *testing.T) {
	s, c := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(s.StartLimit - time.Second)
	if got := state(t, s, "r-a1"); got != StateStarting {
		t.Fatal(got)
	}
	c.t = c.t.Add(2 * time.Second)
	if got := state(t, s, "r-a1"); got != StateEnded {
		t.Fatal(got)
	}
	// The host's unit comes late: the attempt was reported as ended, and a
	// second attempt may run elsewhere.
	if _, err := s.Begin("r-a1"); !errors.Is(err, ErrOver) {
		t.Fatal(err)
	}
}

func TestLateProcessEndsTheAttemptItself(t *testing.T) {
	s, c := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(s.StartLimit + time.Second)
	if _, err := s.Begin("r-a1"); !errors.Is(err, ErrOver) {
		t.Fatal(err)
	}
	if !exists(filepath.Join(s.dir("r-a1"), "ended")) {
		t.Fatal("no end mark")
	}
}

func TestCancellationBeforeTheStartEndsTheAttempt(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	status, err := s.Cancel("r-a1")
	if err != nil || status.State != StateEnded {
		t.Fatal(status, err)
	}
	if _, err := s.Begin("r-a1"); !errors.Is(err, ErrOver) {
		t.Fatal(err)
	}
	if _, err := s.Cancel("unknown"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestCancellationOfARunningAttemptLeavesTheMark(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("r-a1")); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	status, err := s.Cancel("r-a1")
	if err != nil || status.State != StateRunning || !exists(s.CancelFile("r-a1")) {
		t.Fatal(status, err)
	}
	if run.Remaining() != 600*time.Second {
		t.Fatal(run.Remaining())
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
}

func TestSpecValidation(t *testing.T) {
	for name, change := range map[string]func(*Spec){
		"frontend":                            func(s *Spec) { s.Frontend = "../bad" },
		"version":                             func(s *Spec) { s.Version = Version + 1 },
		"digest":                              func(s *Spec) { s.SourceSHA256 = "x" },
		"clean project without native output": func(s *Spec) { s.CleanProject = true },
		"deadline":                            func(s *Spec) { s.DeadlineSeconds = 0 },
		"long":                                func(s *Spec) { s.DeadlineSeconds = 25 * 3600 },
		"workers":                             func(s *Spec) { s.Workers = []string{"m1", "m1"} },
		"worker slots without workers":        func(s *Spec) { s.WorkerSlots = 4 },
		"too many worker slots":               func(s *Spec) { s.Workers, s.WorkerSlots = []string{"m2"}, 2000 },
		"both worker slot fields": func(s *Spec) {
			s.Workers, s.WorkerSlots, s.WorkerSlotsByHost = []string{"m2"}, 5, map[string]int{"m2": 4}
		},
		"missing worker slot count": func(s *Spec) {
			s.Workers, s.WorkerSlotsByHost = []string{"m2", "m3"}, map[string]int{"m2": 4}
		},
		"slot count for unknown host": func(s *Spec) {
			s.Workers, s.WorkerSlotsByHost = []string{"m2"}, map[string]int{"m3": 4}
		},
		"zero worker slot count": func(s *Spec) {
			s.Workers, s.WorkerSlotsByHost = []string{"m2"}, map[string]int{"m2": 0}
		},
		"empty argument": func(s *Spec) { s.LakeArguments = []string{""} },
	} {
		v := spec("r-a1")
		change(&v)
		if err := v.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// ended makes an attempt that ran and ended, with an empty result directory.
func ended(t *testing.T, s *Store, name string) {
	t.Helper()
	if _, err := s.Accept(t.Context(), spec(name)); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.ResultDirectory(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
}

func TestFilesThatTheBuildShapesAreReadWithinTheirLimits(t *testing.T) {
	s, _ := open(t)
	s.MaxRunningAttempts = 8
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"state":"succeeded"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// A link in the place of result.json, and a result.json above the limit,
	// count as no result.
	ended(t, s, "link")
	if err := os.Symlink(outside, filepath.Join(s.ResultDirectory("link"), "result.json")); err != nil {
		t.Fatal(err)
	}
	ended(t, s, "large")
	large := `{"state":"succeeded","error":"` + strings.Repeat("x", MaxResultBytes) + `"}`
	if err := os.WriteFile(filepath.Join(s.ResultDirectory("large"), "result.json"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "large"} {
		if status, err := s.Inspect(name); err != nil || status.State != StateEnded || status.Result != nil {
			t.Fatalf("%s: the result is read: %s %v", name, status.Result, err)
		}
	}

	// A link in the place of the build log is no build log.
	if err := os.Symlink(outside, s.LogFile("link")); err != nil {
		t.Fatal(err)
	}
	if f, err := s.OpenLog("link"); !errors.Is(err, os.ErrNotExist) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("the build log is a link and is opened: %v", err)
	}

	// The runtime logs leave out links, and hold at most MaxRuntimeLogFiles files.
	for i := range MaxRuntimeLogFiles + 10 {
		if err := os.WriteFile(filepath.Join(s.ResultDirectory("large"), fmt.Sprintf("worker-%03d.log", i)), []byte("run done"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(s.ResultDirectory("large"), "coordinator.log")); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := s.RuntimeLogs("large", &archive); err != nil {
		t.Fatal(err)
	}
	count := 0
	for r := tar.NewReader(&archive); ; count++ {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil || h.Name == "coordinator.log" {
			t.Fatal(h, err)
		}
	}
	if count != MaxRuntimeLogFiles {
		t.Fatalf("the runtime logs hold %d files", count)
	}

	// A record that is a link, or above the limit, is an error of its
	// attempt. The other attempts are listed.
	if _, err := s.Accept(t.Context(), spec("waits")); err != nil {
		t.Fatal(err)
	}
	for name, damage := range map[string]func(path string) error{
		"linked": func(path string) error {
			copied := filepath.Join(t.TempDir(), "record.json")
			b, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(copied, b, 0600)
			}
			if err == nil {
				err = os.Remove(path)
			}
			if err == nil {
				err = os.Symlink(copied, path)
			}
			return err
		},
		"padded": func(path string) error {
			b, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, append(b, bytes.Repeat([]byte(" "), MaxRecordBytes)...), 0600)
			}
			return err
		},
	} {
		if _, err := s.Accept(t.Context(), spec(name)); err != nil {
			t.Fatal(err)
		}
		if err := damage(filepath.Join(s.dir(name), "record.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Load(name); err == nil || errors.Is(err, ErrUnknown) {
			t.Fatalf("%s: the record is read: %v", name, err)
		}
	}
	// Such an attempt counts while a process holds it. It is over when none
	// does, and it can then be removed.
	if _, err := s.Accept(t.Context(), spec("held")); err != nil {
		t.Fatal(err)
	}
	held, err := buildcontext.Lock(filepath.Join(s.dir("held"), "lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir("held"), "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if status, err := s.Inspect("held"); err != nil || status.State != StateStarting {
		t.Fatalf("a held attempt with a damaged record: %+v %v", status, err)
	}
	if active, err := s.Active(); err != nil || len(active) != 2 || active[0].Name != "held" || active[1].Name != "waits" {
		t.Fatalf("active attempts with a held one: %+v %v", active, err)
	}
	if err := s.Remove("held"); !errors.Is(err, ErrRunning) {
		t.Fatalf("removal of a held attempt: %v", err)
	}
	held.Close()
	if active, err := s.Active(); err != nil || len(active) != 1 || active[0].Name != "waits" {
		t.Fatalf("active attempts: %+v %v", active, err)
	}
	for _, name := range []string{"held", "linked", "padded"} {
		if status, err := s.Inspect(name); err != nil || status.State != StateEnded {
			t.Fatalf("%s: %+v %v", name, status, err)
		}
		if err := s.Remove(name); err != nil {
			t.Fatalf("%s: removal: %v", name, err)
		}
		if _, err := s.Inspect(name); !errors.Is(err, ErrUnknown) {
			t.Fatalf("%s after its removal: %v", name, err)
		}
	}

	// A FIFO in the place of result.json does not hold up the store.
	ended(t, s, "fifo")
	if err := unix.Mkfifo(filepath.Join(s.ResultDirectory("fifo"), "result.json"), 0600); err != nil {
		t.Fatal(err)
	}
	inspected := make(chan Status, 1)
	go func() {
		status, _ := s.Inspect("fifo")
		inspected <- status
	}()
	select {
	case status := <-inspected:
		if status.State != StateEnded || status.Result != nil {
			t.Fatalf("%+v", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the inspection waits for the writer of a FIFO")
	}
}

func TestStoreOfAnotherFormatIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "attempts")
	for range 2 {
		if _, err := Open(root); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "1\n" {
		t.Fatalf("%q %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(root, "version"), []byte("2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err == nil || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), `"2"`) || !strings.Contains(err.Error(), "version 1") {
		t.Fatalf("a store of version 2 is opened: %v", err)
	}
	// A directory with content and no version file.
	older := t.TempDir()
	if err := os.Mkdir(filepath.Join(older, "tombstones"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(older); err == nil || !strings.Contains(err.Error(), older) || !strings.Contains(err.Error(), "no version file") {
		t.Fatalf("a store without a version file is opened: %v", err)
	}
	if _, err := os.Stat(filepath.Join(older, "records")); !os.IsNotExist(err) {
		t.Fatal("the refused store was changed: ", err)
	}
	// An empty directory is a new store.
	if _, err := Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestNewStoreAfterAnInterruptedOpeningAndWithOpenersAtOnce(t *testing.T) {
	// An opener stopped before it renamed its temporary version file.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".version-123"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err != nil {
		t.Fatal("a store with a temporary version file alone is refused: ", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".version-123")); !os.IsNotExist(err) {
		t.Fatal("the temporary version file stays: ", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "1\n" {
		t.Fatalf("%q %v", b, err)
	}
	// An opener stopped after it linked its temporary version file.
	if err := os.Link(filepath.Join(root, "version"), filepath.Join(root, ".version-456")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".version-456")); !os.IsNotExist(err) {
		t.Fatal("the temporary version file stays beside the version file: ", err)
	}
	// Content beside it is still content.
	older := t.TempDir()
	for _, file := range []string{".version-123", "lock"} {
		if err := os.WriteFile(filepath.Join(older, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(older); err == nil || !strings.Contains(err.Error(), "no version file") {
		t.Fatalf("a store with content and without a version file is opened: %v", err)
	}
	// Openers of one new directory at once all open it, also beside the
	// temporary version file of an opener that died. None of them leaves a
	// temporary version file.
	for round := range 50 {
		root := filepath.Join(t.TempDir(), "attempts")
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
				_, err := Open(root)
				errs <- err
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
		if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "1\n" {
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
	root := filepath.Join(t.TempDir(), "attempts")
	wait, end := takeTurns(t)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			wait(i)
			_, errs[i] = Open(root)
			end()
		})
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("the openers: %v, %v", errs[0], errs[1])
	}
	if b, err := os.ReadFile(filepath.Join(root, "version")); err != nil || string(b) != "1\n" {
		t.Fatalf("%q %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".version-*")); len(left) != 0 {
		t.Fatalf("temporary version files stay: %v", left)
	}
}

func TestFullBuildAllowsCriticalPath(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"--wfail"}, {"--iofail", "-q"}} {
		if !buildcontext.FullBuild(args) {
			t.Errorf("%q is a full build", args)
		}
		v := spec("r-a1")
		v.LakeArguments, v.CriticalPath = args, true
		if err := v.Validate(); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, args := range [][]string{{"Pilot"}, {"--no-build"}, {"--wfail", "Pilot.Basic"}} {
		if buildcontext.FullBuild(args) {
			t.Errorf("%q is not a full build", args)
		}
	}
}
