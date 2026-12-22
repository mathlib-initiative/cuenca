package buildrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// The end of a build has three steps, in this order:
//
//	settle  stop the workers of this machine, ask the remote hosts to stop
//	        theirs, capture the outputs, retain the head
//	decide  the state of the build, written to result.json
//	clean   collect the remote logs, close the logs, release the workspaces
//
// The outcome is on disk before the cleanup, which can take minutes: a
// build that is killed during the cleanup keeps it.

// settled is what the settle step leaves for the two steps after it.
type settled struct {
	// outputs is the failure of an output that the request asked for, or of
	// a step after Lake.
	outputs error
	// head says why the head workspace is not released.
	head headStay
	// stops waits for the remote hosts and gives their failures.
	stops func() []error
}

// end ends the build after its own failure err, and returns the failure of
// the whole run. err and the outputs decide the state; the cleanup does not.
func (r *run) end(err error) error {
	// Read why the build's context ended, and whether the caller
	// stopped it, before the cleanup, so that a signal during the
	// cleanup changes neither.
	stopped, signalled := context.Cause(r.ctx), r.parent.Err() != nil
	s := r.settle()
	err = r.record(err, stopped, signalled, s)
	return r.clean(err, s)
}

// settle does what the outcome needs. The local workers stop first, because
// the head's use lock and Retain need them gone.
func (r *run) settle() settled {
	cfg := r.cfg
	// Lake built what it built; a failed step after it fails the
	// outputs, not the build.
	s := settled{outputs: r.afterBuild}
	r.stopping.Store(true)
	r.cancel(nil)
	r.stopJoining()
	r.fleet.drain()
	if r.coordinator != nil {
		status, e := r.coordinator.Status(context.Background(), &pb.StatusReq{})
		if e == nil {
			for _, w := range status.Workers {
				r.result.RemoteJobs += int64(w.JobsDone)
			}
			r.progress.write(cfg.Directory, status)
		}
		r.result.Hosts = hostStats(r.coordinator.ParticipantTotals())
		// The workers still run here, so their metrics snapshots join the
		// coordinator's job reports and chooser cost.
		writeMetrics(cfg.Directory, r.coordinator)
		// Every job has reported. Only a trusted build keeps its measurements.
		r.saveMemoryHistory()
	}
	for _, c := range r.children {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
	}
	// The remote hosts stop their workers and send the logs at the same
	// time as the settling below; the cleanup waits for them.
	s.stops = r.fleet.stop()
	for _, c := range r.children {
		select {
		case <-c.done:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
			<-c.done
		}
	}
	// A retained head keeps its outputs in place for publication.
	r.result.HeadRetained = retainsHead(cfg, r.head, r.buildEnded, r.buildSucceeded && r.afterBuild == nil, r.producedLogBroken)
	if r.result.HeadRetained && r.layout != nil {
		r.result.HeadRetained = false
		s.outputs = errors.Join(s.outputs, fmt.Errorf("keep the head workspace: %w", r.layout))
	}
	// Capture the outputs before the head is released, also the partial
	// outputs of a failed build. A capture failure keeps the head for
	// recovery. Skip archival when the head output audit failed.
	if r.head.LakeDir != "" && cfg.Output == OutputArchive && !r.producedLogBroken {
		archive := filepath.Join(cfg.Directory, "artifacts.tar")
		captureCtx, stop := context.WithTimeout(context.Background(), cfg.OutputTimeout)
		e := archiveArtifacts(captureCtx, r.head.LakeDir, archive)
		stop()
		if e != nil {
			s.outputs = errors.Join(s.outputs, fmt.Errorf("capture head outputs: %w", e))
			s.head.recovery = "its outputs were not captured"
		} else {
			r.result.Artifacts = archive
		}
	}
	r.fleet.unlock()
	if r.result.HeadRetained {
		// The manager records that this head was kept on purpose.
		keeper, ok := cfg.Workspaces.(interface {
			Retain(context.Context, string) error
		})
		e := fmt.Errorf("the workspace manager cannot keep a workspace")
		if ok {
			e = keeper.Retain(context.Background(), r.result.Handles[0])
		}
		if e != nil {
			// A failed metadata write must not turn requested preservation
			// into deletion. Keep the workspace for explicit recovery, but
			// do not claim that the manager recorded a retained head.
			r.result.HeadRetained = false
			r.result.HeadRecoveryRequired = true
			retainFailure := fmt.Errorf("keep the head workspace: %w", e)
			s.outputs = errors.Join(s.outputs, retainFailure)
			s.head.recovery = retainFailure.Error()
		}
	}
	s.head.retained = r.result.HeadRetained
	return s
}

// record decides the state of the build (decide) and writes it, with every
// workspace that the cleanup still releases as a cleanup line.
func (r *run) record(err error, stopped error, signalled bool, s settled) error {
	o := decide(endFacts{
		lakeState: r.result.State, lakeEnded: r.result.BuildExitCode != nil,
		producedLogBroken: r.producedLogBroken, executorFault: r.executorFault,
		outputs:  s.outputs,
		deadline: errors.Is(stopped, errDeadline), signalled: signalled, cancelRequested: signalled && cancellation(r.cfg.CancelFile),
		reason: r.reason,
		// A watcher of a worker, of a lease or of the coordinator
		// ended the build, a worker host was not reached or did
		// not do what it was asked, or the workers did not register
		// in time.
		lost: stopped != nil || hostservice.Remote(err) || errors.Is(err, context.DeadlineExceeded),
	})
	r.result.State, r.result.Failure, r.result.Reason = o.state, o.failure, o.reason
	if o.cause != nil {
		err = errors.Join(o.cause, err)
	}
	err = errors.Join(err, s.outputs)
	if err != nil {
		r.result.Error = err.Error()
	}
	pending := r.fleet.pending(s.head)
	r.result.Cleanup, r.result.CleanupError = len(pending) == 0, strings.Join(pending, "\n")
	// The final write of clean reports a write failure.
	_ = writeResult(r.cfg.Directory, r.result)
	return err
}

// clean collects the remote workers' logs, closes the logs, removes the
// build's temporary directory and releases the workspaces. Its failures
// are the cleanup error of the result; they do not change the state.
func (r *run) clean(err error, s settled) error {
	var cleanup error
	for _, e := range s.stops() {
		if e != nil {
			cleanup = errors.Join(cleanup, e)
		}
	}
	if r.coordinatorDone != nil {
		<-r.coordinatorDone
	}
	for _, f := range r.logs {
		r.logDrain.Record(f.Name(), f.Close())
	}
	// Lake and its stubs have exited, so no process writes under TMPDIR.
	tmpRemoved := true
	if e := os.RemoveAll(r.tmpDir); e != nil {
		tmpRemoved = false
		cleanup = errors.Join(cleanup, fmt.Errorf("remove build TMPDIR: %w", e))
	}
	r.result.Cleanup = !r.fleet.uncertain && tmpRemoved
	if r.fleet.uncertain {
		cleanup = errors.Join(cleanup, errors.New(uncertainPreparation))
	}
	for _, e := range r.fleet.release(s.head) {
		cleanup = errors.Join(cleanup, e)
	}
	r.result.CleanupError = ""
	if cleanup != nil {
		r.result.Cleanup, r.result.CleanupError = false, cleanup.Error()
	}
	if logErr := r.logDrain.Err(); logErr != nil {
		r.result.LoggingError = logErr.Error()
	}
	if e := writeResult(r.cfg.Directory, r.result); e != nil {
		err = errors.Join(err, e)
	}
	return err
}
