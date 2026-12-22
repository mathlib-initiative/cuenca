package buildrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/coord"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func asyncCacheConfig(t *testing.T, build string) Config {
	t.Helper()
	cfg, _ := setup(t, `set -eu
case "$*" in
 *"cache add"*) exit 0;;
 *"build --no-build"*) exit 3;;
 *"build"*) `+build+`;;
 *) exit 98;;
esac`)
	dir := t.TempDir()
	config := filepath.Join(dir, "cache.toml")
	file(t, config, "cache configuration")
	sum := sha256.Sum256([]byte("cache configuration"))
	cfg.WorkerCache, cfg.Output = true, OutputNone
	cfg.CoordinatorHost = "127.0.0.1"
	cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "persistent"), Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "cuenca/test"}
	return cfg
}

type asyncOutcome struct {
	result Result
	err    error
}

func TestAsyncInitialCacheHeadStartsAndFirstWorkerServesQueuedJob(t *testing.T) {
	dir := t.TempDir()
	marker, finish := filepath.Join(dir, "head"), filepath.Join(dir, "finish")
	cfg := asyncCacheConfig(t, stubRecord(marker)+`; while [ ! -f '`+finish+`' ]; do sleep 0.02; done`)
	gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var endpoints []hostservice.Endpoint
	var hosts []*workspace.Local
	for i := range gates {
		gate := gates[i]
		endpoint, _, _, host := remoteFixture(t, cfg, time.Minute, func(next workspace.Materialize) workspace.Materialize {
			return func(ctx context.Context, s workspace.Spec, d string) (buildcontext.Description, error) {
				select {
				case <-ctx.Done():
					return buildcontext.Description{}, ctx.Err()
				case <-gate:
					return next(ctx, s, d)
				}
			}
		})
		endpoints = append(endpoints, endpoint)
		hosts = append(hosts, host)
	}
	cfg.RemoteWorkers = endpoints
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan asyncOutcome, 1)
	go func() { r, e := Run(ctx, cfg); done <- asyncOutcome{r, e} }()
	conn, _ := dialAsStub(t, marker)
	client := pb.NewCoordinatorServiceClient(conn)
	assigned := make(chan *pb.AssignResp, 1)
	assignErr := make(chan error, 1)
	go func() {
		r, e := client.Assign(ctx, &pb.AssignReq{AttemptId: cfg.Spec.AttemptID})
		if e != nil {
			assignErr <- e
			return
		}
		assigned <- r
	}()
	// The attempt already froze the inputs. Workers finishing later must use them.
	file(t, cfg.LakeCache.Config, "later configuration")
	close(gates[0])
	var assignment *pb.AssignResp
	select {
	case assignment = <-assigned:
	case e := <-assignErr:
		t.Fatal(e)
	case <-time.After(15 * time.Second):
		t.Fatal("first ready worker did not serve queued assignment")
	}
	if _, e := client.Release(ctx, &pb.ReleaseReq{AttemptId: cfg.Spec.AttemptID, WorkerId: assignment.WorkerId, AssignmentId: assignment.AssignmentId}); e != nil {
		t.Fatal(e)
	}
	close(gates[1])
	wait(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
		var r Result
		_ = json.Unmarshal(b, &r)
		return len(r.CachePreparations) == 2
	})
	file(t, finish, "done")
	got := <-done
	if got.err != nil || !got.result.Cleanup || got.result.State != "succeeded" {
		t.Fatalf("async build: %+v %v", got.result, got.err)
	}
	for i, h := range hosts {
		r, e := h.Inspect(t.Context(), got.result.Handles[i+1])
		if e != nil || r.State != "released" || r.Spec.CachePreparation == nil {
			t.Fatalf("worker cleanup: %+v %v", r, e)
		}
	}
	if got.result.CachePreparations[0].ConfigSHA256 != cfg.LakeCache.ConfigSHA256 || got.result.CachePreparations[1].ConfigSHA256 != cfg.LakeCache.ConfigSHA256 {
		t.Fatal("initial workers used changed live config")
	}
}

