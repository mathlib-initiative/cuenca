// Command stub is the per-`lean` invocation client invoked by Lake.
//
// Invocation: $LAKE_WRAPPED_EXEC=stub  ->  Lake spawns `stub <manifest.json>`.
//
// The stub dials gRPC and h2c, runs the job and exits.
//
// Env vars:
//
//	LAKE_DIST_COORDINATOR  (required)
//	LAKE_DIST_HEAD_WORKER  (optional; address of the head worker)
//	LAKE_DIST_LOG_LEVEL    (optional; DEBUG/INFO/WARN/ERROR, default INFO)
//	LAKE_DIST_LOG_FILE     (optional; also append logs to this file)
//	LAKE_DIST_FAULT_LOG    (optional; the fault log, see stub.RecordFault)
//	LAKE_DIST_TOKEN        (the build capability; sent with every call, never logged)
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"google.golang.org/grpc/grpclog"

	"github.com/mathlib-initiative/cuenca/go/internal/logutil"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
)

// heldLogLimit bounds the stub's own records that wait for the outcome of the
// job in memory. The log file keeps every record.
const heldLogLimit = 64 << 10

func main() {
	// Closed Lake pipes must become write errors so Run can record an executor
	// fault, rather than terminating the stub before it records the outcome.
	signal.Ignore(syscall.SIGPIPE)
	// The stub logs RPC and transfer errors itself. Transport debug logs
	// can include request headers and must never reach Lake.
	log.SetOutput(io.Discard)
	grpclog.SetLoggerV2(grpclog.NewLoggerV2(io.Discard, io.Discard, io.Discard))
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <manifest.json>\n", os.Args[0])
		os.Exit(setupFault(strings.Join(os.Args[1:], " ")))
	}
	os.Exit(run(os.Args[1]))
}

// run runs the job and returns the exit status. Lake shows the stub's stderr
// as the output of the compiler and keeps it in the trace of the module. Thus
// the stub's own records go to stderr only when the job ends with an executor
// fault, and not when the status is the compiler's own.
func run(manifestPath string) int {
	held := logutil.NewHeld(heldLogLimit)
	options := logutil.Options{
		Level:           logutil.ParseLevel(os.Getenv("LAKE_DIST_LOG_LEVEL")),
		Component:       "stub",
		FilePath:        os.Getenv("LAKE_DIST_LOG_FILE"),
		FileOwnsRecords: true,
		Stderr:          held,
	}
	log, closeLog, err := logutil.Setup(options)
	if err != nil {
		// A log file that cannot be opened does not stop the job.
		fmt.Fprintln(held, "stub: setup logger:", err, "(the stub keeps all records for an executor fault)")
		options.FilePath = ""
		log, closeLog, _ = logutil.Setup(options)
	}
	defer closeLog()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	code, executorFault := runDirect(ctx, manifestPath, log)
	if executorFault {
		_, _ = held.WriteTo(os.Stderr)
	}
	return code
}

func runDirect(ctx context.Context, manifestPath string, log *slog.Logger) (code int, executorFault bool) {
	cfg, err := stub.FromEnv()
	if err != nil {
		if errors.Is(err, stub.ErrCoordinatorUnset) {
			fmt.Fprintln(os.Stderr, "stub: $LAKE_DIST_COORDINATOR is not set")
		} else {
			log.Error("stub config", "error", err)
		}
		return setupFault(manifestPath), true
	}
	return stub.Run(ctx, cfg, nil, log, manifestPath, os.Stdout, os.Stderr)
}

// setupFault records a failure of the stub's own setup before stub.Run in the
// fault log and returns the executor's exit status. Without the line, the
// build would read the failed job as a compile failure of the caller's
// sources. The configuration did not load, so the path of the fault log comes
// from the environment. A line that cannot be written leaves only the message
// on standard error.
func setupFault(manifest string) int {
	if err := stub.RecordFault(os.Getenv("LAKE_DIST_FAULT_LOG"), manifest, stub.ExitExecutorError); err != nil {
		fmt.Fprintln(os.Stderr, "stub: record the executor fault:", err)
	}
	return stub.ExitExecutorError
}
