package hostservice

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// A release with a seal answers the outcome of the seal, and the machine's
// status lists the template and the unallocated space. Without subvolumes
// the answer is the reason, and the release is as always.
func TestReleaseWithASealAnswersItsOutcome(t *testing.T) {
	client, workspaces, _, store, spec := attemptService(t)
	ctx := t.Context()
	subvolumes := btrfs.Supported(workspaces.StateDirectory())
	// The test filesystem is small; the space floors are for a real head.
	workspaces.SetTemplateLimits(workspace.TemplateLimits{PerKey: 2, PerScope: 6})
	t.Cleanup(func() {
		// The test directory cannot delete a read-only snapshot file by file.
		sealed, _ := filepath.Glob(filepath.Join(workspaces.StateDirectory(), "templates", "*", "data"))
		for _, snapshot := range sealed {
			if err := btrfs.Destroy(snapshot); err != nil {
				t.Error(err)
			}
		}
	})
	spec.Publish, spec.Project, spec.LakeArguments = true, "demo", []string{}
	if _, err := client.StartAttempt(ctx, spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	head := workspace.Spec{Version: workspace.Version, AttemptID: spec.Name, ParticipantID: workspace.HeadParticipant, CacheKey: environment,
		ToolchainRoot: filepath.Join(info.Toolchains["test/lean:v1"].Directory, "default"), Source: workspace.Source{Format: "git-recipe-v2", Location: "none", SHA256: spec.SourceSHA256}, TemplateProject: "demo", ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if _, err := workspaces.Prepare(ctx, head); err != nil {
		t.Fatal(err)
	}
	// The build ends as a publishing build that succeeded and kept its head.
	if err := workspaces.Retain(ctx, head.Handle()); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(store.ResultDirectory(spec.Name), "result.json"), `{"attempt_id":"r-a1","state":"succeeded","build_exit_code":0,"head_retained":true}`, 0600)
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if status, err := client.Status(ctx); err != nil || status.Templates == nil || len(status.Templates) != 0 || (status.UnallocatedBytes != nil) != subvolumes {
		t.Fatalf("status before the seal: %+v %v", status, err)
	}
	outcome, err := client.ReleaseAttempt(ctx, spec.Name, true)
	if err != nil {
		t.Fatal(err)
	}
	if record, err := workspaces.Inspect(ctx, head.Handle()); err != nil || record.State != "released" {
		t.Fatalf("head after the release: %+v %v", record, err)
	}
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !subvolumes {
		if outcome.Template != nil || outcome.Reason == "" || len(status.Templates) != 0 {
			t.Fatalf("outcome without subvolumes: %+v, templates %+v", outcome, status.Templates)
		}
		return
	}
	sealed := outcome.Template
	if sealed == nil || outcome.Reason != "" || sealed.ID != spec.Name || sealed.Key.Scope != workspace.TrustedScope || sealed.Key.Project != "demo" || sealed.SealedAt.IsZero() {
		t.Fatalf("outcome: %+v", outcome)
	}
	if len(status.Templates) != 1 || status.Templates[0] != *sealed || *status.UnallocatedBytes == 0 {
		t.Fatalf("status after the seal: %+v", status)
	}
	// The answer was lost; the release is sent again and names the same
	// template, although the host has forgotten the attempt.
	again, err := client.ReleaseAttempt(ctx, spec.Name, true)
	if err != nil || again.Template == nil || *again.Template != *sealed {
		t.Fatalf("a repeated release: %+v %v", again, err)
	}
}

// The host decides from its own record of an ended attempt whether the head
// can be a template, and in which scope. Only a publishing attempt that
// succeeded, without --no-build and without a Lake option that changes the
// configuration or the traces, gives a trusted template; it may name
// targets. A session attempt gives a template in its session's scope, also
// after failed jobs. The caller's question alone seals nothing.
func TestSealScopeFollowsTheHostsRecordOfTheAttempt(t *testing.T) {
	client, _, service, store, spec := attemptService(t)
	succeeded := `{"state":"succeeded","build_exit_code":0}`
	failed := `{"state":"failed","failure":"build","build_exit_code":1,"head_retained":true}`
	spec.LakeArguments = []string{"--wfail"}
	session := func(s *attempt.Spec) { s.Session, s.Project = "session-1", "demo" }
	for name, c := range map[string]struct {
		change func(*attempt.Spec)
		result string
		refuse string
		scope  string
	}{
		"publishing-build":   {func(s *attempt.Spec) { s.Publish = true }, succeeded, "", workspace.TrustedScope},
		"patch-build":        {func(s *attempt.Spec) {}, succeeded, "does not publish", ""},
		"named-target":       {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"--wfail", "Main"} }, succeeded, "", workspace.TrustedScope},
		"no-build":           {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"--no-build"} }, succeeded, "--no-build", ""},
		"named-no-build":     {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"Main", "--no-build"} }, succeeded, "--no-build", ""},
		"config-option":      {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"-Kenv=dev", "Main"} }, succeeded, "configuration", ""},
		"config-file":        {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"--file", "other.lean"} }, succeeded, "configuration", ""},
		"config-file-equals": {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"--file=other.lean"} }, succeeded, "configuration", ""},
		"short-cluster":      {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"-vR"} }, succeeded, "configuration", ""},
		"old-traces":         {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"--old"} }, succeeded, "configuration", ""},
		"named-failed":       {func(s *attempt.Spec) { s.Publish, s.LakeArguments = true, []string{"Main"} }, failed, "did not succeed", ""},
		"named-clean": {func(s *attempt.Spec) {
			s.Publish, s.CleanProject, s.WorkerCache, s.LakeArguments = true, true, true, []string{"Main"}
		}, succeeded, "clean build", ""},
		"private-retry": {func(s *attempt.Spec) {
			s.Project, s.Publish, s.WorkerCache, s.RetryMapSHA256 = "demo", true, true, strings.Repeat("a", 64)
		}, succeeded, "private retry map", ""},
		"named-patch":          {func(s *attempt.Spec) { s.LakeArguments = []string{"Main"} }, succeeded, "does not publish", ""},
		"session-no-build":     {func(s *attempt.Spec) { session(s); s.LakeArguments = []string{"--no-build"} }, succeeded, "", "session-1"},
		"clean-build":          {func(s *attempt.Spec) { s.Publish, s.CleanProject, s.WorkerCache = true, true, true }, succeeded, "clean build", ""},
		"failed-build":         {func(s *attempt.Spec) { s.Publish = true }, failed, "did not succeed", ""},
		"session-build":        {session, failed, "", "session-1"},
		"session-named-target": {func(s *attempt.Spec) { session(s); s.LakeArguments = []string{"Main"} }, succeeded, "", "session-1"},
		"session-clean-build":  {func(s *attempt.Spec) { session(s); s.CleanProject, s.WorkerCache = true, true }, succeeded, "", "session-1"},
	} {
		v := spec
		v.Name = name + "-a1"
		c.change(&v)
		if _, err := client.StartAttempt(t.Context(), v); err != nil {
			t.Fatal(name, err)
		}
		run, err := store.Begin(v.Name)
		if err != nil {
			t.Fatal(name, err)
		}
		write(t, filepath.Join(store.ResultDirectory(v.Name), "result.json"), strings.Replace(c.result, "{", `{"attempt_id":"`+v.Name+`",`, 1), 0600)
		if err := run.End(); err != nil {
			t.Fatal(name, err)
		}
		scope, err := service.sealScope(v.Name)
		switch {
		case c.refuse == "" && (err != nil || scope != c.scope):
			t.Errorf("%s: scope %q, %v", name, scope, err)
		case c.refuse != "" && (err == nil || !strings.Contains(err.Error(), c.refuse)):
			t.Errorf("%s: %v, want a refusal with %q", name, err, c.refuse)
		}
	}
	if _, err := service.sealScope("unknown-a1"); err == nil {
		t.Error("a seal scope for an attempt that the host does not know")
	}
}

