package worker

import (
	"context"
	"fmt"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// Bubblewrap reports a killed child as 128+signal. Only use that encoding
// after execution.Run verifies its private status pipe. For direct execution
// require an actual signal, never an ordinary exit 137.
func oomKilled(r execution.Result, offline bool, before, after int64) bool {
	// A private counter starts at zero. If unreadable, a sibling's kill
	// cannot substitute for evidence from this try.
	if r.Memory != nil {
		before, after = 0, r.Memory.OOMKills
	}
	const kill = int32(syscall.SIGKILL)
	return before >= 0 && after > before && (r.Signal == kill || (offline && r.ExitCode == 128+kill))
}

// runCompiler runs the command and retries it once alone after an OOM kill.
// A try in its own cgroup reads that cgroup's oom_kill, which starts at zero:
// the supervisor leaf's counter never sees a kill in a sibling try cgroup.
// Without its own cgroup, a try compares the worker cgroup's shared counter.
// It returns a record of every try, also when the last one failed.
func (s *Server) runCompiler(ctx context.Context, slot *hostslots.Slot, job string, cmd execution.Command) (execution.Result, []*pb.ExecutionTry, error) {
	offline := s.cfg.Executor.Mode == "offline"
	var tries []*pb.ExecutionTry
	run := func(exclusive bool) (execution.Result, error, bool) {
		before := s.memory.Kills()
		r, err := s.execution.Run(ctx, cmd)
		killed := false
		if err == nil && ctx.Err() == nil && r.ExitCode != 0 {
			killed = oomKilled(r, offline, before, s.memory.Kills())
		}
		try := s.tryRecord(r, killed, exclusive)
		try.ExecutorFailed = err != nil
		tries = append(tries, try)
		s.log.Info("run try", "job_id", job, "try", len(tries), "exclusive", exclusive, "exit", r.ExitCode, "signal", r.Signal,
			"own_cgroup", try.OwnCgroup, "memory_peak_bytes", try.MemoryPeakBytes, "oom_kills", try.OomKills, "oom_killed", killed,
			"memory_limit_bytes", try.MemoryLimitBytes, "peak_rss_bytes", r.PeakRSSBytes, "compute_s", r.Duration.Seconds())
		return r, err, killed
	}
	first, err, killed := run(false)
	if !killed || s.cfg.HostSlotsDir == "" || s.cfg.HostSlots <= 0 {
		return first, tries, err
	}
	s.log.Warn("draining host for exclusive retry after OOM", "job_id", job)
	if err := slot.Alone(ctx); err != nil {
		return first, tries, err
	}
	if err := slot.RecordRetry(); err != nil {
		s.log.Warn("record OOM retry", "error", err)
	}
	s.log.Warn("retrying alone after OOM", "job_id", job, "limit", hostslots.FormatLimit(tries[0].MemoryLimitBytes))
	result, err, killed := run(true)
	result.Duration += first.Duration
	// PeakRSSBytes keeps its meaning: the launcher's high-water RSS.
	result.PeakRSSBytes = max(result.PeakRSSBytes, first.PeakRSSBytes)
	if killed {
		limit := hostslots.FormatLimit(tries[len(tries)-1].MemoryLimitBytes)
		message := fmt.Sprintf("cuenca: %.512q ran out of memory again while running alone on %s (%s)\n", job, s.cfg.ParticipantID, limit)
		result.Stderr = append([]byte(message), result.Stderr...)
	}
	return result, tries, err
}

// maxMemoryPeak is the largest own-cgroup memory.peak of the tries; zero
// when no try ran in its own cgroup.
func maxMemoryPeak(tries []*pb.ExecutionTry) int64 {
	var peak int64
	for _, try := range tries {
		peak = max(peak, try.GetMemoryPeakBytes())
	}
	return peak
}

func (s *Server) tryRecord(r execution.Result, killed, exclusive bool) *pb.ExecutionTry {
	try := &pb.ExecutionTry{
		WorkerId: s.workerID.Load(), ExitCode: r.ExitCode, Signal: r.Signal,
		TComputeS: r.Duration.Seconds(), PeakRssBytes: r.PeakRSSBytes,
		OomKilled: killed, Exclusive: exclusive,
	}
	if m := r.Memory; m != nil {
		try.OwnCgroup = true
		try.MemoryPeakBytes, try.OomKills, try.MemoryLimitBytes = max(0, m.PeakBytes), m.OOMKills, m.LimitBytes
	} else {
		try.MemoryLimitBytes = s.memory.LimitBytes()
	}
	return try
}
