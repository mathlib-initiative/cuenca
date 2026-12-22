package cacheservice

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"
)

const (
	// One pass makes at most releaseCalls host cleanup calls and
	// releaseChecks controller reads, and starts no host call after
	// releaseCallTime. A slow host therefore delays the finalization loop by
	// at most releaseCallTime plus one call (Cleanup timeout).
	releaseCalls    = 4
	releaseChecks   = 8
	releaseCallTime = 15 * time.Second
)

// hostRelease is the stored progress of one host's outbox release.
type hostRelease struct {
	Complete bool   `json:"complete"`
	Blocked  string `json:"blocked,omitempty"`
	Error    string `json:"error,omitempty"`
	// down: the host was unreachable or busy, so no other journal asks it in
	// this pass. A refusal of this one build leaves the host available.
	down bool
}

// settled: the host released the build, or it can never do so here.
func (h hostRelease) settled() bool { return h.Complete || h.Blocked == "enrollment_changed" }

// releaseBudget is the work of one pass. down holds the hosts whose call
// failed in this pass; they are not asked again until the next pass.
type releaseBudget struct {
	calls, checks int
	deadline      time.Time
	down          map[string]bool
}

func (b *releaseBudget) check() bool {
	if b.checks == 0 {
		return false
	}
	b.checks--
	return true
}

func (b *releaseBudget) call() bool {
	if b.calls == 0 || !time.Now().Before(b.deadline) {
		return false
	}
	b.calls--
	return true
}

func (b *releaseBudget) spent() bool {
	return b.checks == 0 && (b.calls == 0 || !time.Now().Before(b.deadline))
}

// releasePass releases outbox copies and removes old journals. For a journal
// with an acknowledgment it confirms a lost controller answer; for a confirmed
// one it asks each frozen host installation to release the build's outbox
// copies; and it removes a released journal once the controller no longer has
// its request.
//
// Work is bounded per pass. The pass starts at releaseFrom, the first
// journal that the previous pass could not serve for lack of budget, and
// wraps around, so every journal is reached. Within a journal every
// unsettled host is asked, so a busy head does not hide its workers; a host
// that is unreachable or busy is skipped for the rest of the pass. The cursor lives in
// memory; a restart starts from the first name, which is harmless.
func (s *Service) releasePass(ctx context.Context) {
	entries, err := os.ReadDir(s.journals)
	if err != nil {
		s.log.Warn("publication journals unavailable", "error", err.Error())
		return
	}
	var names []string
	present := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() && namePattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
			present[entry.Name()] = true
		}
	}
	for name := range s.releaseHosts {
		if !present[name] {
			delete(s.releaseHosts, name)
		}
	}
	if i := slices.IndexFunc(names, func(n string) bool { return n >= s.releaseFrom }); i > 0 {
		names = append(names[i:], names[:i]...)
	}
	budget := &releaseBudget{calls: releaseCalls, checks: releaseChecks, deadline: time.Now().Add(releaseCallTime),
		down: map[string]bool{}}
	denied := ""
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		if !s.releaseJournal(ctx, name, budget) && denied == "" {
			denied = name
		}
		if denied != "" && budget.spent() {
			break
		}
	}
	s.releaseFrom = denied
}

// releaseJournal does the work that one journal needs now. It reports false
// when the budget denied some of it.
func (s *Service) releaseJournal(ctx context.Context, name string, budget *releaseBudget) bool {
	dir := s.journal(name)
	var a authority
	jobBytes, err := readPlain(filepath.Join(dir, "job.json"), 1<<20)
	if err != nil || json.Unmarshal(jobBytes, &a) != nil || a.Attempt != name {
		return true
	}
	if !exists(filepath.Join(dir, "ack.json")) || !exists(filepath.Join(dir, "done")) {
		if !budget.check() {
			return false
		}
		s.settleUnfinished(ctx, a, dir)
		return true
	}
	ackBytes, err := readPlain(filepath.Join(dir, "ack.json"), 1<<16)
	if err != nil {
		return true
	}
	progress := map[string]hostRelease{}
	_ = readJSON(filepath.Join(dir, "released.json"), 1<<20, &progress)
	served, settled, changed := true, true, false
	var hosts []string
	seen := map[string]bool{}
	for _, host := range append([]string{a.Machine}, a.Workers...) {
		if !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
	}
	// Start at the first host that the budget denied in an earlier pass, so
	// hosts that fail every pass cannot keep the later ones from their turn.
	start := s.releaseHosts[name] % len(hosts)
	firstDenied := -1
	for i := range hosts {
		index := (start + i) % len(hosts)
		host := hosts[index]
		if progress[host].settled() {
			continue
		}
		var result hostRelease
		if current, ok := s.config.Hosts[host]; !ok || a.Hosts[host] == "" || current.InstanceID != a.Hosts[host] {
			// That installation is gone; its outbox went with it. No call.
			result = hostRelease{Blocked: "enrollment_changed"}
		} else if budget.down[host] {
			settled = false
			continue
		} else if !budget.call() {
			served, settled = false, false
			if firstDenied < 0 {
				firstDenied = index
			}
			continue
		} else {
			result = s.releaseHost(ctx, a, host, digest(jobBytes), digest(ackBytes))
			if result.down {
				budget.down[host] = true
			}
		}
		progress[host], changed = result, true
		settled = settled && result.settled()
	}
	if firstDenied >= 0 {
		if s.releaseHosts == nil {
			s.releaseHosts = map[string]int{}
		}
		s.releaseHosts[name] = firstDenied
	} else {
		delete(s.releaseHosts, name)
	}
	if changed {
		if err := writeAtomic(filepath.Join(dir, "released.json"), encodeJSON(progress), 0o600); err != nil {
			s.log.Warn("release progress not saved", "attempt", name, "error", err.Error())
		}
	}
	if !settled {
		return served
	}
	if !budget.check() {
		return false
	}
	s.retire(ctx, a, dir)
	return served
}

