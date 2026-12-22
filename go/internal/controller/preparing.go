package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// Source preparation. The controller owns the request and every decision; a
// host keeps one preparation record and runs one bounded sandbox job for it
// (go/internal/preparation). The record holds each preparation before the
// host hears of it, every host call is safe to repeat, and the host holds a
// verified source until the controller releases its preparation.
//
//	queued     no source: prepare picks a preparation place
//	preparing  the host prepares; prepare follows it
//	queued     with Source: place starts an attempt on the preparing machine
//
// A failure with reason "source" ends the request: the commit is not a pinned
// source. Any other failure, a lost preparation and a lost source take another
// preparation, up to MaxPreparationTries.

// maxPreparationLog bounds the copy of a preparation's diagnostic.
const maxPreparationLog = preparation.MaxLogBytes

// prepare brings the source preparation of one waiting request forward.
// preparing counts, on each machine, the preparations that its host does not
// report yet; waiting counts the attempts and the prepared sources that wait
// there (see preparationMachine).
func (c *Controller) prepare(ctx context.Context, name string, statuses map[string]*MachineStatus, preparing, waiting map[string]int) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil || record.Terminal() || record.Current() != nil || record.Source != nil {
		return err
	}
	if record.CurrentPreparation() == nil {
		if record.CancelRequested {
			record.State, record.Ended, record.BlockedReason = StateCancelled, c.Now().UTC(), ""
			return c.end(&record)
		}
		if !c.stillAllowed(record) {
			return c.revoke(&record)
		}
		if tries := preparationTries(record); tries >= c.config.MaxPreparationTries {
			return c.failPreparation(&record, "infrastructure", fmt.Sprintf("the source was not prepared in %d tries", tries))
		}
		machine := c.preparationMachine(record, statuses, preparing, waiting)
		if machine == "" {
			const waiting = "waiting for a preparation place"
			if record.BlockedReason == waiting {
				return nil
			}
			record.BlockedReason = waiting
			return c.store.Save(record)
		}
		if err := c.pinSession(record.Request, machine); err != nil {
			return err
		}
		preparing[machine]++
		record.Preparations = append(record.Preparations, Preparation{Name: fmt.Sprintf("%s-p%d", name, len(record.Preparations)+1), Machine: machine, Placed: c.Now().UTC()})
		record.State, record.BlockedReason = StatePreparing, ""
		if err := c.store.Save(record); err != nil {
			return err
		}
	}
	return c.followPreparation(ctx, &record, statuses)
}

// preparationMachine chooses a machine with a free preparation place that can
// also be the request's head: one it did not try first, then the least busy.
// A machine's queue is its preparations (statuses and preparing), its attempts
// and the prepared sources that wait there (waiting): the prepared machine
// becomes the head, so a source waits behind that whole queue. Without the
// waiting sources, every head with one attempt looks the same under load, and
// the first name takes them all.
func (c *Controller) preparationMachine(record Record, statuses map[string]*MachineStatus, preparing, waiting map[string]int) string {
	project := c.config.Projects[record.Request.Project]
	tried := map[string]bool{}
	for _, p := range record.Preparations {
		tried[p.Machine] = true
	}
	for _, a := range record.Attempts {
		tried[a.Machine] = true
	}
	best := ""
	busy := func(m string) int { return statuses[m].Preparations + preparing[m] }
	queue := func(m string) int { return busy(m) + waiting[m] }
	fits := func(m string) bool {
		s := statuses[m]
		return s != nil && s.Unfit == "" && c.hasToolchains(s) && s.SourceFormat == project.SourceFormat && s.FreeBytes >= s.MinFreeBytes
	}
	// The prepared machine becomes the head: it compiles itself, or it has a
	// worker host for the remote workers that the project wishes. Free worker
	// capacity is the placement's question, not the preparation's.
	canExecute := func(m string) bool {
		if slots := statuses[m].HeadWorkerSlots; slots != nil && *slots > 0 {
			return true
		}
		if project.MaxRemoteWorkers == 0 {
			return false
		}
		for _, w := range c.machineNames() {
			if w != m && fits(w) && statuses[m].Roster.Connected(statuses[w].Roster) && statuses[w].MaxWorkers >= 1 && statuses[w].MaxSlots >= 1 && statuses[w].CuencaRevision == statuses[m].CuencaRevision {
				return true
			}
		}
		return false
	}
	for _, m := range c.machineNames() {
		s := statuses[m]
		if !fits(m) || !s.Head || s.MaxPreparations < 1 || busy(m) >= s.MaxPreparations || s.MaxRunningAttempts < 1 || !canExecute(m) || !c.sessionFits(record, m) {
			continue
		}
		if best == "" || tried[best] && !tried[m] || tried[best] == tried[m] && queue(m) < queue(best) {
			best = m
		}
	}
	return best
}

