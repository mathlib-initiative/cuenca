package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
)

// A build session keeps the head workspace of one user's builds of a project
// between those builds, so that each build compiles only what changed since
// the previous one. The controller owns the session record; the head owns its
// state: the last good state, a template in the session's scope, and the live
// workspace that the template was sealed from (workspace takeLive). Each build
// of a session is an ordinary request with Request.Session, and it never
// publishes.
//
// The controller keeps these rules:
//
//   - One build of a session runs at a time. A build of a session is placed
//     only after the earlier builds of the session have ended and their
//     heads were released; that release seals the next state.
//   - A session's builds are prepared and run on the machine that holds its
//     state (Session.Machine); a machine holds at most MaxSessionsPerHead.
//   - A session closes on request, after SessionIdle without a call or a
//     build, and after SessionLifetime. Its builds are cancelled, and its
//     machines delete its state.

// The states of a session.
const (
	SessionOpen    = "open"
	SessionClosing = "closing"
	SessionClosed  = "closed"
)

// The limits of sessions.
const (
	SessionIdle        = 30 * time.Minute
	SessionLifetime    = 8 * time.Hour
	MaxSessionsPerHead = 4
	// maxSessions bounds the session records that the controller reads in
	// one step, closed ones included.
	maxSessions = 1024
	// maxOwnerSessions is the part of maxSessions that one owner can use.
	maxOwnerSessions = 128
	// MaxListedSessions bounds the reply of ListSessions.
	MaxListedSessions = 100
)

// The reasons of a request that the controller cancelled (Record.Reason). A
// cancellation by the owner has no reason.
const (
	// CancelSuperseded: a newer build of the session superseded it.
	CancelSuperseded = "superseded"
	// CancelSessionClosed: its session closed.
	CancelSessionClosed = "session_closed"
)

// ErrSessionBusy: a submission to a session whose earlier build has not
// ended, without supersede.
var ErrSessionBusy = errors.New("the session has a build that has not ended")

// ErrSessionLimit: the caller already has an open session of the project.
var ErrSessionLimit = errors.New("the caller already has an open session of this project")

// Session is the controller's record of a build session.
type Session struct {
	// The session keeps its frontend across policy changes and restarts.
	Frontend frontend.Name `json:"frontend,omitempty"`
	ID       string        `json:"session_id"`
	Project  string        `json:"project"`
	// Principal and Owner are the caller that opened it; only that caller
	// uses it.
	Principal string    `json:"principal"`
	Owner     string    `json:"owner"`
	State     string    `json:"state"`
	Opened    time.Time `json:"opened"`
	// Used is the time of the last call of its owner.
	Used time.Time `json:"used"`
	// Closing is when it began to close; Closed when it ended. Reason says
	// why: "closed", "idle" or "lifetime".
	Closing time.Time `json:"closing,omitzero"`
	Closed  time.Time `json:"closed,omitzero"`
	Reason  string    `json:"reason,omitempty"`
	// Machine holds the state of the session; empty before the preparation
	// of its first build and after the loss of that machine. Machines lists every
	// machine that may hold state of the session; a closing session deletes
	// it there.
	Machine  string   `json:"machine,omitempty"`
	Machines []string `json:"machines,omitempty"`
	// Requests are the session's builds that have not ended or not been
	// released, in the order of submission; the last is the newest build.
	Requests []string `json:"requests,omitempty"`
	// Builds counts the builds that joined the session.
	Builds int `json:"builds,omitempty"`
}

// latest returns the newest build of the session, or "".
func (v Session) latest() string {
	if len(v.Requests) == 0 {
		return ""
	}
	return v.Requests[len(v.Requests)-1]
}

func (s *Store) sessionFile(id string) string {
	return filepath.Join(s.root, "sessions", id+".json")
}

// LoadSession reads a session record; os.ErrNotExist when there is none.
func (s *Store) LoadSession(id string) (Session, error) {
	var v Session
	if !requestName.MatchString(id) {
		return v, os.ErrNotExist
	}
	f, err := os.Open(s.sessionFile(id))
	if err != nil {
		return v, err
	}
	defer f.Close()
	if err := buildcontext.Decode(f, &v); err != nil {
		return v, fmt.Errorf("session %s: %w", id, err)
	}
	v.Frontend = v.Frontend.Effective()
	if v.ID != id {
		return v, fmt.Errorf("session %s: the record names %s", id, v.ID)
	}
	return v, nil
}

