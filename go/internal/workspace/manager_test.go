package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"golang.org/x/sys/unix"
)

func put(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*Local, Spec) {
	t.Helper()
	base, err := filepath.EvalSymlinks(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	source, tc := filepath.Join(base, "source"), filepath.Join(base, "tc")
	put(t, filepath.Join(source, "lakefile.toml"), "name = \"test\"\n", 0600)
	put(t, filepath.Join(source, "lake-manifest.json"), `{"version":"1.2.0","packages":[]}`, 0600)
	put(t, filepath.Join(source, "Main.lean"), "def edited := 7", 0600)
	for _, name := range []string{"lean", "lake"} {
		put(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	bundle := filepath.Join(base, "source.tar")
	digest, err := prep.CaptureRecipe(t.Context(), source, bundle)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewLocal(filepath.Join(base, "workspaces"), GitRecipe(filepath.Join(base, "git-mirrors")))
	if err != nil {
		t.Fatal(err)
	}
	return p, Spec{Version: Version, AttemptID: "edit-build", ParticipantID: "worker-1", Source: Source{Format: prep.RecipeFormat, Location: bundle, SHA256: digest}, CacheKey: strings.Repeat("a", 64), ToolchainRoot: tc, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
}

func TestLifecycleRetryOwnershipAndTombstone(t *testing.T) {
	p, spec := fixture(t)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	w, err := worker.New(worker.Config{DescriptionFile: r.DescriptionFile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := p.Release(t.Context(), r.Handle); err == nil {
		t.Fatal("released a running worker")
	}
	retry, err := p.Prepare(t.Context(), spec)
	if err != nil || retry.Handle != r.Handle || retry.DescriptionFile != r.DescriptionFile || retry.State != r.State {
		t.Fatalf("retry lost record: %+v %v", retry, err)
	}
	other := spec
	other.CacheKey = strings.Repeat("b", 64)
	if _, err := p.Prepare(t.Context(), other); err == nil {
		t.Fatal("changed runtime accepted")
	}
	w.Close()
	released, err := p.Release(t.Context(), r.Handle)
	if err != nil || released.State != "released" {
		t.Fatalf("release: %+v %v", released, err)
	}
	if _, err := os.Stat(r.DescriptionFile); !os.IsNotExist(err) {
		t.Fatal("workspace remained")
	}
	p, _ = NewLocal(p.root, p.materialize)
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), spec); err == nil {
		t.Fatal("released handle recreated")
	}
}

func TestMutationUnlockDoesNotWaitForUnrelatedForkDescriptor(t *testing.T) {
	path := filepath.Join(tempDir(t), "use.lock")
	lock, err := buildcontext.Lock(path, true, true)
	if err != nil {
		t.Fatal(err)
	}
	// A fork inherits the same open file description before CLOEXEC applies.
	duplicate, err := unix.Dup(int(lock.Fd()))
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	defer unix.Close(duplicate)
	finishMutation(lock)
	reader, err := buildcontext.Lock(path, false, false)
	if err != nil {
		t.Fatal("completed mutation retained by unrelated descriptor", err)
	}
	reader.Close()
}

func TestInterruptedPreparationAndReleaseRecover(t *testing.T) {
	p, spec := fixture(t)
	p.materialize = func(ctx context.Context, r Spec, dest string) (buildcontext.Description, error) {
		put(t, filepath.Join(dest, "partial"), "incomplete", 0600)
		return buildcontext.Description{}, context.Canceled
	}
	if _, err := p.Prepare(t.Context(), spec); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r, err := p.Inspect(t.Context(), spec.Handle())
	if err != nil || r.State != "preparing" {
		t.Fatalf("missing recovery handle: %+v %v", r, err)
	}
	p, _ = NewLocal(p.root, GitRecipe(filepath.Join(filepath.Dir(p.root), "git-mirrors")))
	r, err = p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.DescriptionFile), "partial")); !os.IsNotExist(err) {
		t.Fatal("stale materialization retained")
	}
	dir, _ := p.directory(r.Handle)
	r.State = "releasing"
	if err := save(dir, r); err != nil {
		t.Fatal(err)
	}
	// Release works after the toolchain is removed.
	if err := os.RemoveAll(spec.ToolchainRoot); err != nil {
		t.Fatal(err)
	}
	p, _ = NewLocal(p.root, GitRecipe(filepath.Join(filepath.Dir(p.root), "git-mirrors")))
	r, err = p.Release(t.Context(), r.Handle)
	if err != nil || r.State != "released" {
		t.Fatalf("release recovery: %+v %v", r, err)
	}
}

// A workspace directory of another format is reported, not taken for a
// handle that holds nothing.
func TestWorkspaceOfAnotherFormatIsReported(t *testing.T) {
	p, spec := fixture(t)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := p.directory(r.Handle)
	record := filepath.Join(dir, "record.json")
	b, err := os.ReadFile(record)
	if err != nil || !strings.HasPrefix(string(b), `{"version":2,`) {
		t.Fatalf("record: %s %v", b, err)
	}
	put(t, record, `{"version":1,`+strings.TrimPrefix(string(b), `{"version":2,`), 0600)
	for _, want := range []string{record, "version 1", "reads version 2"} {
		if _, err := p.Release(t.Context(), r.Handle); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("release of a record of version 1; the error lacks %q: %v", want, err)
		}
	}
	// The earlier format kept receipt.json and lease.lock.
	old := spec
	old.AttemptID = "old-build"
	oldDir, _ := p.directory(old.Handle())
	put(t, filepath.Join(oldDir, "receipt.json"), `{"version":1}`, 0600)
	put(t, filepath.Join(oldDir, "lease.lock"), "", 0600)
	put(t, filepath.Join(oldDir, "data/work/Main.lean"), "def a := 1", 0600)
	if _, err := p.Release(t.Context(), old.Handle()); err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "use.lock") {
		t.Fatalf("release of a workspace of an earlier format: %v", err)
	}
	// A handle without a directory, or with an empty one, holds nothing.
	none := spec
	none.AttemptID = "none"
	if _, err := p.Release(t.Context(), none.Handle()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release of a missing handle: %v", err)
	}
	noneDir, _ := p.directory(none.Handle())
	if err := os.Mkdir(noneDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Release(t.Context(), none.Handle()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release of an empty handle directory: %v", err)
	}
}