// followPreparation sends, polls, stops and ends the current preparation.
func (c *Controller) followPreparation(ctx context.Context, record *Record, statuses map[string]*MachineStatus) error {
	p := record.CurrentPreparation()
	machine := c.machine(p.Machine)
	now := c.Now()
	deadline := p.Placed.Add(preparation.Deadline + deadlineGrace)
	if machine == nil || statuses[p.Machine] == nil {
		if now.After(deadline.Add(finishAfterCancel)) {
			return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine was not reached")
		}
		return nil
	}
	var status preparation.Status
	var err error
	if !p.Accepted && record.CancelRequested {
		// A start that may have reached the host is stopped through the release.
		return c.endPreparation(record, PreparationCancelled, preparation.ReasonInfrastructure, "the request was cancelled")
	}
	if !p.Accepted && !statuses[p.Machine].Head {
		// The start is not sent again; the release stops a start that
		// reached the host.
		return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine is no longer a head")
	}
	if !p.Accepted {
		limit, stop := context.WithTimeout(ctx, callLimit)
		spec := preparation.Spec{Version: preparation.Version, Frontend: record.Frontend, Name: p.Name, Project: record.Request.Project,
			Commit: record.Request.Commit, Patch: record.Request.Patch, DeadlineSeconds: int(preparation.Deadline / time.Second)}
		if spec.Patch != "" {
			// The host derives the source from the patch object, which
			// must be there first.
			var held bool
			if held, err = machine.HasSource(limit, spec.Patch); err == nil && !held {
				err = machine.UploadSource(limit, spec.Patch, c.store.PatchPath(record.Request.RequestID))
			}
		}
		if err == nil {
			status, err = machine.Prepare(limit, spec)
		}
		stop()
		switch {
		case errors.Is(err, ErrStartRefused):
			// The machine never takes this spec, or the name is spent.
			return c.endPreparation(record, PreparationFailed, preparation.ReasonInfrastructure, "the machine refuses the preparation: "+err.Error())
		case errors.Is(err, ErrBusy):
			// The host has no free preparation place (429): wait for one,
			// up to the preparation's bound.
			if now.After(deadline) {
				return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine had no preparation place")
			}
			return nil
		case err != nil:
			// A lost answer: send it again, for deadlineGrace.
			if now.After(p.Placed.Add(deadlineGrace)) {
				return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine did not take the preparation: "+err.Error())
			}
			return nil
		}
		p.Accepted = true
		if err := c.store.Save(*record); err != nil {
			return err
		}
	} else {
		limit, stop := context.WithTimeout(ctx, callLimit)
		status, err = machine.Preparation(limit, p.Name)
		stop()
		switch {
		case errors.Is(err, os.ErrNotExist):
			return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine does not know the preparation")
		case err != nil:
			if now.After(deadline.Add(finishAfterCancel)) {
				return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the machine did not answer about the preparation: "+err.Error())
			}
			return nil
		}
	}
	if status.State != preparation.StateEnded || status.Result == nil {
		stopIt := record.CancelRequested || now.After(deadline)
		if stopIt && p.Cancelled.IsZero() {
			p.Cancelled = now.UTC()
			if err := c.store.Save(*record); err != nil {
				return err
			}
		}
		if !p.Cancelled.IsZero() {
			limit, stop := context.WithTimeout(ctx, callLimit)
			if err := machine.CancelPreparation(limit, p.Name); err != nil && !errors.Is(err, os.ErrNotExist) {
				c.log.Warn("cancel a preparation", "preparation", p.Name, "error", err)
			}
			stop()
			if now.After(p.Cancelled.Add(finishAfterCancel)) {
				return c.endPreparation(record, PreparationAbandoned, preparation.ReasonInfrastructure, "the preparation did not stop after its cancel")
			}
		}
		return nil
	}
	c.copyPreparationLog(ctx, machine, record, len(record.Preparations))
	r := status.Result
	switch r.State {
	case preparation.Succeeded:
		return c.prepared(record, *r)
	case preparation.Failed:
		reason := preparation.ReasonInfrastructure
		if r.Reason == preparation.ReasonSource {
			reason = preparation.ReasonSource
			if _, ok := c.config.Toolchains[r.Toolchain]; !ok && r.Toolchain != "" {
				record.Code, record.Toolchain = "toolchain_unsupported", r.Toolchain
			}
		}
		return c.endPreparation(record, PreparationFailed, reason, r.Message)
	}
	return c.endPreparation(record, PreparationCancelled, preparation.ReasonInfrastructure, "the preparation was cancelled")
}