// A head sealed in the scope of a session stays after the release: it is
// the session's live workspace. The session's deletion removes the
// template and the live workspace.
func TestSessionReleaseKeepsTheLiveHead(t *testing.T) {
	client, workspaces, _, store, spec := attemptService(t)
	ctx := t.Context()
	subvolumes := btrfs.Supported(workspaces.StateDirectory())
	workspaces.SetTemplateLimits(workspace.TemplateLimits{PerKey: 2, PerScope: 6})
	spec.Session, spec.Project, spec.LakeArguments = "session-1", "demo", []string{}
	if _, err := client.StartAttempt(ctx, spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	info, err := client.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	head := workspace.Spec{Version: workspace.Version, AttemptID: spec.Name, ParticipantID: workspace.HeadParticipant, CacheKey: environment,
		ToolchainRoot: filepath.Join(info.Toolchains["test/lean:v1"].Directory, "default"), Source: workspace.Source{Format: "git-recipe-v2", Location: "none", SHA256: spec.SourceSHA256},
		TemplateProject: "demo", TemplateScopes: []string{"session-1", workspace.TrustedScope}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if _, err := workspaces.Prepare(ctx, head); err != nil {
		t.Fatal(err)
	}
	// The build failed in Lake and kept its head.
	if err := workspaces.Retain(ctx, head.Handle()); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(store.ResultDirectory(spec.Name), "result.json"), `{"attempt_id":"r-a1","state":"failed","failure":"build","build_exit_code":1,"head_retained":true}`, 0600)
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	outcome, err := client.ReleaseAttempt(ctx, spec.Name, true)
	if err != nil {
		t.Fatal(err)
	}
	record, err := workspaces.Inspect(ctx, head.Handle())
	if err != nil {
		t.Fatal(err)
	}
	if !subvolumes {
		if outcome.Template != nil || record.State != "released" {
			t.Fatalf("without subvolumes: outcome %+v, head %s", outcome, record.State)
		}
		return
	}
	if outcome.Template == nil || outcome.Template.Key.Scope != "session-1" || record.State != "ready" || !record.Retained {
		t.Fatalf("session release: outcome %+v, head %+v", outcome, record)
	}
	if err := client.DeleteSession(ctx, "session-1"); err != nil {
		t.Fatal(err)
	}
	if record, err := workspaces.Inspect(ctx, head.Handle()); err != nil || record.State != "released" {
		t.Fatalf("head after the session's deletion: %+v %v", record, err)
	}
	if listed, err := workspaces.Templates(); err != nil || len(listed) != 0 {
		t.Fatalf("templates after the session's deletion: %+v %v", listed, err)
	}
}
