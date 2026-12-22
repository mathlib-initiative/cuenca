package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// preparationDelay is longer than the server deadlines of
// preparationDeadlineHost.
const preparationDelay = 600 * time.Millisecond

type delayedPreparation struct {
	workspace.Manager
	prepare func(context.Context, workspace.Spec) (workspace.Record, error)
}

func (m delayedPreparation) Prepare(ctx context.Context, spec workspace.Spec) (workspace.Record, error) {
	return m.prepare(ctx, spec)
}

func preparationDeadlineHost(t *testing.T, native bool) (*Client, *Service, workspace.Spec) {
	t.Helper()
	tc := filepath.Join(t.TempDir(), "tc", "default")
	for _, name := range []string{"lean", "lake"} {
		write(t, filepath.Join(tc, "bin", name), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo test-runtime; exit; fi\nexit 99\n", 0700)
	}
	_, _, service := host(t, tc, environment)
	spec := workspace.Spec{Version: workspace.Version, AttemptID: "slow-prepare", ParticipantID: "worker-1", CacheKey: environment, ToolchainRoot: tc, Source: workspace.Source{Format: "git-recipe-v2", Location: "sha256:" + strings.Repeat("c", 64), SHA256: strings.Repeat("c", 64)}, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}
	if native {
		dir := t.TempDir()
		config := filepath.Join(dir, "config.toml")
		write(t, config, "configuration", 0600)
		sum := sha256.Sum256([]byte("configuration"))
		profile := &buildcontext.CacheProfile{CacheKey: environment, Directory: filepath.Join(dir, "cache"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "private", Scope: "cuenca/test"}
		_, input, err := workspace.FreezeCachePreparation(profile, nil, filepath.Join(dir, "frozen"))
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(input.Location)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(service.Sources, input.SHA256), string(data), 0600)
		input.Location = "sha256:" + input.SHA256
		spec.CachePreparation = &input
	}
	// The real server intentionally has a deadline shorter than Prepare
	// (preparationDelay). A recorder cannot reproduce net/http dropping the
	// delayed response as EOF. The deadlines leave time for the TLS
	// handshake.
	client := serveTLS(t, service, func(server *http.Server) {
		server.WriteTimeout = 300 * time.Millisecond
		server.ReadTimeout = 250 * time.Millisecond
	}).clients[asController]
	service.Role = testRole
	client.http.Timeout = time.Nanosecond
	return client, service, spec
}

func TestPreparationRespondsAfterServerWriteTimeout(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "source", true: "native-cache"}[native], func(t *testing.T) {
			client, service, spec := preparationDeadlineHost(t, native)
			manager := service.Workspaces
			deadlineChecked := make(chan bool, 1)
			service.Workspaces = delayedPreparation{Manager: manager, prepare: func(ctx context.Context, spec workspace.Spec) (workspace.Record, error) {
				deadline, ok := ctx.Deadline()
				remaining := time.Until(deadline)
				deadlineChecked <- ok && remaining <= streamLimit && remaining > streamLimit-time.Minute
				select {
				case <-time.After(preparationDelay):
				case <-ctx.Done():
					return workspace.Record{}, ctx.Err()
				}
				return manager.Prepare(ctx, spec)
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			prepared, err := client.Prepare(ctx, spec)
			if err != nil || prepared.Record.State != "ready" {
				t.Fatalf("long preparation lost response: %+v %v", prepared, err)
			}
			if !<-deadlineChecked {
				t.Fatal("server preparation lacks the long-operation context bound")
			}
			if native {
				receipt := prepared.Record.CachePreparation
				if receipt == nil || !receipt.DependenciesOnly || receipt.MathlibCacheGet || receipt.CacheMiss {
					t.Fatalf("long worker preparation lost its pin validation receipt: %+v", receipt)
				}
			}
		})
	}
}

func TestPreparationLongDeadlineStillCancelsWithCaller(t *testing.T) {
	client, service, spec := preparationDeadlineHost(t, true)
	manager := service.Workspaces
	started, canceled := make(chan struct{}), make(chan struct{})
	service.Workspaces = delayedPreparation{Manager: manager, prepare: func(ctx context.Context, _ workspace.Spec) (workspace.Record, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return workspace.Record{}, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := client.Prepare(ctx, spec); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("preparation did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller cancellation lost: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not cancel")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("server preparation continued after caller cancellation")
	}
}
