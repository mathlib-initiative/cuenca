package hostservice

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// attemptHost is a host that takes attempts, with one source object.
func attemptHost(t *testing.T) (*Client, *workspace.Local, *attempt.Store, attempt.Spec) {
	t.Helper()
	client, workspaces, _, store, spec := attemptService(t)
	return client, workspaces, store, spec
}

// attemptService is attemptHost with the service itself.
func attemptService(t *testing.T) (*Client, *workspace.Local, *Service, *attempt.Store, attempt.Spec) {
	t.Helper()
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	client, workspaces, service := host(t, tc, environment)
	store, err := attempt.Open(filepath.Join(service.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	service.Attempts, service.Peers = store, map[string]bool{"m2": true}
	source := filepath.Join(t.TempDir(), "source.tar")
	write(t, source, "frozen sources", 0600)
	sum := sha256.Sum256([]byte("frozen sources"))
	digest := hex.EncodeToString(sum[:])
	if held, err := client.HasSource(t.Context(), digest); err != nil || held {
		t.Fatal(held, err)
	}
	if err := client.Upload(t.Context(), digest, source); err != nil {
		t.Fatal(err)
	}
	if held, err := client.HasSource(t.Context(), digest); err != nil || !held {
		t.Fatal(held, err)
	}
	return client, workspaces, service, store, attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: "git-recipe-v2", SourceSHA256: digest, CacheKey: environment,
		LakeArguments: []string{"Main"}, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
}

func code(err error) int {
	if status, ok := errors.AsType[*StatusError](err); ok {
		return status.Code
	}
	return 0
}

func TestAttemptFromItsStartToItsRelease(t *testing.T) {
	client, workspaces, store, spec := attemptHost(t)
	ctx := t.Context()
	status, err := client.StartAttempt(ctx, spec)
	if err != nil || status.State != attempt.StateStarting {
		t.Fatal(status, err)
	}
	// The answer was lost; the caller sends the start again.
	if again, err := client.StartAttempt(ctx, spec); err != nil || !again.Accepted.Equal(status.Accepted) {
		t.Fatal(again, err)
	}
	other := spec
	other.LakeArguments = []string{"Other"}
	if _, err := client.StartAttempt(ctx, other); code(err) != http.StatusConflict {
		t.Fatal(err)
	}
	second := spec
	second.Name = "r-a2"
	if _, err := client.StartAttempt(ctx, second); code(err) != http.StatusTooManyRequests {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(store.StartDirectory(), "r-a1")); err != nil {
		t.Fatal("the host has no start file: ", err)
	}

	// The host's unit starts the build's process.
	run, err := store.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	// The build holds a workspace, and a worker host's workspace of the
	// same build is on this machine in this test.
	prepared := []workspace.Spec{}
	for _, participant := range []string{workspace.HeadParticipant, workspace.WorkerParticipant(2)} {
		info, err := client.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		workspaceSpec := workspace.Spec{Version: workspace.Version, AttemptID: run.Record.Spec.Name, ParticipantID: participant, CacheKey: environment,
			ToolchainRoot: filepath.Join(info.Toolchains["test/lean:v1"].Directory, "default"), Source: workspace.Source{Format: "git-recipe-v2", Location: "none", SHA256: spec.SourceSHA256}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		}
		if _, err := workspaces.Prepare(ctx, workspaceSpec); err != nil {
			t.Fatal(err)
		}
		prepared = append(prepared, workspaceSpec)
	}
	machine, err := client.Status(ctx)
	if err != nil || len(machine.Attempts) != 1 || machine.Attempts[0].State != attempt.StateRunning || machine.MaxRunningAttempts != 1 {
		t.Fatalf("%+v %v", machine, err)
	}
	if _, err := client.ReleaseAttempt(ctx, "r-a1", false); code(err) != http.StatusConflict {
		t.Fatal("release of a running attempt: ", err)
	}
	if status, err := client.CancelAttempt(ctx, "r-a1"); err != nil || status.State != attempt.StateRunning {
		t.Fatal(status, err)
	}
	if _, err := os.Stat(store.CancelFile("r-a1")); err != nil {
		t.Fatal("the build finds no cancellation: ", err)
	}
	var log bytes.Buffer
	if err := client.AttemptLog(ctx, "r-a1", &log); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("log before the build wrote one: ", err)
	}
	write(t, filepath.Join(store.ResultDirectory("r-a1"), "result.json"), `{"attempt_id":"r-a1","state":"cancelled"}`, 0600)
	write(t, store.LogFile("r-a1"), "build line\n", 0600)
	write(t, filepath.Join(store.ResultDirectory("r-a1"), "worker-1.log"), "run done\n", 0600)
	if err := client.AttemptRuntimeLogs(ctx, "r-a1", io.Discard); code(err) != http.StatusConflict {
		t.Fatal("runtime logs of a running attempt: ", err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}

	status, err = client.Attempt(ctx, "r-a1")
	if err != nil || status.State != attempt.StateEnded || !strings.Contains(string(status.Result), "cancelled") {
		t.Fatal(status, err)
	}
	if err := client.AttemptLog(ctx, "r-a1", &log); err != nil || log.String() != "build line\n" {
		t.Fatal(log.String(), err)
	}
	var runtimeLogs bytes.Buffer
	if err := client.AttemptRuntimeLogs(ctx, "r-a1", &runtimeLogs); err != nil {
		t.Fatal(err)
	}
	if h, err := tar.NewReader(&runtimeLogs).Next(); err != nil || h.Name != "worker-1.log" {
		t.Fatal(h, err)
	}
	if machine, err := client.Status(ctx); err != nil || len(machine.Attempts) != 0 {
		t.Fatalf("%+v %v", machine, err)
	}
	if _, err := client.ReleaseAttempt(ctx, "r-a1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Attempt(ctx, "r-a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, workspaceSpec := range prepared {
		if record, err := workspaces.Inspect(ctx, workspaceSpec.Handle()); err != nil || record.State != "released" {
			t.Fatalf("workspace of %s after the release: %+v %v", workspaceSpec.ParticipantID, record, err)
		}
	}
	// A release can be sent again, also to a machine that never held the attempt.
	if _, err := client.ReleaseAttempt(ctx, "r-a1", true); err != nil {
		t.Fatal(err)
	}
}

func TestHostRefusesAnAttemptItCannotRun(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	ctx := t.Context()
	for name, c := range map[string]struct {
		change func(*attempt.Spec)
		code   int
	}{
		"another environment":   {func(s *attempt.Spec) { s.CacheKey = strings.Repeat("b", 64) }, http.StatusConflict},
		"another source format": {func(s *attempt.Spec) { s.SourceFormat = "unsupported-format-v0" }, http.StatusConflict},
		"no source object":      {func(s *attempt.Spec) { s.SourceSHA256 = strings.Repeat("d", 64) }, http.StatusConflict},
		"unknown worker host":   {func(s *attempt.Spec) { s.Workers = []string{"m9"} }, http.StatusConflict},
		"invalid":               {func(s *attempt.Spec) { s.DeadlineSeconds = 0 }, http.StatusBadRequest},
		"version":               {func(s *attempt.Spec) { s.Version = 0 }, http.StatusBadRequest},
	} {
		v := spec
		c.change(&v)
		if _, err := client.StartAttempt(ctx, v); code(err) != c.code {
			t.Errorf("%s: %v", name, err)
		}
	}
	if active, err := store.Active(); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
	known := spec
	known.Workers = []string{"m2"}
	if _, err := client.StartAttempt(ctx, known); err != nil {
		t.Fatal(err)
	}
}

func TestHostShortOfFreeSpaceTakesNoAttempt(t *testing.T) {
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	client, _, service := host(t, tc, environment)
	store, err := attempt.Open(filepath.Join(service.State, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	free := uint64(10 << 30)
	service.Attempts, service.MinFreeBytes = store, 20<<30
	service.Space = func(string) (uint64, uint64, error) { return free, 100 << 30, nil }
	source := filepath.Join(t.TempDir(), "source.tar")
	write(t, source, "frozen sources", 0600)
	sum := sha256.Sum256([]byte("frozen sources"))
	digest := hex.EncodeToString(sum[:])
	if err := client.Upload(t.Context(), digest, source); err != nil {
		t.Fatal(err)
	}
	spec := attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: "git-recipe-v2", SourceSHA256: digest, CacheKey: environment,
		LakeArguments: []string{"Main"}, DeadlineSeconds: 600, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if machine, err := client.Status(t.Context()); err != nil || machine.FreeBytes != free || machine.MinFreeBytes != 20<<30 {
		t.Fatalf("%+v %v", machine, err)
	}
	if _, err := client.StartAttempt(t.Context(), spec); code(err) != http.StatusConflict || !strings.Contains(err.Error(), "short of free space") {
		t.Fatal(err)
	}
	if active, err := store.Active(); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
	free = 30 << 30
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
}

func TestSecondSendOfAnAcceptedAttemptIsNotCheckedAgainstTheMachineAgain(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	ctx := t.Context()
	if _, err := client.StartAttempt(ctx, spec); err != nil {
		t.Fatal(err)
	}
	// The answer was lost. Before the second send the machine changes: the
	// source object goes. The attempt is here and may run; a refusal would
	// make the caller place it a second time elsewhere.
	sources := filepath.Join(filepath.Dir(filepath.Dir(store.StartDirectory())), "sources")
	if err := os.Remove(filepath.Join(sources, spec.SourceSHA256)); err != nil {
		t.Fatal(err)
	}
	if status, err := client.StartAttempt(ctx, spec); err != nil || status.State != attempt.StateStarting {
		t.Fatal(status, err)
	}
	// A new attempt with that source is refused.
	other := spec
	other.Name = "r-a2"
	if _, err := client.StartAttempt(ctx, other); code(err) != http.StatusConflict {
		t.Fatal(err)
	}
}

func TestFaultOfTheHostIsNoRefusalOfTheAttempt(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	// The store cannot write: its directory of records is gone.
	if err := os.RemoveAll(filepath.Join(filepath.Dir(store.StartDirectory()), "records")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartAttempt(t.Context(), spec); code(err) != http.StatusInternalServerError {
		t.Fatal(err)
	}
}

func TestHostWithoutAttemptsAnswersNotFound(t *testing.T) {
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\necho test-runtime\n", 0700)
	}
	client, _, _ := host(t, tc, environment)
	if _, err := client.Attempt(t.Context(), "r-a1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if status, err := client.Status(t.Context()); err != nil || status.MaxRunningAttempts != 0 || status.Attempts == nil {
		t.Fatalf("%+v %v", status, err)
	}
	// It still releases what a build left here as a worker host.
	if _, err := client.ReleaseAttempt(t.Context(), "r-a1", false); err != nil {
		t.Fatal(err)
	}
}

func TestResultFilesThatTheBuildShapesAreServedWithinTheirLimits(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	ctx := t.Context()
	if _, err := client.StartAttempt(ctx, spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, outside, "a file of the host\n", 0600)
	result := filepath.Join(store.ResultDirectory("r-a1"), "result.json")
	// A result at the limit reaches the caller whole, although the answer
	// writes each '<' as six bytes.
	near := `{"attempt_id":"r-a1","state":"failed","error":"` + strings.Repeat("<", attempt.MaxResultBytes-100) + `"}`
	write(t, result, near, 0600)
	if err := os.Symlink(outside, store.LogFile("r-a1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.ResultDirectory("r-a1"), "worker-1.log")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(store.ResultDirectory("r-a1"), "stub.log"), "job complete\n", 0600)
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if status, err := client.Attempt(ctx, "r-a1"); err != nil || len(status.Result) < attempt.MaxResultBytes-100 {
		t.Fatalf("a result within the limit: %d bytes, %v", len(status.Result), err)
	}
	// A link in the place of the build log is no build log.
	var log bytes.Buffer
	if err := client.AttemptLog(ctx, "r-a1", &log); !errors.Is(err, os.ErrNotExist) || log.Len() != 0 {
		t.Fatalf("the build log is a link: %q %v", log.String(), err)
	}
	// A link in the place of a runtime log is left out.
	var runtimeLogs bytes.Buffer
	if err := client.AttemptRuntimeLogs(ctx, "r-a1", &runtimeLogs); err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(&runtimeLogs); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil || h.Name != "stub.log" {
			t.Fatal(h, err)
		}
	}
	// A result above the limit, and a result that is a link, are no result.
	write(t, result, near+strings.Repeat(" ", 200), 0600)
	if status, err := client.Attempt(ctx, "r-a1"); err != nil || status.State != attempt.StateEnded || status.Result != nil {
		t.Fatalf("a result above the limit: %d bytes, %v", len(status.Result), err)
	}
	if err := os.Remove(result); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, result); err != nil {
		t.Fatal(err)
	}
	if status, err := client.Attempt(ctx, "r-a1"); err != nil || status.Result != nil {
		t.Fatalf("a result that is a link: %s %v", status.Result, err)
	}
	// A record that is a link is not read. No process holds the attempt,
	// so it is over, and its release removes it.
	second := spec
	second.Name = "r-a2"
	if _, err := client.StartAttempt(ctx, second); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(filepath.Dir(store.ResultDirectory("r-a2")), "record.json")
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	write(t, outside, string(b), 0600)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, record); err != nil {
		t.Fatal(err)
	}
	if status, err := client.Attempt(ctx, "r-a2"); err != nil || status.State != attempt.StateEnded || !status.Accepted.IsZero() {
		t.Fatalf("a record that is a link: %+v %v", status, err)
	}
	if machine, err := client.Status(ctx); err != nil || len(machine.Attempts) != 0 {
		t.Fatalf("%+v %v", machine, err)
	}
	if _, err := client.ReleaseAttempt(ctx, "r-a2", false); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Attempt(ctx, "r-a2"); err == nil {
		t.Fatal("a released attempt is still known")
	}
}

func TestReleaseOfAWorkspaceDeletesTheLogOfItsWorker(t *testing.T) {
	client, workspaces, store, spec := attemptHost(t)
	ctx := t.Context()
	info, err := client.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Two ended workers of the build s-a1 on this machine.
	execution := filepath.Join(filepath.Dir(filepath.Dir(store.StartDirectory())), "execution")
	var handles []string
	for _, participant := range []string{workspace.WorkerParticipant(1), workspace.WorkerParticipant(2)} {
		workspaceSpec := workspace.Spec{Version: workspace.Version, AttemptID: "s-a1", ParticipantID: participant, CacheKey: environment,
			ToolchainRoot: filepath.Join(info.Toolchains["test/lean:v1"].Directory, "default"), Source: workspace.Source{Format: "git-recipe-v2", Location: "none", SHA256: spec.SourceSHA256}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
		}
		record, err := workspaces.Prepare(ctx, workspaceSpec)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(execution, record.Handle, "process.json"), `{"spec":{"handle":"`+record.Handle+`","coordinator":"127.0.0.1:1","slots":1},"state":"stopped"}`, 0600)
		write(t, filepath.Join(execution, record.Handle, "worker.log"), "worker line\n", 0600)
		handles = append(handles, record.Handle)
	}
	var log bytes.Buffer
	if err := client.Log(ctx, handles[0], &log); err != nil || log.String() != "worker line\n" {
		t.Fatalf("%q %v", log.String(), err)
	}
	// The build's own release of the first workspace, and the release of
	// the attempt for the rest.
	if _, err := client.Release(ctx, handles[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ReleaseAttempt(ctx, "s-a1", false); err != nil {
		t.Fatal(err)
	}
	for _, handle := range handles {
		if err := client.Log(ctx, handle, io.Discard); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the log of a released worker: %v", err)
		}
		if status, err := client.Stop(ctx, handle); err != nil || status.State != "stopped" {
			t.Fatalf("the record of a released worker: %+v %v", status, err)
		}
	}
}

func TestBoundedAttemptLogPreservesRawEndpointAndRejectsLinks(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := client.AttemptLogView(t.Context(), spec.Name, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing view: %v", err)
	}
	path := store.LogFile(spec.Name)
	write(t, path, "unchanged small log\n", 0600)
	for _, read := range []func(context.Context, string, io.Writer) error{client.AttemptLog, client.AttemptLogView} {
		var body bytes.Buffer
		if err := read(t.Context(), spec.Name, &body); err != nil || body.String() != "unchanged small log\n" {
			t.Fatalf("small log: %q %v", body.String(), err)
		}
	}
	raw, err := client.stream(t.Context(), "GET", "/v1/attempts/"+spec.Name+"/log?view=unknown", nil)
	if raw != nil {
		raw.Body.Close()
	}
	if code(err) != http.StatusBadRequest {
		t.Fatalf("unknown view accepted: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, outside, "do not read", 0600)
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if err := client.AttemptLogView(t.Context(), spec.Name, io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("link exposed: %v", err)
	}
}

func TestAttemptLogEndpointsIncludeRotatedTail(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	path := store.LogFile(spec.Name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	w, err := diaglog.Open(path, diaglog.Limits{Prefix: 64, Tail: 64})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(w, "first diagnostic\n"+strings.Repeat("x", 2048)+"last diagnostic\n")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	for _, read := range []func(context.Context, string, io.Writer) error{client.AttemptLog, client.AttemptLogView} {
		var b bytes.Buffer
		if err := read(t.Context(), spec.Name, &b); err != nil || !strings.HasPrefix(b.String(), "first diagnostic\n") || !strings.Contains(b.String(), "omitted") || !strings.HasSuffix(b.String(), "last diagnostic\n") {
			t.Fatalf("retained log: %q %v", b.String(), err)
		}
	}
}
