package preparation

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

const (
	rootURL   = "https://example.invalid/owner/root.git"
	toolchain = "test/lean:v1"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func put(t *testing.T, name, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	t                       *testing.T
	base, repo, mirrors, tc string
	sources, work, stateDir string
	commits                 []string
	store                   *Store
	clock                   time.Time
}

// newFixture commits two versions of a root project (the second changes a
// file), seeds the capture mirror of its HTTPS URL and opens a store.
func newFixture(t *testing.T, maxActive int) *fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, base: base, repo: filepath.Join(base, "repo"), mirrors: filepath.Join(base, "capture-mirrors"), tc: filepath.Join(base, "toolchain"),
		sources: filepath.Join(base, "sources"), work: filepath.Join(base, "work"), stateDir: filepath.Join(base, "preparations"), clock: time.Unix(1_800_000_000, 0)}
	for _, tool := range []string{"lean", "lake"} {
		put(t, filepath.Join(f.tc, "bin", tool), "#!/bin/sh\necho 'test toolchain 1'\n", 0755)
	}
	put(t, filepath.Join(f.repo, "lakefile.toml"), "name = \"root\"\n", 0644)
	put(t, filepath.Join(f.repo, "lean-toolchain"), toolchain+"\n", 0644)
	put(t, filepath.Join(f.repo, "lake-manifest.json"), `{"version":"1.1.0","packagesDir":".lake/packages","packages":[]}`, 0644)
	put(t, filepath.Join(f.repo, "Main.lean"), "def x := 1\n", 0644)
	run(t, f.repo, "init", "-q")
	run(t, f.repo, "add", ".")
	run(t, f.repo, "commit", "-qm", "one")
	f.commits = append(f.commits, run(t, f.repo, "rev-parse", "HEAD"))
	put(t, filepath.Join(f.repo, "Main.lean"), "def x := 2\n", 0644)
	run(t, f.repo, "commit", "-qam", "two")
	f.commits = append(f.commits, run(t, f.repo, "rev-parse", "HEAD"))
	key := sha256.Sum256([]byte(rootURL))
	mirror := filepath.Join(f.mirrors, hex.EncodeToString(key[:]))
	if err := os.MkdirAll(f.mirrors, 0700); err != nil {
		t.Fatal(err)
	}
	run(t, f.mirrors, "init", "--bare", "-q", mirror)
	run(t, mirror, "fetch", "-q", f.repo, "+HEAD:refs/cuenca/latest")
	view := policy.HostView{Version: policy.Version, Projects: map[string]policy.HostProject{
		"root":  {Repository: rootURL},
		"other": {Repository: "https://example.invalid/owner/other.git"},
	}}
	f.store, err = Open(f.stateDir, Config{Sources: f.sources, Projects: view, MaxActive: maxActive})
	if err != nil {
		t.Fatal(err)
	}
	f.store.Now = func() time.Time { return f.clock }
	return f
}

func (f *fixture) spec(name string, commit int) Spec {
	return Spec{Version: Version, Name: name, Project: "root", Commit: f.commits[commit], DeadlineSeconds: 600}
}

func (f *fixture) accept(spec Spec) Status {
	f.t.Helper()
	status, err := f.store.Accept(f.t.Context(), spec)
	if err != nil {
		f.t.Fatal(err)
	}
	return status
}

// sandbox runs the capture of a preparation as the root unit would: the
// launcher resolves the source from its own policy, here the given one.
func (f *fixture) sandbox(name string, source prep.PinnedSource) error {
	f.t.Helper()
	work := filepath.Join(f.work, name)
	if err := os.MkdirAll(work, 0700); err != nil {
		f.t.Fatal(err)
	}
	return Capture(f.t.Context(), Dirs{Control: f.store.ControlDirectory(name), Output: f.store.OutputDirectory(name), Mirrors: f.mirrors, Work: work}, source)
}

func (f *fixture) source(commit int) prep.PinnedSource {
	return prep.PinnedSource{Repository: rootURL, Commit: f.commits[commit]}
}

