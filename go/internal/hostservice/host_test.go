package hostservice

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

const environment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// host starts a service with a local workspace manager.
func host(t *testing.T, tc, cacheKey string) (*Client, *workspace.Local, *Service) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	frontendtest.Install(t, tc)
	materialize := func(ctx context.Context, r workspace.Spec, destination string) (buildcontext.Description, error) {
		toolchain, err := buildcontext.InspectToolchain(r.ToolchainRoot)
		write(t, filepath.Join(destination, "workspace/Main.lean"), "def a := 1", 0600)
		write(t, filepath.Join(destination, "packages.json"), `{"version":"1.2.0","packages":[]}`, 0600)
		if e := os.MkdirAll(filepath.Join(destination, "workspace/.lake"), 0700); e != nil {
			return buildcontext.Description{}, e
		}
		return buildcontext.Description{Workspace: "workspace", LakeDir: "workspace/.lake", PackagesFile: "packages.json", ToolchainRoot: r.ToolchainRoot, Toolchain: toolchain,
			DependencySourcesSHA256: strings.Repeat("d", 64), RootConfigSHA256: strings.Repeat("c", 64)}, err
	}
	workspaces, err := workspace.NewLocal(filepath.Join(root, "workspaces"), materialize)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := hostexec.New(filepath.Join(root, "execution"), "/unused/worker", "127.0.0.1", workspaces, time.Minute, hostexec.Limits{Workers: 3, Slots: 12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	service := &Service{MaintenanceLock: filepath.Join(root, "maintenance.lock"), Workspaces: workspaces, State: root, Execution: manager,
		Sources: filepath.Join(root, "sources"), Info: Info{SourceFormat: "git-recipe-v2", Toolchains: buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: cacheKey,
			SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

			Directory: filepath.Dir(tc)}},
		}}
	client := serveTLS(t, service).clients[asController]
	// The tests that call the handler directly name the role in a header.
	service.Role = testRole
	return client, workspaces, service
}

func TestWorkspaceRepliesOmitLocalRootConfig(t *testing.T) {
	client, local, service, _, spec := attemptService(t)
	ctx := t.Context()
	tc := service.Info.Toolchains["test/lean:v1"]
	head := workspace.Spec{
		Version: workspace.Version, AttemptID: spec.Name, ParticipantID: workspace.HeadParticipant,
		TemplateProject: "demo", CacheKey: tc.CacheKey, ToolchainRoot: filepath.Join(tc.Directory, "default"), ToolchainSHA256: tc.SHA256,
		Source: workspace.Source{Format: service.Info.SourceFormat, Location: "sha256:" + spec.SourceSHA256, SHA256: spec.SourceSHA256},
	}
	check := func(record workspace.Record, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if key := record.TemplateKey; key == nil || key.DependencySourcesSHA256 == "" || key.RootConfigSHA256 != "" {
			t.Fatalf("unexpected template key in %s reply", record.State)
		}
	}
	prepared, err := client.Prepare(ctx, head)
	check(prepared.Record, err)
	if prepared.Description.RootConfigSHA256 != "" {
		t.Fatal("prepare exposed the local root configuration in the description")
	}
	if err := local.Retain(ctx, head.Handle()); err != nil {
		t.Fatal(err)
	}
	check(client.Inspect(ctx, head.Handle()))
	stored, err := local.Inspect(ctx, head.Handle())
	if err != nil || stored.TemplateKey == nil || stored.TemplateKey.RootConfigSHA256 == "" {
		t.Fatalf("missing local template identity after inspect: %v", err)
	}
	check(client.Release(ctx, head.Handle()))
}
