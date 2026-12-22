package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

type workspaceMachine interface {
	Workspace(context.Context, string) (workspace.Record, error)
}

// remoteWorkerCleanup are the build's diagnostics of a remote worker that
// it could not stop or whose log it could not fetch. Only remote workers give
// them. The attempt release on every worker host stops those workers and
// deletes their logs, so the same repair covers them.
var remoteWorkerCleanup = []string{"stop remote worker: ", "capture remote log: "}

// remotePreparationUncertain is the build's diagnostic of a preparation
// that failed and that it could not prove left nothing on its host. In
// general a local preparation can give it too. remoteReleaseFailures accepts
// it only when the result proves that every participant except the head was
// remote and that the head was prepared, so only a worker host can be meant.
// The attempt release on every worker host releases what such a preparation
// left, or fails while it still runs there.
const remotePreparationUncertain = "a preparation that failed may have left a workspace on its host"

// remoteReleaseFailures deliberately recognizes only the existing single-line
// diagnostics of remote workers: a release of a worker handle, a stop, a log
// capture, and an uncertain remote preparation. Other cleanup failures need
// their own recovery path.
//
// The build has a handle for every initial worker and for the late workers
// that it read before Lake ended: a prefix of the late reservations, in their
// order. A late reservation that the build never read has no handle and no
// diagnostic, so it cannot hide a failure; the release below still covers its
// host.
func remoteReleaseFailures(a *Attempt, result buildrun.Result) bool {
	workers := len(result.Handles) - 1
	if result.AttemptID != a.Name || len(a.Workers) == 0 || workers < len(a.Workers)-a.LateWorkers || workers > len(a.Workers) || len(result.WorkerHosts) != workers || result.CleanupError == "" {
		return false
	}
	for i, handle := range result.Handles {
		participant := workspace.HeadParticipant
		if i > 0 {
			participant = workspace.WorkerParticipant(i)
		}
		if handle != (workspace.Spec{AttemptID: a.Name, ParticipantID: participant}).Handle() {
			return false
		}
	}
	for line := range strings.SplitSeq(result.CleanupError, "\n") {
		recognized := false
		for _, handle := range result.Handles[1:] {
			prefix := "release " + handle + ": "
			if strings.HasPrefix(line, prefix) && strings.TrimSpace(strings.TrimPrefix(line, prefix)) != "" {
				recognized = true
				break
			}
		}
		for _, prefix := range remoteWorkerCleanup {
			if strings.HasPrefix(line, prefix) && strings.TrimSpace(strings.TrimPrefix(line, prefix)) != "" {
				recognized = true
			}
		}
		// The checks above prove that the head and every worker handle are the
		// attempt's, and that each worker had a remote host. A build fails
		// before Lake when the head's preparation fails, so a retained head with
		// a compiler exit proves that the head was prepared.
		if line == remotePreparationUncertain && result.HeadRetained && result.BuildExitCode != nil {
			recognized = true
		}
		if !recognized {
			return false
		}
	}
	return true
}

// reconcileNativeCleanup repairs only remote workspace release failures. The
// original result stays immutable; the receipt records later host confirmation.
//
// Until the attempt's publication deadline every worker host must confirm its
// release. From the deadline on, a worker host that does not confirm gets a
// durable pending release instead, and the attempt names it in
// CleanupDeferredWorkers. That pending release holds the host's place, slots
// and admission until the host confirms the release, so no other attempt
// reuses the worker. It never releases the head: the head stays retained and
// is verified the same way in both cases. The receipt then says that every
// worker host is released or held by a pending release.
func (c *Controller) reconcileNativeCleanup(ctx context.Context, record *Record, machine Machine, raw json.RawMessage, result buildrun.Result) error {
	a := cacheAttempt(record)
	if !remoteReleaseFailures(a, result) {
		return errors.New("cleanup failure is not limited to known remote releases")
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if receipt := a.CleanupReconciliation; receipt != nil {
		if receipt.Attempt != a.Name || receipt.ResultSHA256 != digest || receipt.HeadHandle != result.Handles[0] || !reflect.DeepEqual(receipt.Workers, a.Workers) || receipt.VerifiedAt.IsZero() {
			return errors.New("saved cleanup receipt differs from the attempt or original result")
		}
		return nil
	}
	inspector, ok := machine.(workspaceMachine)
	if !ok {
		return errors.New("head has no retained workspace inspection API")
	}
	limit, cancel := context.WithTimeout(ctx, callLimit)
	status, err := machine.Inspect(limit, a.Name)
	cancel()
	if err != nil {
		return fmt.Errorf("inspect ended head: %w", err)
	}
	if !status.Ended || !bytes.Equal(status.Result, raw) {
		return errors.New("head is not ended with the original result")
	}
	limit, cancel = context.WithTimeout(ctx, callLimit)
	head, err := inspector.Workspace(limit, result.Handles[0])
	cancel()
	if err != nil {
		return fmt.Errorf("inspect retained head: %w", err)
	}
	if head.Handle != result.Handles[0] || head.State != "ready" || !head.Retained || head.Spec.AttemptID != a.Name || head.Spec.ParticipantID != workspace.HeadParticipant || head.Spec.Source.SHA256 != record.SourceSHA256 || head.Spec.CacheKey != a.CacheKey {
		return errors.New("retained head identity differs from the accepted attempt")
	}
	grace := !a.CachePublicationDeadline.IsZero() && !c.Now().Before(a.CachePublicationDeadline)
	var deferred []string
	for _, name := range a.Workers {
		if name == a.Machine {
			return errors.New("worker list includes the retained head")
		}
		err := fmt.Errorf("worker %s is unavailable", name)
		if worker := c.machine(name); worker != nil {
			limit, cancel = context.WithTimeout(ctx, callLimit)
			err = worker.Release(limit, a.Name)
			cancel()
			if err != nil {
				err = fmt.Errorf("release worker %s: %w", name, err)
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			if !grace {
				return err
			}
			deferred = append(deferred, name)
		}
	}
	// The pending releases are durable before the receipt that relies on them.
	for _, name := range deferred {
		if err := c.store.AddPendingRelease(a.Name, name); err != nil {
			return err
		}
	}
	a.CleanupDeferredWorkers = deferred
	a.CleanupReconciliation = &CleanupReconciliation{Attempt: a.Name, ResultSHA256: digest, HeadHandle: result.Handles[0], Workers: append([]string{}, a.Workers...), VerifiedAt: c.Now().UTC()}
	// Save before publication is visible. A restart before this save repeats only
	// idempotent worker releases, never the compilation or head release.
	return c.store.Save(*record)
}
