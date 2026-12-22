// Command worker runs a distributed-build worker process.
//
// The worker speaks gRPC on --grpc-addr and HTTP/2 cleartext on --blob-addr.
// A workspace manager prepares its workspace and writes the workspace
// description that --workspace-file names.
//
// Usage:
//
//	worker --workspace-file /build/workspace.json
//	       --grpc-addr 0.0.0.0:0 --blob-addr 0.0.0.0:0
//	       [--advertise-host host]
//	       [--coordinator-addr host:port]
//	       [-v]
//
// The environment variable CUENCA_BUILD_TOKEN carries the build
// capability. The worker requires it on every call and sends it to the
// coordinator and to peer workers. With --supervised-stdin it is required.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/logutil"
	"github.com/mathlib-initiative/cuenca/go/internal/supervision"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
)

func main() {
	cfg := worker.Config{}
	cfg.Executor.Flags(flag.CommandLine)
	flag.StringVar(&cfg.CacheOutboxDir, "cache-outbox", "", "persistent native archive outbox outside the build workspace; does not publish to a remote cache")
	flag.StringVar(&cfg.InputCacheDir, "input-cache", "", "persistent worker input cache directory outside the build workspace; requires offline execution")
	flag.Int64Var(&cfg.InputCacheMaxBytes, "input-cache-max-bytes", 0, "persistent worker input cache byte limit")
	flag.IntVar(&cfg.InputCacheMaxEntries, "input-cache-max-entries", 0, "persistent worker input cache entry limit")
	flag.Int64Var(&cfg.InputCacheMinFreeBytes, "input-cache-min-free-bytes", 0, "free space to preserve on the worker input cache filesystem")
	flag.StringVar(&cfg.DescriptionFile, "workspace-file", "", "workspace.json that the workspace manager wrote for this worker")
	flag.StringVar(&cfg.GRPCAddr, "grpc-addr", "0.0.0.0:18100", "gRPC listen address")
	flag.StringVar(&cfg.BlobAddr, "blob-addr", "0.0.0.0:18101", "blob (HTTP/2) listen address")
	flag.StringVar(&cfg.CoordinatorAddr, "coordinator-addr", "",
		"coordinator gRPC address; enables self-register + inline Announce")
	flag.StringVar(&cfg.AdvertiseHost, "advertise-host", "", "host name for OS-assigned gRPC and blob ports")
	flag.BoolVar(&cfg.HeadWorker, "head-workspace", false, "run as the head worker, on the head's own workspace beside its Lake; do not claim the roots")
	flag.StringVar(&cfg.HostSlotsDir, "host-slots-dir", "", "directory of slot locks shared by every worker on this machine")
	flag.IntVar(&cfg.HostSlots, "host-slots", 0, "compilers that may run at once on this machine across those workers")
	supervised := flag.Bool("supervised-stdin", false, "stop when the host supervisor closes stdin")
	flag.IntVar(&cfg.PeerFetchConcurrency, "peer-fetch-concurrency", 8,
		"max parallel peer-fetch pulls per PeerFetch call")
	flag.IntVar(&cfg.Slots, "slots", 0,
		"concurrent-job slots this worker advertises (default: runtime.NumCPU())")
	flag.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", 0,
		"registration heartbeat cadence (default 10s; keep below the coordinator's 30s eviction window)")
	verbose := flag.Bool("v", false, "verbose (debug) logging")
	logFile := flag.String("log-file", "", "also append logs to this file")
	flag.Parse()

	lvl := slog.LevelInfo
	if *verbose {
		lvl = slog.LevelDebug
	}
	log, closeLog, err := logutil.Setup(logutil.Options{
		Level: lvl, Component: "worker", FilePath: *logFile,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup logger:", err)
		os.Exit(1)
	}
	defer closeLog()

	// The build capability arrives in the environment, never in argv. The
	// worker keeps it in memory; no child inherits it.
	cfg.BuildToken = os.Getenv(worker.BuildTokenVariable)
	if err := os.Unsetenv(worker.BuildTokenVariable); err != nil {
		log.Error("worker init", "error", err)
		os.Exit(1)
	}
	if *supervised && cfg.BuildToken == "" {
		// cuenca-host always sends the build's capability.
		log.Error("worker init", "error", "a supervised worker needs the build capability")
		os.Exit(1)
	}
	s, err := worker.New(cfg, log)
	if err != nil {
		log.Error("worker init", "error", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if *supervised {
		go supervision.Watch(os.Stdin, cancel)
	}
	log.Info("starting", "grpc", cfg.GRPCAddr, "blob", cfg.BlobAddr)
	if err := s.Serve(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("worker stopped", "error", err)
		os.Exit(1)
	}
	log.Info("worker exited cleanly")
}