func TestFlexibleLayoutAndPathValidation(t *testing.T) {
	p, spec := fixture(t)
	p.materialize = func(ctx context.Context, r Spec, dest string) (buildcontext.Description, error) {
		put(t, filepath.Join(dest, "root", "Main.lean"), "root", 0600)
		put(t, filepath.Join(dest, "packages", "opaque-id", "Dep.lean"), "dependency", 0600)
		put(t, filepath.Join(dest, "overrides.json"), `{"version":"1.2.0","packages":[]}`, 0600)
		tc, err := buildcontext.InspectToolchain(r.ToolchainRoot)
		return buildcontext.Description{Workspace: "root", LakeDir: ".", PackagesFile: "overrides.json", ToolchainRoot: r.ToolchainRoot, Toolchain: tc}, err
	}
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	c, useLock, err := buildcontext.Acquire(r.DescriptionFile)
	if err != nil {
		t.Fatal(err)
	}
	useLock.Close()
	if filepath.Base(c.Workspace) != "root" || c.LakeDir != filepath.Dir(c.Workspace) {
		t.Fatal("layout changed")
	}
	if err := os.Rename(c.Workspace, c.Workspace+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(c.Workspace+"-moved", c.Workspace); err != nil {
		t.Fatal(err)
	}
	if _, useLock, err := buildcontext.Acquire(r.DescriptionFile); err == nil {
		useLock.Close()
		t.Fatal("redirected root accepted")
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
}

func TestDescriptionRejectsIncompleteAndChangedToolchain(t *testing.T) {
	p, spec := fixture(t)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(spec.ToolchainRoot, "bin/lean"), "#!/bin/sh\necho changed\n", 0700)
	if _, err := buildcontext.Load(r.DescriptionFile); err == nil {
		t.Fatal("changed toolchain accepted")
	}
	if err := os.Remove(filepath.Join(filepath.Dir(r.DescriptionFile), "workspace/.lake-cuenca-attempt")); err != nil {
		t.Fatal(err)
	}
	if _, err := buildcontext.Load(r.DescriptionFile); err == nil {
		t.Fatal("missing marker accepted")
	}
}

func TestCompilerUseLockSurvivesWorkerExit(t *testing.T) {
	if filename := os.Getenv("CUENCA_TEST_WORKSPACE_FILE"); filename != "" {
		w, err := worker.New(worker.Config{DescriptionFile: filename}, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Run(context.Background(), &pb.RunReq{Manifest: &pb.Manifest{AttemptId: "edit-build", Cmd: "/bin/sh", Args: []string{"-c", "echo ready > ready; while [ ! -f finish ]; do sleep 0.05; done"}}})
		return
	}
	p, spec := fixture(t)
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	c, err := buildcontext.Load(r.DescriptionFile)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCompilerUseLockSurvivesWorkerExit$")
	cmd.Env = append(os.Environ(), "CUENCA_TEST_WORKSPACE_FILE="+r.DescriptionFile)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(c.Workspace, "finish"), nil, 0600); _ = cmd.Process.Kill() })
	until(t, func() bool { _, err := os.Stat(filepath.Join(c.Workspace, "ready")); return err == nil })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, err := p.Release(t.Context(), r.Handle); err == nil {
		t.Fatal("released files beneath surviving compiler")
	}
	put(t, filepath.Join(c.Workspace, "finish"), "done", 0600)
	until(t, func() bool { _, err := p.Release(t.Context(), r.Handle); return err == nil })
}

func until(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}