// SaveSession replaces a session record.
func (s *Store) SaveSession(v Session) error {
	if !requestName.MatchString(v.ID) {
		return fmt.Errorf("invalid session name")
	}
	if err := os.MkdirAll(filepath.Join(s.root, "sessions"), 0700); err != nil {
		return err
	}
	return writeJSON(s.sessionFile(v.ID), v)
}

// RemoveSession removes a session record.
func (s *Store) RemoveSession(id string) error {
	err := os.Remove(s.sessionFile(id))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Sessions reads every session record, in the order of their names. A
// record that cannot be read is named in damaged.
func (s *Store) Sessions() (sessions []Session, damaged []string, err error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "sessions"))
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !requestName.MatchString(id) {
			continue
		}
		if len(sessions)+len(damaged) >= maxSessions {
			return sessions, damaged, fmt.Errorf("more than %d session records", maxSessions)
		}
		v, err := s.LoadSession(id)
		if err != nil {
			damaged = append(damaged, id)
			continue
		}
		sessions = append(sessions, v)
	}
	return sessions, damaged, nil
}

// SessionStatus is the public view of a session.
type SessionStatus struct {
	SessionID string `json:"session_id"`
	Project   string `json:"project"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	// Request is the newest build of the session, and RequestState its
	// state; both are absent before the first build.
	Request      string `json:"request,omitempty"`
	RequestState string `json:"request_state,omitempty"`
	// Builds counts the builds that joined the session.
	Builds int       `json:"builds"`
	Opened time.Time `json:"opened"`
	Used   time.Time `json:"used"`
	// IdleExpiresAt is when an open session closes without a call or a
	// build: SessionIdle after the later of Used and the end of the newest
	// build (the rule of stepSession). It is absent while a build of the
	// session has not ended, and for a session that is not open.
	IdleExpiresAt *time.Time `json:"idle_expires_at,omitempty"`
	// ExpiresAt is the end of the session's lifetime.
	ExpiresAt time.Time `json:"expires_at"`
}

// sessionStatus makes the public view of a session. It reads the records of
// the session's builds that have not been released, which are few.
func (c *Controller) sessionStatus(v Session) SessionStatus {
	s := SessionStatus{SessionID: v.ID, Project: v.Project, State: v.State, Reason: v.Reason, Request: v.latest(), Builds: v.Builds,
		Opened: v.Opened, Used: v.Used, ExpiresAt: v.Opened.Add(SessionLifetime)}
	busy, idleSince := false, v.Used
	for i, name := range v.Requests {
		record, err := c.store.Load(name)
		if err != nil {
			continue
		}
		newest := i == len(v.Requests)-1
		if newest {
			s.RequestState = record.State
		}
		if !record.Terminal() {
			busy = true
		} else if newest && record.Ended.After(idleSince) {
			idleSince = record.Ended
		}
	}
	if v.State == SessionOpen && !busy {
		at := idleSince.Add(SessionIdle)
		s.IdleExpiresAt = &at
	}
	return s
}

// ListSessions returns the caller's sessions, closed ones included until
// their records are removed, the newest first by the time of the open, at
// most MaxListedSessions. It does not count as a call: it does not move the idle
// limit. It reads every session record, as OpenSession does; the store
// keeps at most maxSessions of them.
func (c *Controller) ListSessions(caller identity.Caller) ([]SessionStatus, error) {
	all, _, err := c.store.Sessions()
	if err != nil {
		return nil, err
	}
	var own []Session
	for _, v := range all {
		if caller.MayRead(v.Principal, v.Owner, v.Project) {
			own = append(own, v)
		}
	}
	sort.Slice(own, func(i, j int) bool {
		if !own[i].Opened.Equal(own[j].Opened) {
			return own[i].Opened.After(own[j].Opened)
		}
		return own[i].ID < own[j].ID
	})
	list := []SessionStatus{}
	for _, v := range own[:min(len(own), MaxListedSessions)] {
		list = append(list, c.sessionStatus(v))
	}
	return list, nil
}

// OpenSession opens a session of a project for the caller. The second value
// is false when the caller had opened it already. A closed session's name is
// not used again. A refusal is a *Refusal (refusal.go).
func (c *Controller) OpenSession(caller identity.Caller, id, project string) (Session, bool, error) {
	if !requestName.MatchString(id) {
		return Session{}, false, invalidRequest("session_id must match %s", requestName)
	}
	if !projectName.MatchString(project) {
		return Session{}, false, invalidRequest("project must match %s", projectName)
	}
	cfg, ok := c.config.Projects[project]
	if !ok {
		return Session{}, false, invalidRequest("unknown project %s", project)
	}
	if !caller.MayBuildPatches() {
		return Session{}, false, loginRequired()
	}
	if err := caller.AuthorizeSession(project); err != nil {
		return Session{}, false, forbidden()
	}
	c.sessions.Lock()
	defer c.sessions.Unlock()
	now := c.Now().UTC()
	if v, err := c.store.LoadSession(id); err == nil {
		switch {
		case v.Principal != caller.Principal || v.Owner != caller.Owner:
			return Session{}, false, refuse(ErrConflict, http.StatusConflict, CodeSessionNameInUse,
				fmt.Sprintf("the session name %s is not available; choose a new name", id))
		case v.State != SessionOpen:
			return Session{}, false, sessionEnded(v)
		case v.Project != project:
			return Session{}, false, sessionProject(v)
		}
		v.Used = now
		return v, false, c.store.SaveSession(v)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Session{}, false, err
	}
	all, damaged, err := c.store.Sessions()
	if err != nil {
		return Session{}, false, err
	}
	// An open session of the project refuses a new one. A closing one
	// refuses it until the close ends: the caller can only wait.
	var closing *Session
	for _, v := range all {
		if v.State == SessionClosed || v.Principal != caller.Principal || v.Owner != caller.Owner || v.Project != project {
			continue
		}
		if v.State != SessionOpen {
			closing = &v
			continue
		}
		r := refuse(ErrSessionLimit, http.StatusConflict, CodeSessionLimit, fmt.Sprintf("you already have an open session of project %s: %s", project, v.ID))
		r.SessionID = v.ID
		return Session{}, false, r
	}
	if closing != nil {
		return Session{}, false, sessionClosing(*closing, false)
	}
	if err := c.reserveSession(caller, all, len(damaged), now); err != nil {
		return Session{}, false, err
	}
	v := Session{ID: id, Project: project, Frontend: cfg.Frontend, Principal: caller.Principal, Owner: caller.Owner, State: SessionOpen, Opened: now, Used: now}
	if err := c.store.SaveSession(v); err != nil {
		return Session{}, false, err
	}
	c.log.Info("session opened", "session", id, "project", project)
	return v, true, nil
}

// reserveSession keeps the store within maxSessions records and the caller
// within its share of them. A caller at its share gives up its oldest closed
// record, and a full store gives up the oldest one of any owner. reserveSession
// removes only a session that has been closed for longer than SessionLifetime:
// the machines have then deleted all state of that name.
func (c *Controller) reserveSession(caller identity.Caller, all []Session, damaged int, now time.Time) error {
	own := slices.DeleteFunc(slices.Clone(all), func(v Session) bool {
		return v.Principal != caller.Principal || v.Owner != caller.Owner
	})
	candidates, refusal := own, tooManySessions()
	if len(own) < maxOwnerSessions {
		if len(all)+damaged < maxSessions {
			return nil
		}
		candidates, refusal = all, refuse(ErrBusy, http.StatusTooManyRequests, CodeBusy, textBusy)
	}
	oldest := Session{Closed: now.Add(-SessionLifetime)}
	for _, v := range candidates {
		if v.State == SessionClosed && v.Closed.Before(oldest.Closed) {
			oldest = v
		}
	}
	if oldest.ID == "" {
		return refusal
	}
	return c.store.RemoveSession(oldest.ID)
}

// GetSession returns a session to its owner and counts as a call.
func (c *Controller) GetSession(caller identity.Caller, id string) (Session, error) {
	c.sessions.Lock()
	defer c.sessions.Unlock()
	v, err := c.ownSession(caller, id)
	if err != nil || v.State != SessionOpen {
		return v, err
	}
	v.Used = c.Now().UTC()
	return v, c.store.SaveSession(v)
}

// CloseSession closes a session of the caller. Its builds are cancelled, and
// its machines delete its state.
func (c *Controller) CloseSession(caller identity.Caller, id string) (Session, error) {
	c.sessions.Lock()
	defer c.sessions.Unlock()
	v, err := c.ownSession(caller, id)
	if err != nil || v.State != SessionOpen {
		return v, err
	}
	c.beginClose(&v, "closed")
	if err := c.store.SaveSession(v); err != nil {
		return v, err
	}
	c.signal()
	return v, nil
}

// ownSession loads a session of the caller; another caller learns nothing
// of it (sessionUnknown). The caller holds c.sessions.
func (c *Controller) ownSession(caller identity.Caller, id string) (Session, error) {
	v, err := c.store.LoadSession(id)
	if errors.Is(err, os.ErrNotExist) || err == nil && !caller.MayRead(v.Principal, v.Owner, v.Project) {
		return Session{}, sessionUnknown(id)
	}
	return v, err
}

func (c *Controller) beginClose(v *Session, reason string) {
	v.State, v.Reason, v.Closing = SessionClosing, reason, c.Now().UTC()
	c.log.Info("session closing", "session", v.ID, "reason", reason)
}

// joinSession admits a new request of the caller to its session, under
// c.sessions: the session is open and the caller's, of the request's project
// and toolchain, and its newest build has ended unless the request
// supersedes it. The session's step cancels a superseded build. record is the
// request's new record; commit adds the request to the session after the
// store took it.
func (c *Controller) joinSession(caller identity.Caller, record *Record) (commit func() error, err error) {
	r := record.Request
	v, err := c.store.LoadSession(r.Session)
	if errors.Is(err, os.ErrNotExist) || err == nil && (v.Principal != caller.Principal || v.Owner != caller.Owner) {
		return nil, sessionUnknown(r.Session)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case v.State == SessionClosing:
		return nil, sessionClosing(v, true)
	case v.State != SessionOpen:
		return nil, sessionEnded(v)
	case v.Project != r.Project:
		return nil, sessionProject(v)
	}
	if latest := v.latest(); latest != "" && !r.Supersede {
		if record, err := c.store.Load(latest); err == nil && !record.Terminal() {
			return nil, refuse(ErrSessionBusy, http.StatusConflict, CodeSessionBusy,
				fmt.Sprintf("session %s has a build that has not ended (%s); submit with supersede to cancel it", v.ID, latest))
		}
	}
	record.Frontend = v.Frontend
	return func() error {
		v.Requests = append(v.Requests, r.RequestID)
		v.Builds++
		v.Used = c.Now().UTC()
		c.signal()
		return c.store.SaveSession(v)
	}, nil
}

// sessionOf returns the session of a request, or nil for a request without
// one or whose session record cannot be read.
func (c *Controller) sessionOf(r Request) *Session {
	if r.Session == "" {
		return nil
	}
	v, err := c.store.LoadSession(r.Session)
	if err != nil {
		return nil
	}
	return &v
}

// sessionFits reports whether machine m may prepare and run a request: any
// machine for a request without a session; for a session's request the
// session's machine (Session.Machine, which pinSession records), or a
// machine with fewer than MaxSessionsPerHead sessions.
func (c *Controller) sessionFits(record Record, m string) bool {
	v := c.sessionOf(record.Request)
	if v == nil {
		return true
	}
	if v.Machine != "" {
		return m == v.Machine
	}
	all, _, _ := c.store.Sessions()
	held := 0
	for _, other := range all {
		if other.ID != v.ID && other.State != SessionClosed && other.Machine == m {
			held++
		}
	}
	return held < MaxSessionsPerHead
}

// pinSession makes m the machine of a session whose build is prepared on m,
// before the preparation is recorded. sessionFits then counts the session on
// m from this moment, also in the same step. The caller holds the request's
// lock.
func (c *Controller) pinSession(r Request, m string) error {
	if r.Session == "" {
		return nil
	}
	c.sessions.Lock()
	defer c.sessions.Unlock()
	v, err := c.store.LoadSession(r.Session)
	if errors.Is(err, os.ErrNotExist) || err == nil && (v.State != SessionOpen || v.Machine == m) {
		return nil
	}
	if err != nil {
		return err
	}
	v.Machine = m
	return c.store.SaveSession(v)
}

// sessionWaits reports whether a session's request must wait for its
// placement: an earlier build of the session has not ended, or its release
// on the session's machine, which seals the state that this build starts
// from, has not happened. A release on another machine seals nothing that
// this build uses, so a session that left a lost machine does not wait for
// it.
func (c *Controller) sessionWaits(record Record, pending []PendingRelease) bool {
	v := c.sessionOf(record.Request)
	if v == nil {
		return false
	}
	self := record.Request.RequestID
	for _, name := range v.Requests {
		if name == self {
			continue
		}
		if other, err := c.store.Load(name); err == nil && !other.Terminal() {
			return true
		}
	}
	for _, p := range pending {
		if name := attemptRequest(p.Attempt); p.Machine == v.Machine && name != self && slices.Contains(v.Requests, name) {
			return true
		}
	}
	return false
}

// attemptRequest returns the request of an attempt <request>-a<number>.
func attemptRequest(attempt string) string {
	if i := strings.LastIndex(attempt, "-a"); i > 0 {
		return attempt[:i]
	}
	return ""
}

// buildMachine returns the machine whose head holds, or will hold, the state
// of a build: that of its newest attempt, else of its newest preparation.
func buildMachine(record Record) string {
	if n := len(record.Attempts); n > 0 {
		return record.Attempts[n-1].Machine
	}
	if n := len(record.Preparations); n > 0 {
		return record.Preparations[n-1].Machine
	}
	return ""
}

// sessionMachines is the session machine interface: a machine whose host
// deletes the state of a session.
type sessionMachine interface {
	DeleteSession(ctx context.Context, id string) error
}

// stepSessions applies the session rules once: it cancels superseded builds,
// records the session's machine, closes idle and old sessions, deletes the
// state of closing sessions on their machines, and removes closed records
// after the request retention.
func (c *Controller) stepSessions(ctx context.Context, statuses map[string]*MachineStatus) error {
	all, damaged, err := c.store.Sessions()
	var failures []error
	if err != nil {
		failures = append(failures, err)
	}
	for _, id := range damaged {
		failures = append(failures, fmt.Errorf("session %s: its record cannot be read", id))
	}
	pending, err := c.store.PendingReleases()
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, v := range all {
		if err := c.stepSession(ctx, v.ID, statuses, pending); err != nil {
			failures = append(failures, fmt.Errorf("session %s: %w", v.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (c *Controller) stepSession(ctx context.Context, id string, statuses map[string]*MachineStatus, pending []PendingRelease) error {
	c.sessions.Lock()
	v, err := c.store.LoadSession(id)
	if err != nil {
		c.sessions.Unlock()
		return err
	}
	now := c.Now().UTC()
	if v.State == SessionClosed {
		// The lock covers the removal: the name can be opened again at once.
		defer c.sessions.Unlock()
		// The name stays taken for at least SessionLifetime: a machine that
		// was away at the close can hold state of the session for that long.
		if now.Sub(v.Closed) > max(time.Duration(c.config.RequestRetentionSeconds)*time.Second, SessionLifetime) {
			return c.store.RemoveSession(id)
		}
		return nil
	}
	// The session's builds: the newest one, and older ones that have not
	// ended (superseded) or not been released. cancel maps a build that the
	// controller cancels to the reason.
	cancel := map[string]string{}
	var kept []string
	busy, released := false, true
	idleSince := v.Used
	for i, name := range v.Requests {
		record, err := c.store.Load(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		newest := i == len(v.Requests)-1
		if err == nil && !record.Terminal() {
			busy = true
			switch {
			case record.CancelRequested:
			case v.State != SessionOpen:
				cancel[name] = CancelSessionClosed
			case !newest:
				cancel[name] = CancelSuperseded
			}
		}
		if err == nil && record.Terminal() && newest && record.Ended.After(idleSince) {
			idleSince = record.Ended
		}
		held := err != nil || !record.Terminal()
		for _, p := range pending {
			if attemptRequest(p.Attempt) == name {
				held, released = true, false
			}
		}
		if err == nil {
			for _, a := range record.Attempts {
				if !slices.Contains(v.Machines, a.Machine) {
					v.Machines = append(v.Machines, a.Machine)
				}
			}
			// The machine of the newest build holds the next state.
			if m := buildMachine(record); newest && m != "" && v.State == SessionOpen {
				v.Machine = m
			}
		}
		if held || newest {
			kept = append(kept, name)
		}
	}
	v.Requests = kept
	if v.State == SessionOpen {
		switch {
		case now.Sub(v.Opened) > SessionLifetime:
			c.beginClose(&v, "lifetime")
		case !busy && now.Sub(idleSince) > SessionIdle:
			c.beginClose(&v, "idle")
		}
		if v.State != SessionOpen {
			for _, name := range v.Requests {
				if _, ok := cancel[name]; ok {
					continue
				}
				if record, err := c.store.Load(name); err == nil && !record.Terminal() && !record.CancelRequested {
					cancel[name] = CancelSessionClosed
				}
			}
		}
	}
	// A machine that is gone, drains, is unfit or is no longer a head no
	// longer holds the session: the next build starts on another machine,
	// from a trusted template. The old machine deletes the state when it is
	// back, or its age rule does.
	if m := v.Machine; m != "" {
		s := statuses[m]
		if c.machine(m) == nil || s == nil && c.unreachableLonger(m) || s != nil && (s.Draining || s.Unfit != "" || !s.Head) {
			c.log.Info("session leaves its machine", "session", id, "machine", m)
			v.Machine = ""
		}
	}
	err = c.store.SaveSession(v)
	c.sessions.Unlock()
	if err != nil {
		return err
	}
	var failures []error
	for name, reason := range cancel {
		if err := c.cancelRequest(name, reason); err != nil {
			failures = append(failures, err)
		}
	}
	// A release that cannot happen (its machine left the configuration)
	// holds the close for SessionLifetime at most; the host's age rule
	// removes the state then.
	if v.State == SessionClosing && (!busy && released || now.Sub(v.Closing) > SessionLifetime) {
		failures = append(failures, c.deleteSessionState(ctx, id, statuses))
	}
	return errors.Join(failures...)
}

// deleteSessionState asks each machine of a closing session to delete its
// state, and closes the session when none is left. A machine that is not
// configured is skipped; one that does not answer is asked again, up to
// SessionLifetime after the close began, after which its age rule does it.
func (c *Controller) deleteSessionState(ctx context.Context, id string, statuses map[string]*MachineStatus) error {
	c.sessions.Lock()
	defer c.sessions.Unlock()
	v, err := c.store.LoadSession(id)
	if err != nil || v.State != SessionClosing {
		return err
	}
	var left []string
	var failed error
	for _, name := range v.Machines {
		machine := c.machine(name)
		if machine == nil {
			continue
		}
		deleter, ok := machine.(sessionMachine)
		if !ok {
			continue
		}
		if statuses[name] == nil {
			left = append(left, name)
			continue
		}
		limit, stop := context.WithTimeout(ctx, callLimit)
		err := deleter.DeleteSession(limit, id)
		stop()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, fmt.Errorf("delete the state on %s: %w", name, err))
			left = append(left, name)
		}
	}
	v.Machines = left
	if len(left) == 0 || c.Now().Sub(v.Closing) > SessionLifetime {
		v.State, v.Closed, v.Machine, v.Machines = SessionClosed, c.Now().UTC(), "", nil
		c.log.Info("session closed", "session", id, "reason", v.Reason)
	}
	return errors.Join(failed, c.store.SaveSession(v))
}

// cancelRequest asks for the end of a request for the controller, and
// records the reason (CancelSuperseded, CancelSessionClosed) in Record.Reason.
// The reason stays when the request ends as cancelled (decide).
func (c *Controller) cancelRequest(name, reason string) error {
	defer c.lock(name)()
	record, err := c.store.Load(name)
	if err != nil || record.Terminal() || record.CancelRequested {
		return err
	}
	record.CancelRequested, record.Reason = true, reason
	if err := c.store.Save(record); err != nil {
		return err
	}
	c.signal()
	return nil
}

// sortWaiting orders the requests that wait for placement: a session's
// build first, then a higher class, then the order of arrival.
func sortWaiting(waiting []Record) {
	sort.SliceStable(waiting, func(i, j int) bool {
		si, sj := waiting[i].Request.Session != "", waiting[j].Request.Session != ""
		if si != sj {
			return si
		}
		if waiting[i].Priority != waiting[j].Priority {
			return waiting[i].Priority > waiting[j].Priority
		}
		return waiting[i].Sequence < waiting[j].Sequence
	})
}