// prepared records a verified source. The request's commit is its revision
// authority from here on: the source is that commit's pinned source.
func (c *Controller) prepared(record *Record, r preparation.Result) error {
	p := record.CurrentPreparation()
	p.Outcome, p.Ended, p.SourceSHA256, p.SourceBytes, p.Reused = PreparationSucceeded, c.Now().UTC(), r.SourceSHA256, r.SourceBytes, r.Reused
	if record.SourceSHA256 != "" && (r.SourceSHA256 != record.SourceSHA256 || r.FixedToolchain != record.FixedToolchain) {
		// An attempt may have run on the first source; another source would
		// make the request's results inconsistent.
		if err := c.store.AddPendingPreparationRelease(p.Name, p.Machine); err != nil {
			return err
		}
		record.State, record.Failure, record.Reason, record.Retryable, record.Ended = StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonSetup, true, c.Now().UTC()
		record.Error = "a new preparation gave another source than the first"
		return c.end(record)
	}
	entry, supported := c.config.Toolchains[r.Toolchain]
	if !supported {
		if err := c.store.AddPendingPreparationRelease(p.Name, p.Machine); err != nil {
			return err
		}
		record.Code, record.Toolchain = "toolchain_unsupported", r.Toolchain
		return c.failPreparation(record, preparation.ReasonSource, "unsupported toolchain: "+r.Toolchain)
	}
	if r.ToolchainSHA256 != entry.SHA256 || record.Toolchain != "" && (record.Toolchain != r.Toolchain || record.ToolchainSHA256 != entry.SHA256) {
		if err := c.store.AddPendingPreparationRelease(p.Name, p.Machine); err != nil {
			return err
		}
		return c.failPreparation(record, preparation.ReasonInfrastructure, "toolchain changed during the request")
	}
	record.Toolchain, record.CacheKey, record.ToolchainSHA256 = r.Toolchain, entry.CacheKey, entry.SHA256
	record.FixedToolchain = r.FixedToolchain
	record.SourceSHA256 = r.SourceSHA256
	record.Source = &Source{SHA256: r.SourceSHA256, Bytes: r.SourceBytes, Machine: p.Machine, Preparation: p.Name}
	record.State, record.BlockedReason = StateQueued, ""
	return c.store.Save(*record)
}

// endPreparation ends the current preparation without a source and decides
// the request: a source refusal is final; another failure takes another try.
func (c *Controller) endPreparation(record *Record, outcome, reason, text string) error {
	p := record.CurrentPreparation()
	p.Outcome, p.Reason, p.Error, p.Ended = outcome, reason, boundedText(text), c.Now().UTC()
	// The host keeps the record until its release; it releases nothing held.
	if err := c.store.AddPendingPreparationRelease(p.Name, p.Machine); err != nil {
		return err
	}
	switch {
	case record.CancelRequested:
		record.State, record.Ended, record.BlockedReason = StateCancelled, c.Now().UTC(), ""
		return c.end(record)
	case reason == preparation.ReasonSource:
		return c.failPreparation(record, preparation.ReasonSource, p.Error)
	case preparationTries(*record) >= c.config.MaxPreparationTries:
		return c.failPreparation(record, preparation.ReasonInfrastructure, p.Error)
	}
	record.State = StateQueued
	return c.store.Save(*record)
}

// failPreparation ends the request as a failed preparation. Only an
// infrastructure failure is retryable under a new name.
func (c *Controller) failPreparation(record *Record, reason, text string) error {
	record.State, record.Failure, record.Reason, record.Error, record.Ended = StateFailed, FailurePreparation, reason, text, c.Now().UTC()
	record.Retryable, record.BlockedReason = reason != preparation.ReasonSource, ""
	return c.end(record)
}

// revoke ends a request whose owner the current policy no longer allows. A
// running preparation is told to stop; its release follows.
func (c *Controller) revoke(record *Record) error {
	if p := record.CurrentPreparation(); p != nil {
		p.Outcome, p.Reason, p.Error, p.Ended = PreparationCancelled, preparation.ReasonInfrastructure, "the request was revoked", c.Now().UTC()
		if err := c.store.AddPendingPreparationRelease(p.Name, p.Machine); err != nil {
			return err
		}
	}
	record.State, record.Failure, record.Reason, record.Ended, record.BlockedReason = StateFailed, FailureAuthorization, "revoked", c.Now().UTC(), ""
	record.Error = "the policy no longer allows this request's owner to build its project"
	return c.end(record)
}

// end saves a request that has ended, after it queued the release of its
// source. The release waits until no cache work of the request needs it.
func (c *Controller) end(record *Record) error {
	if err := c.releaseSource(record); err != nil {
		return err
	}
	return c.store.Save(*record)
}