// releaseHost asks one host, as the installation frozen at the first pass,
// to release the build.
func (s *Service) releaseHost(ctx context.Context, a authority, host, authoritySHA, ackSHA string) hostRelease {
	frozen := a.Hosts[host]
	raw, err := s.hosts.Cleanup(ctx, host, a.CacheKey, a.Attempt, CleanupItem{AuthoritySHA256: authoritySHA, AckSHA256: ackSHA, InstanceID: frozen})
	if err != nil {
		down := errors.Is(err, ErrBusy) || errors.Is(err, ErrUnreachable)
		if !errors.Is(err, ErrBusy) {
			s.log.Warn("native cache outbox cleanup deferred", "host", host, "error", err.Error())
		}
		if down {
			return hostRelease{Error: "unavailable", down: true}
		}
		return hostRelease{Error: "refused"}
	}
	var answer struct {
		AttemptID       string `json:"attempt_id"`
		AuthoritySHA256 string `json:"authority_sha256"`
		AckSHA256       string `json:"ack_sha256"`
		InstanceID      string `json:"instance_id"`
		Complete        bool   `json:"complete"`
		Blocked         string `json:"blocked"`
	}
	if json.Unmarshal(raw, &answer) != nil || answer.AttemptID != a.Attempt || answer.AuthoritySHA256 != authoritySHA ||
		answer.AckSHA256 != ackSHA || answer.InstanceID != frozen {
		return hostRelease{Error: "answer differs"}
	}
	if answer.Blocked != "" {
		s.log.Warn("native cache outbox cleanup blocked", "host", host, "reason", answer.Blocked)
		return hostRelease{Blocked: answer.Blocked}
	}
	return hostRelease{Complete: answer.Complete}
}

// settleUnfinished handles a journal without a confirmed acknowledgment. A
// lost answer of an accepted acknowledgment is confirmed from the record;
// a journal whose request the controller no longer has is removed.
func (s *Service) settleUnfinished(ctx context.Context, a authority, dir string) {
	record, err := s.controller.Record(ctx, a.RequestID)
	if errors.Is(err, ErrRequestGone) {
		s.remove(dir)
		return
	}
	if err != nil || !exists(filepath.Join(dir, "ack.json")) {
		return
	}
	var answer ack
	if readJSON(filepath.Join(dir, "ack.json"), 1<<16, &answer) != nil {
		return
	}
	if c := record.Cache; c != nil && c.State == "published" && c.Ack != nil && reflect.DeepEqual(*c.Ack, s.controllerAck(a, answer)) {
		_ = writeAtomic(filepath.Join(dir, "done"), []byte("1\n"), 0o600)
	}
}

// retire removes a released journal when the controller no longer has the
// request; until then the journal answers client exports.
func (s *Service) retire(ctx context.Context, a authority, dir string) {
	if _, err := s.controller.Record(ctx, a.RequestID); errors.Is(err, ErrRequestGone) {
		s.remove(dir)
	}
}

func (s *Service) remove(dir string) {
	delete(s.releaseHosts, filepath.Base(dir))
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	if err := os.RemoveAll(dir); err != nil {
		s.log.Warn("publication journal not removed", "journal", filepath.Base(dir), "error", err.Error())
	}
}