func (f *fixture) inspect(name string) Status {
	f.t.Helper()
	status, err := f.store.Inspect(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return status
}

func TestPreparationLifecycleAndReuse(t *testing.T) {
	f := newFixture(t, 2)
	spec := f.spec("req-1-p1", 0)
	first := f.accept(spec)
	if first.State != StateStarting || !exists(filepath.Join(f.store.StartDirectory(), spec.Name)) {
		t.Fatalf("accepted %+v without a start file", first)
	}
	// The same content again answers the same preparation; other content conflicts.
	if again := f.accept(spec); again.State != StateStarting || !again.Accepted.Equal(first.Accepted) {
		t.Fatalf("repeat: %+v", again)
	}
	other := spec
	other.Commit = f.commits[1]
	if _, err := f.store.Accept(t.Context(), other); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict: %v", err)
	}
	if err := f.store.Remove(spec.Name); !errors.Is(err, ErrRunning) {
		t.Fatalf("released an active preparation: %v", err)
	}

	if err := f.sandbox(spec.Name, f.source(0)); err != nil {
		t.Fatal(err)
	}
	done := f.inspect(spec.Name)
	r := done.Result
	if done.State != StateEnded || r == nil || r.State != Succeeded || r.Reused || !buildcontext.DigestValid(r.SourceSHA256) {
		t.Fatalf("finished: %+v %+v", done, r)
	}
	data, err := os.ReadFile(filepath.Join(f.sources, r.SourceSHA256))
	if sum := sha256.Sum256(data); err != nil || hex.EncodeToString(sum[:]) != r.SourceSHA256 || int64(len(data)) != r.SourceBytes {
		t.Fatal("the published source differs from its identity", err)
	}
	var log bytes.Buffer
	if err := f.store.Log(spec.Name, &log); err != nil || !strings.Contains(log.String(), "cuenca-capture phase=verify") {
		t.Fatalf("log: %q %v", log.String(), err)
	}
	if again := f.accept(spec); again.State != StateEnded || again.Result.SourceSHA256 != r.SourceSHA256 {
		t.Fatalf("repeat after the end: %+v", again)
	}

	// The same identity under another name reuses the verified source at once.
	reuse := f.accept(f.spec("req-2-p1", 0))
	if reuse.State != StateEnded || !reuse.Result.Reused || reuse.Result.SourceSHA256 != r.SourceSHA256 || exists(filepath.Join(f.store.StartDirectory(), "req-2-p1")) {
		t.Fatalf("reuse: %+v", reuse)
	}

	// Source references last until release; a released name is used up.
	if refs, _ := f.store.Referenced(); !refs[r.SourceSHA256] {
		t.Fatal("an unreleased preparation does not hold its source")
	}
	for _, name := range []string{spec.Name, "req-2-p1"} {
		if err := f.store.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	if refs, _ := f.store.Referenced(); len(refs) != 0 {
		t.Fatalf("released preparations hold %v", refs)
	}
	if _, err := f.store.Accept(t.Context(), spec); !errors.Is(err, ErrUsed) {
		t.Fatalf("a released name was taken again: %v", err)
	}
	if err := f.store.Remove("never-there"); err != nil {
		t.Fatal(err)
	}
}

// rewrite replaces the recipe of a capture output.
func rewrite(t *testing.T, path string, edit func(r map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	var recipe map[string]any
	if err := json.NewDecoder(tr).Decode(&recipe); err != nil {
		t.Fatal(err)
	}
	edit(recipe)
	meta, _ := json.Marshal(recipe)
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	tw.WriteHeader(&tar.Header{Name: "recipe.json", Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(meta))})
	tw.Write(meta)
	tw.Close()
	if err := os.WriteFile(path, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPreparationPublishesOnlyVerifiedSources(t *testing.T) {
	f := newFixture(t, 4)
	for name, c := range map[string]struct {
		capture prep.PinnedSource
		alter   func(out string)
		reason  string
	}{
		// The sandbox prepares another commit than the record names. The
		// commit is not at fault, so the refusal can be retried.
		"other commit": {capture: f.source(1), reason: ReasonInfrastructure},
		// The sandbox drops a committed file from the recipe after capture.
		"omitted file": {capture: f.source(0), reason: ReasonInfrastructure, alter: func(out string) {
			rewrite(t, filepath.Join(out, prep.PinnedArchive), func(r map[string]any) {
				files := r["files"].([]any)
				r["files"] = files[1:]
			})
		}},
		// A link in place of the archive is not read.
		"linked archive": {capture: f.source(0), reason: ReasonInfrastructure, alter: func(out string) {
			archive := filepath.Join(out, prep.PinnedArchive)
			if err := os.Rename(archive, archive+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(archive+".real", archive); err != nil {
				t.Fatal(err)
			}
		}},
		// The commit's lean-toolchain differs from the policy toolchain: the
		// sandbox reports a final source failure.
		"wrong toolchain": {capture: prep.PinnedSource{Repository: rootURL, Commit: f.commits[0], Toolchain: "test/lean:v2"}, reason: ReasonSource},
	} {
		t.Run(name, func(t *testing.T) {
			spec := f.spec(strings.ReplaceAll(name, " ", "-"), 0)
			f.accept(spec)
			if err := f.sandbox(spec.Name, c.capture); err != nil {
				t.Fatal(err)
			}
			if c.alter != nil {
				c.alter(f.store.OutputDirectory(spec.Name))
			}
			status := f.inspect(spec.Name)
			if r := status.Result; r == nil || r.State != Failed || r.Reason != c.reason || r.SourceSHA256 != "" {
				t.Fatalf("published or misclassified: %+v", r)
			} else {
				t.Log(r.Message)
			}
			if entries, _ := os.ReadDir(f.sources); len(entries) != 0 {
				t.Fatalf("a refused capture left source objects %v", entries)
			}
		})
	}
	for name, spec := range map[string]Spec{
		"unknown project":   {Version: Version, Name: "p-a", Project: "absent", Commit: f.commits[0], DeadlineSeconds: 600},
		"short commit":      {Version: Version, Name: "p-c", Project: "root", Commit: f.commits[0][:12], DeadlineSeconds: 600},
		"too long deadline": {Version: Version, Name: "p-d", Project: "root", Commit: f.commits[0], DeadlineSeconds: int(Deadline/time.Second) + 1},
	} {
		if _, err := f.store.Accept(t.Context(), spec); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestPreparationCancellationAndRecovery(t *testing.T) {
	f := newFixture(t, 8)

	// Cancelled before its start: it ends, and a late capture does not run.
	f.accept(f.spec("cancelled", 0))
	if status, err := f.store.Cancel("cancelled"); err != nil || status.Result == nil || status.Result.State != Cancelled {
		t.Fatalf("cancel: %+v %v", status, err)
	}
	if err := f.sandbox("cancelled", f.source(0)); !errors.Is(err, ErrOver) || exists(filepath.Join(f.store.OutputDirectory("cancelled"), "started")) {
		t.Fatalf("a cancelled preparation started: %v", err)
	}

	// A start that never came ends as infrastructure after the start limit.
	f.accept(f.spec("lost-start", 0))
	if status := f.inspect("lost-start"); status.State != StateStarting {
		t.Fatalf("lost start early: %+v", status)
	}
	f.clock = f.clock.Add(DefaultStartLimit + time.Second)
	if r := f.inspect("lost-start").Result; r == nil || r.State != Failed || r.Reason != ReasonInfrastructure {
		t.Fatalf("lost start: %+v", r)
	}

	// A capture that holds the lock runs; past its deadline it is told to
	// stop; a capture that died without a result ends as infrastructure.
	f.accept(f.spec("crashed", 0))
	lock, err := lockFile(filepath.Join(f.store.ControlDirectory("crashed"), "lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mark(filepath.Join(f.store.OutputDirectory("crashed"), "started")); err != nil {
		t.Fatal(err)
	}
	if status := f.inspect("crashed"); status.State != StateRunning {
		t.Fatalf("held: %+v", status)
	}
	f.clock = f.clock.Add(11 * time.Minute)
	if status := f.inspect("crashed"); status.State != StateRunning || !exists(filepath.Join(f.store.ControlDirectory("crashed"), "expired")) {
		t.Fatalf("expired capture: %+v", status)
	}
	lock.Close()
	if r := f.inspect("crashed").Result; r == nil || r.State != Failed || r.Reason != ReasonInfrastructure || !strings.Contains(r.Message, "deadline") {
		t.Fatalf("crashed: %+v", r)
	}

	// A host restart keeps every record and its outcome.
	reopened, err := Open(f.stateDir, f.store.config)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Now = f.store.Now
	for _, name := range []string{"cancelled", "lost-start", "crashed"} {
		if status, err := reopened.Inspect(name); err != nil || status.State != StateEnded {
			t.Fatalf("%s after restart: %+v %v", name, status, err)
		}
	}
	if active, err := reopened.Active(); err != nil || len(active) != 0 {
		t.Fatalf("active after restart: %v %v", active, err)
	}
}

func TestPreparationCapacityAndIdleStore(t *testing.T) {
	f := newFixture(t, 1)
	// A verified capture of commit 0.
	f.accept(f.spec("warm", 0))
	if err := f.sandbox("warm", f.source(0)); err != nil {
		t.Fatal(err)
	}
	warm := f.inspect("warm").Result
	// One place: a second capture waits; a reuse takes no place.
	f.accept(f.spec("busy", 1))
	if _, err := f.store.Accept(t.Context(), Spec{Version: Version, Name: "full", Project: "root", Commit: strings.Repeat("a", 40), DeadlineSeconds: 600}); !errors.Is(err, ErrFull) {
		t.Fatalf("over capacity: %v", err)
	}
	if reuse := f.accept(f.spec("reuse", 0)); !reuse.Result.Reused || reuse.Result.SourceSHA256 != warm.SourceSHA256 {
		t.Fatalf("reuse under a full host: %+v", reuse)
	}
	// The capture mirrors go only while no preparation is active.
	if release, skip := f.store.Idle(); skip != "preparation_running" || release != nil {
		t.Fatalf("idle during a preparation: %q", skip)
	}
	if _, err := f.store.Cancel("busy"); err != nil {
		t.Fatal(err)
	}
	release, skip := f.store.Idle()
	if skip != "" {
		t.Fatalf("not idle after the preparation: %q", skip)
	}
	// The store stays locked until the release: no capture starts.
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.accept(f.spec("later", 1))
	}()
	select {
	case <-done:
		t.Fatal("a preparation started while the store was held")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	<-done

	// A reuse entry whose source object is gone is dropped.
	if err := os.Remove(filepath.Join(f.sources, warm.SourceSHA256)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"warm", "busy", "reuse", "later"} {
		if _, err := f.store.Cancel(name); err != nil {
			t.Fatal(err)
		}
		if err := f.store.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.PruneReuse(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(f.stateDir, "reuse")); err != nil || len(entries) != 0 {
		t.Fatalf("reuse entries of a gone source remain: %v %v", entries, err)
	}
}

// A spec that this host never takes is 400; a spent name is 409.
func TestPreparationRefusalStatuses(t *testing.T) {
	f := newFixture(t, 1)
	server := httptest.NewServer(Handler(f.store))
	defer server.Close()
	put := func(spec Spec) int {
		body, _ := json.Marshal(spec)
		r, _ := http.NewRequest(http.MethodPut, server.URL+"/v1/preparations/"+spec.Name, bytes.NewReader(body))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	long := f.spec("long", 0)
	long.DeadlineSeconds = int(Deadline/time.Second) + 1
	if code := put(long); code != http.StatusBadRequest {
		t.Fatalf("deadline over the host limit: %d", code)
	}
	if code := put(f.spec("named", 0)); code != http.StatusOK {
		t.Fatalf("accept: %d", code)
	}
	if code := put(f.spec("named", 1)); code != http.StatusConflict {
		t.Fatalf("other content for a name: %d", code)
	}
}

// The capture mirror directory is one candidate of the free-space loop,
// whatever its entries are called, and goes whole while no preparation is
// active.
func TestCaptureMirrorsGoWholeWhileIdle(t *testing.T) {
	f := newFixture(t, 1)
	put(t, filepath.Join(f.mirrors, "not-a-mirror", "blob"), strings.Repeat("x", 8192), 0600)
	source := f.store.CaptureMirrors(f.mirrors)
	w := source.Window()
	if len(w.Candidates) != 1 {
		t.Fatalf("%+v", w)
	}
	f.accept(f.spec("busy", 1))
	if _, skip := source.Remove(w.Candidates[0]); skip != "preparation_running" {
		t.Fatal(skip)
	}
	if _, err := f.store.Cancel("busy"); err != nil {
		t.Fatal(err)
	}
	if freed, skip := source.Remove(w.Candidates[0]); skip != "" || freed == 0 {
		t.Fatal(freed, skip)
	}
	if entries, err := os.ReadDir(f.mirrors); err != nil || len(entries) != 0 {
		t.Fatalf("the capture mirrors were not replaced: %v %v", entries, err)
	}
	if w := source.Window(); len(w.Candidates) != 0 {
		t.Fatalf("an empty directory is a candidate: %+v", w)
	}
	// The old tree of an interrupted Remove is a candidate, and its bytes
	// count.
	put(t, filepath.Join(f.mirrors+".old", "not-a-mirror", "blob"), "x", 0600)
	w = source.Window()
	if len(w.Candidates) != 1 {
		t.Fatalf("the old tree is not a candidate: %+v", w)
	}
	if freed, skip := source.Remove(w.Candidates[0]); skip != "" || freed == 0 {
		t.Fatal(freed, skip)
	}
	if _, err := os.Lstat(f.mirrors + ".old"); !os.IsNotExist(err) {
		t.Fatal("the old tree stayed", err)
	}
}