// releaseSource queues the release of the request's source preparation.
func (c *Controller) releaseSource(record *Record) error {
	if record.Source == nil {
		return nil
	}
	return c.store.AddPendingPreparationRelease(record.Source.Preparation, record.Source.Machine)
}

// preparationTries counts the preparations of a request that count against
// MaxPreparationTries: a source given up because its machine drains or for an
// idle head is no try.
func preparationTries(record Record) int {
	tries := 0
	for _, p := range record.Preparations {
		if !p.Drained && !p.Moved {
			tries++
		}
	}
	return tries
}

// heldSources counts, on each machine, the waiting requests whose prepared
// source it holds.
func heldSources(active []Record) map[string]int {
	held := map[string]int{}
	for _, r := range active {
		if r.Current() == nil && r.Source != nil {
			held[r.Source.Machine]++
		}
	}
	return held
}

// moveSource gives up the prepared source of a waiting request: the next
// preparation prepares it again (prepare checks that the digest stays the
// same), and the old one is released. The caller saves the record.
func (c *Controller) moveSource(record *Record, reason string) error {
	if err := c.releaseSource(record); err != nil {
		return err
	}
	record.Source, record.BlockedReason = nil, reason
	return nil
}

// copyPreparationLog keeps the bounded diagnostic of an ended preparation in
// the store, so that the request's log answers without the machine.
func (c *Controller) copyPreparationLog(ctx context.Context, machine Machine, record *Record, number int) {
	path := c.store.PreparationLogPath(record.Request.RequestID, number)
	if _, err := os.Stat(path); err == nil {
		return
	}
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	var log bytes.Buffer
	if err := machine.PreparationLog(limit, record.Preparations[number-1].Name, &log); err != nil {
		c.log.Warn("copy a preparation log", "preparation", record.Preparations[number-1].Name, "error", err)
		return
	}
	data := log.Bytes()
	if len(data) > maxPreparationLog {
		data = data[len(data)-maxPreparationLog:]
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err == nil {
		if err := writeFile(path, data); err != nil {
			c.log.Warn("store a preparation log", "preparation", record.Preparations[number-1].Name, "error", err)
		}
	}
}

// releasePreparations releases the preparations whose source no request
// needs any more, on the machines that answer. A request's current source
// stays while the request runs or has cache work.
func (c *Controller) releasePreparations(ctx context.Context, statuses map[string]*MachineStatus) error {
	pending, err := c.store.PendingPreparationReleases()
	if err != nil {
		return err
	}
	// down holds the machines whose release call got no HTTP answer in this
	// step; their other marks wait for the next step.
	down := map[string]bool{}
	for _, release := range pending {
		name, machineName := release.Attempt, release.Machine
		machine := c.machine(machineName)
		if machine == nil || statuses[machineName] == nil || down[machineName] {
			continue
		}
		if i := strings.LastIndex(name, "-p"); i > 0 {
			if record, err := c.store.Load(name[:i]); err == nil {
				if s := record.Source; s != nil && s.Preparation == name && (!record.Terminal() || cacheNeedsFollow(record)) {
					continue
				}
				if p := record.CurrentPreparation(); p != nil && p.Name == name {
					continue
				}
			}
		}
		limit, stop := context.WithTimeout(ctx, callLimit)
		err := machine.ReleasePreparation(limit, name)
		stop()
		if err != nil {
			c.log.Warn("release a preparation", "preparation", name, "machine", machineName, "error", err)
			if _, ok := errors.AsType[*hostservice.StatusError](err); !ok {
				// No answer: no cancel, and no other call to this machine now.
				down[machineName] = true
				continue
			}
			// The host refused, for example because the preparation still
			// runs: it is told to stop.
			limit, stop := context.WithTimeout(ctx, callLimit)
			if e := machine.CancelPreparation(limit, name); e != nil && !errors.Is(e, os.ErrNotExist) {
				c.log.Warn("cancel a preparation before its release", "preparation", name, "error", e)
			}
			stop()
			continue
		}
		if err := c.store.RemovePendingPreparationRelease(release); err != nil {
			return err
		}
	}
	return nil
}

func hasSource(ctx context.Context, machine Machine, digest string) (bool, error) {
	if machine == nil {
		return false, fmt.Errorf("the machine is not configured")
	}
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	return machine.HasSource(limit, digest)
}

// boundedText keeps a diagnostic short; it is shown to the request's owner.
func boundedText(s string) string {
	if len(s) > 1024 {
		s = s[:1024]
	}
	return strings.ToValidUTF8(s, "")
}
