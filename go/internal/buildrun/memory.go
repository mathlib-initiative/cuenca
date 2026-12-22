package buildrun

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/coord"
)

// hostSlotsDir is the host slots directory of the workspace manager's
// state, shared by the head workers of every build on this machine.
func hostSlotsDir(cfg Config) string {
	if state, ok := cfg.Workspaces.(interface{ StateDirectory() string }); ok {
		return filepath.Join(state.StateDirectory(), "host-slots")
	}
	return ""
}

// memoryHistoryDir is where the build reads and writes its memory history.
func memoryHistoryDir(cfg Config) string {
	if cfg.MemoryHistoryDir != "" {
		return cfg.MemoryHistoryDir
	}
	return hostSlotsDir(cfg)
}

// memoryScope is the history scope of the build's jobs. A build without a
// project has an incomplete scope and keeps its history in memory.
func memoryScope(cfg Config) coord.MemoryScope {
	return coord.MemoryScope{
		Project:   cfg.MemoryProject,
		Toolchain: cfg.Spec.ToolchainSHA256,
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
		CacheKey:  cfg.Spec.CacheKey,
	}
}

// loadMemoryHistory reads the build's history. A damaged history is only
// reported: the build places jobs by slots until it learns.
func (r *run) loadMemoryHistory() *coord.MemoryHistory {
	h, err := coord.LoadMemoryHistory(memoryHistoryDir(r.cfg), memoryScope(r.cfg))
	if err != nil {
		fmt.Fprintf(r.stderr, "cuenca: memory history unavailable; placing jobs by slots until measured: %v\n", err)
	}
	return h
}

// trustsMemoryHistory reports whether the build may write the history: a
// publishing build of a project whose Lake ran to its end with a
// produced log that can be trusted. A session, a patch build or a build
// without a project writes nothing.
func trustsMemoryHistory(cfg Config, buildEnded, producedLogBroken bool) bool {
	return cfg.Output == OutputHead && cfg.RecordMemory && cfg.MemoryProject != "" &&
		buildEnded && !producedLogBroken
}

// saveMemoryHistory writes the measured memory of a trusted build. A
// failure is reported and changes nothing of the build.
func (r *run) saveMemoryHistory() {
	if r.coordinator == nil || !trustsMemoryHistory(r.cfg, r.buildEnded, r.producedLogBroken) {
		return
	}
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if err := r.coordinator.SaveMemoryHistory(ctx); err != nil {
		fmt.Fprintf(r.stderr, "cuenca: memory history not saved: %v\n", err)
	}
}
