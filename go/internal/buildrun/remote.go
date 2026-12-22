package buildrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// A cancelled Prepare can return before its host finishes unwinding and drops
// the workspace's exclusive use lock. Retry only a confirmed owned request,
// within the caller's release deadline. Never force a lock or release a handle
// whose inputs have changed. A remaining failure stays visible to the controller.
func releasePreparingRemote(ctx context.Context, client *hostservice.Client, handle string, expected workspace.Spec) error {
	for {
		_, err := client.Release(ctx, handle)
		var refused *hostservice.StatusError
		if !errors.As(err, &refused) || refused.Code != http.StatusConflict {
			return err
		}
		record, inspectErr := client.Inspect(ctx, handle)
		if inspectErr != nil {
			return fmt.Errorf("release still refused (%v); inspect owned workspace: %v", err, inspectErr)
		}
		// Hosts resolve uploaded blobs to local paths. Locations are transport
		// details; all digests and other request identity fields must still match.
		record.Spec.Source.Location = expected.Source.Location
		if record.Spec.CachePreparation != nil && expected.CachePreparation != nil {
			copy := *record.Spec.CachePreparation
			copy.Location = expected.CachePreparation.Location
			record.Spec.CachePreparation = &copy
		}
		if record.Handle != handle || !record.Spec.Equal(expected) {
			return errors.Join(err, fmt.Errorf("preparing workspace no longer names this request's inputs"))
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

// oneLineError keeps one remote stop, log capture, or release diagnostic on one
// line. CleanupError holds one diagnostic per line, and the controller reads
// each line as one record. A joined error or a host's error text can contain
// newlines. Unwrap keeps errors.Is and errors.As on the original error.
type oneLineError struct{ err error }

func (e oneLineError) Error() string {
	var parts []string
	for _, line := range strings.FieldsFunc(e.err.Error(), func(r rune) bool { return r == '\n' || r == '\r' }) {
		if line = strings.TrimSpace(line); line != "" {
			parts = append(parts, line)
		}
	}
	return strings.Join(parts, "; ")
}

func (e oneLineError) Unwrap() error { return e.err }

func oneLine(err error) error {
	if err == nil {
		return nil
	}
	return oneLineError{err}
}

// remotePool decides what the definitive loss of one remote worker ends.
//
// The coordinator and the stubs already survive a worker that vanishes: the
// coordinator evicts a silent worker, and a stub retries the job on another
// worker. Remote workers write only in their own workspaces, never in the
// head's. So a lost remote worker ends the build only when no other
// capacity remains: no head worker, no other started remote worker that is
// not lost, and no initial remote worker that still prepares. The controller
// keeps the lost host's reservation until its release is confirmed, so no
// other attempt reuses that worker's slots.
type remotePool struct {
	mu sync.Mutex
	// head is set when the build has a head worker, which no remote loss
	// removes.
	head bool
	// live counts started remote workers that are not lost; joining counts
	// remote workers whose preparation has not ended.
	live, joining, lost int
	cancel              context.CancelCauseFunc
	log                 io.Writer
}

func (p *remotePool) started() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live++
}

func (p *remotePool) join() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.joining++
}

func (p *remotePool) joined() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.joining--
}

// failedJoin checks capacity after a failed late preparation or start. A
// preparing worker can have been the only capacity left after a worker loss.
func (p *remotePool) failedJoin(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.head && p.live <= 0 && p.joining <= 0 {
		p.cancel(err)
	}
}

func (p *remotePool) setLog(w io.Writer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = w
}

// lostCount is the number of remote workers that the build lost.
func (p *remotePool) lostCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lost
}

// lose records the definitive loss of one started remote worker. It cancels
// the build with err when no capacity remains.
func (p *remotePool) lose(participant, host string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live--
	p.lost++
	if !p.head && p.live <= 0 && p.joining <= 0 {
		p.cancel(err)
		return
	}
	if p.log != nil {
		fmt.Fprintf(p.log, "builder lost: participant=%s host=%s error=%v\n", participant, host, err)
	}
}

// watchRemote keeps a remote worker's execution lease alive and reports a
// definitive loss of the worker to lost.
//
// The host stops a worker whose lease it did not see renewed for lease. One
// renewal that fails (a dropped packet, a host in a short maintenance lock)
// says nothing about the worker, so the watcher asks again until the lease
// has run out by its own clock. granted is a time not later than the moment
// the host last extended the lease. The watcher reads the clock before it
// sends a request, so its lease ends no later than the host's.
// An answer about the worker itself (it stopped, or the host does not know
// it) is a loss at once. After a loss the watcher sends no more renewals, so
// the host stops the worker at the latest when its own lease runs out. The
// watcher also asks the host to stop the worker now, within stopLimit.
func watchRemote(ctx context.Context, client *hostservice.Client, handle string, lease time.Duration, granted time.Time, lost func(error)) {
	interval, attempt := min(2*time.Second, lease/6), min(5*time.Second, lease/4)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sent := time.Now()
		check, stop := context.WithTimeout(ctx, attempt)
		status, err := client.Renew(check, handle)
		stop()
		if ctx.Err() != nil {
			return
		}
		var loss error
		switch {
		case err == nil && status.State == "running":
			granted = sent
		case err == nil:
			loss = fmt.Errorf("remote worker stopped: %s: %s", status.State, status.Error)
		case errors.Is(err, os.ErrNotExist):
			loss = fmt.Errorf("remote worker supervision: %w", err)
		case time.Since(granted)+attempt >= lease:
			// The next attempt could not finish inside the lease.
			loss = fmt.Errorf("remote worker supervision: no renewal for %s of a %s lease: %w", time.Since(granted).Round(time.Second), lease, err)
		}
		if loss != nil {
			lost(loss)
			stopRemote(client, handle)
			return
		}
	}
}

// stopLimit bounds the stop of one remote worker.
const stopLimit = 20 * time.Second

// stopRemote asks a host to stop a worker that the build no longer uses. The
// host stops the worker without this request when its lease runs out.
func stopRemote(client *hostservice.Client, handle string) {
	limit, stop := context.WithTimeout(context.Background(), stopLimit)
	defer stop()
	_, _ = client.Stop(limit, handle)
}