func TestAsyncInitialCacheCompletionDrainsPreparingWorkspace(t *testing.T) {
	for _, cancelBuild := range []bool{false, true} {
		t.Run(map[bool]string{false: "cache-hit", true: "cancel"}[cancelBuild], func(t *testing.T) {
			dir := t.TempDir()
			entered := filepath.Join(dir, "entered")
			head := filepath.Join(dir, "head")
			build := `while [ ! -f '` + entered + `' ]; do sleep 0.02; done; touch '` + head + `'; `
			if cancelBuild {
				build += `while :; do sleep 0.02; done`
			} else {
				build += `exit 0`
			}
			cfg := asyncCacheConfig(t, build)
			unwinding, releaseGate := make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			defer unblock.Do(func() { close(releaseGate) })
			endpoint, _, manager, host := remoteFixture(t, cfg, time.Minute, func(next workspace.Materialize) workspace.Materialize {
				return func(ctx context.Context, s workspace.Spec, d string) (buildcontext.Description, error) {
					if e := os.WriteFile(entered, []byte("entered"), 0600); e != nil {
						return buildcontext.Description{}, e
					}
					<-ctx.Done()
					close(unwinding)
					<-releaseGate
					return buildcontext.Description{}, ctx.Err()
				}
			})
			firstRelease := make(chan struct{})
			var once sync.Once
			endpoint = front(t, cfg, endpoint, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/workspaces/") {
					once.Do(func() { close(firstRelease) })
				}
				return true
			})
			cfg.RemoteWorkers = []hostservice.Endpoint{endpoint}
			cfg.ReleaseTimeout = 3 * time.Second
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan asyncOutcome, 1)
			go func() { r, e := Run(ctx, cfg); done <- asyncOutcome{r, e} }()
			wait(t, func() bool { _, e := os.Stat(head); return e == nil })
			if cancelBuild {
				cancel()
			}
			select {
			case <-unwinding:
			case <-time.After(10 * time.Second):
				t.Fatal("server preparation not cancelled")
			}
			select {
			case <-firstRelease:
			case <-time.After(10 * time.Second):
				t.Fatal("owned preparing workspace not released")
			}
			select {
			case got := <-done:
				t.Fatalf("cleanup returned while server held lock: %+v %v", got.result, got.err)
			default:
			}
			unblock.Do(func() { close(releaseGate) })
			got := <-done
			if !got.result.Cleanup || (!cancelBuild && (got.err != nil || got.result.State != "succeeded")) {
				t.Fatalf("drain: %+v %v", got.result, got.err)
			}
			if cancelBuild && got.result.State != "cancelled" {
				t.Fatalf("cancellation lost: %+v", got.result)
			}
			r, e := host.Inspect(t.Context(), got.result.Handles[1])
			if e != nil || r.State != "released" || len(manager.Active()) != 0 {
				t.Fatalf("unused worker leaked: %+v %v", r, e)
			}
		})
	}
}

func TestAsyncInitialCacheWaitExceedsLegacyEmptyPoolTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{WorkerCache: true, RemoteWorkers: []hostservice.Endpoint{{}}}
		server := coord.NewWithOptions(nil, coordinatorOptions(cfg, ""))
		done := make(chan error, 1)
		go func() { _, e := server.Assign(t.Context(), &pb.AssignReq{AttemptId: "build"}); done <- e }()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case e := <-done:
			t.Fatalf("assignment failed before worker finished preparation: %v", e)
		default:
		}
		_, e := server.RegisterWorker(t.Context(), &pb.RegisterReq{AttemptId: "build", InstanceId: "process", GrpcAddress: "worker:1", BlobAddress: "http://worker", Slots: 1})
		if e != nil {
			t.Fatal(e)
		}
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	})
}

func TestAsyncInitialCacheRegistrationRemainsBounded(t *testing.T) {
	cfg := asyncCacheConfig(t, `while :; do sleep 0.02; done`)
	// Host execution starts successfully, but this process never registers.
	cfg.WorkerBinary = filepath.Join(t.TempDir(), "unregistered-worker")
	file(t, cfg.WorkerBinary, "#!/bin/sh\nsleep 60\n")
	endpoint, _, manager, _ := remoteFixture(t, cfg, time.Minute)
	cfg.RemoteWorkers = []hostservice.Endpoint{endpoint}
	cfg.ReadyTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, e := Run(ctx, cfg)
	if e == nil || !strings.Contains(e.Error(), "initial worker registration") || !got.Cleanup || len(manager.Active()) != 0 {
		t.Fatalf("unregistered worker: %+v %v", got, e)
	}
}

func TestPreparingReleasePreservesIdentityAndDeadline(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "changed-source"}[changed], func(t *testing.T) {
			cfg, _ := setup(t, "exit 0")
			expected := cfg.Spec
			expected.Source.Location = "sha256:" + expected.Source.SHA256
			record := workspace.Record{Handle: expected.Handle(), Spec: expected, State: "preparing"}
			record.Spec.Source.Location = "/host/sources/" + expected.Source.SHA256
			if changed {
				record.Spec.Source.SHA256 = strings.Repeat("b", 64)
			}
			var deletes atomic.Int32
			endpoint, _ := serveHost(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					http.Error(w, "workspace in use", http.StatusConflict)
					return
				}
				_ = json.NewEncoder(w).Encode(record)
			}))
			client, e := hostservice.NewClient(cfg.Identity, endpoint)
			if e != nil {
				t.Fatal(e)
			}
			// The TLS handshake happens before the short deadline below.
			if _, e := client.Inspect(t.Context(), expected.Handle()); e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
			defer cancel()
			e = releasePreparingRemote(ctx, client, expected.Handle(), expected)
			if e == nil {
				t.Fatal("refused release reported clean")
			}
			if changed {
				if deletes.Load() != 1 || !strings.Contains(e.Error(), "inputs") {
					t.Fatalf("changed identity retried: %d %v", deletes.Load(), e)
				}
			} else if ctx.Err() == nil {
				t.Fatalf("release did not wait to deadline: %v", e)
			}
		})
	}
}
