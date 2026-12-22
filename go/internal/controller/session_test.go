package controller

import (
	"context"
	"errors"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/identity"
)

// DeleteSession records the sessions whose state the controller deleted.
func (f *fake) DeleteSession(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable {
		return errDown
	}
	if f.deletedSessions == nil {
		f.deletedSessions = map[string]int{}
	}
	f.deletedSessions[id]++
	return nil
}

// A session runs one build at a time on the machine that holds its state,
// asks for the seal of every build that ran to its end, places a build only
// after the release of the build before it, and deletes its state when it
// closes or stays idle.
func TestBuildSessions(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
	if _, _, err := h.c.OpenSession(h.agent, "s1", "tauceti"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a static token opened a session: %v", err)
	}
	v, created, err := h.c.OpenSession(user, "s1", "tauceti")
	if err != nil || !created || v.State != SessionOpen {
		t.Fatalf("open: %+v %t %v", v, created, err)
	}
	if _, created, err := h.c.OpenSession(user, "s1", "tauceti"); err != nil || created {
		t.Fatalf("open again: %t %v", created, err)
	}
	if _, _, err := h.c.OpenSession(user, "s2", "tauceti"); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("a second session of the project: %v", err)
	}
	build := func(name string, supersede bool) error {
		r := h.request(name)
		r.Session, r.Supersede = "s1", supersede
		_, _, err := h.c.Submit(user, r)
		return err
	}
	get := func(name string) *Record {
		t.Helper()
		record, err := h.store.Load(name)
		if err != nil {
			t.Fatal(err)
		}
		return &record
	}
	session := func() Session {
		t.Helper()
		v, err := h.store.LoadSession("s1")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// The first build runs on m1 and does not publish. Its failure in Lake
	// still asks for the seal.
	if err := build("r1", false); err != nil {
		t.Fatal(err)
	}
	h.step()
	if spec := m1.specs["r1-a1"]; spec.Session != "s1" || spec.Publish {
		t.Fatalf("the session's attempt: %+v", spec)
	}
	if err := build("r2", false); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("a second build while the first runs: %v", err)
	}
	m1.end("r1-a1", "failed", "build", "")
	h.step()
	if !m1.sealed["r1-a1"] || session().Machine != "m1" {
		t.Fatalf("the release of the first build: sealed %v, session %+v", m1.sealed, session())
	}

	// A superseded build is cancelled, and the next build is placed only
	// after its release.
	if err := build("r2", false); err != nil {
		t.Fatal(err)
	}
	h.step()
	if get("r2").Current() == nil {
		t.Fatal("the second build was not placed")
	}
	if err := build("r3", true); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && !m1.released["r2-a1"]; i++ {
		if get("r3").Current() != nil {
			t.Fatal("the superseding build was placed before the release of the superseded one")
		}
		h.step()
	}
	if r2 := get("r2"); r2.State != StateCancelled || !m1.released["r2-a1"] {
		t.Fatalf("the superseded build: %s, released %t", r2.State, m1.released["r2-a1"])
	}
	h.step()
	if a := get("r3").Current(); a == nil || a.Machine != "m1" {
		t.Fatalf("the superseding build was not placed on the session's machine: %+v", a)
	}

	// Close: the running build is cancelled, and the machine deletes the
	// session's state after its release.
	if _, err := h.c.CloseSession(user, "s1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && session().State != SessionClosed; i++ {
		h.step()
	}
	if v := session(); v.State != SessionClosed || v.Reason != "closed" || m1.deletedSessions["s1"] != 1 || get("r3").State != StateCancelled {
		t.Fatalf("after the close: %+v, deleted %v, r3 %s", v, m1.deletedSessions, get("r3").State)
	}
	if err := build("r4", false); err == nil {
		t.Fatal("a build joined a closed session")
	}

	// An idle session closes by itself.
	if _, _, err := h.c.OpenSession(user, "s3", "tauceti"); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(SessionIdle + time.Minute)
	h.step()
	if v, err := h.c.GetSession(user, "s3"); err != nil || v.State != SessionClosed || v.Reason != "idle" {
		t.Fatalf("an idle session: %+v %v", v, err)
	}
}

// A session's state is counted on a machine from the preparation of its
// first build, so a head holds at most MaxSessionsPerHead sessions. A
// session whose machine is lost builds on another machine, without waiting
// for the release of its last attempt there.
func TestSessionPlacement(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	m1.status.MaxPreparations, m2.status.MaxPreparations = 8, 0
	cfg := config()
	cfg.MaxAttempts = 1
	h := start(t, cfg, m1, m2)
	users := map[string]identity.Caller{}
	for _, name := range []string{"u1", "u2", "u3", "u4", "u5"} {
		users[name] = identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:" + name, Projects: []string{"tauceti"}}
		if _, _, err := h.c.OpenSession(users[name], name, "tauceti"); err != nil {
			t.Fatal(err)
		}
		r := h.request(name + "-r1")
		r.Session = name
		if _, _, err := h.c.Submit(users[name], r); err != nil {
			t.Fatal(err)
		}
	}
	h.step()
	held := 0
	for name := range users {
		if record, err := h.store.Load(name + "-r1"); err == nil && len(record.Preparations) > 0 {
			held++
		}
	}
	if held != MaxSessionsPerHead {
		t.Fatalf("%d sessions on one head after one step", held)
	}

	// u1's head is lost during its build. Its next build goes to m2.
	m2.set(func(f *fake) { f.status.MaxPreparations = 8 })
	for i := 0; i < 4 && h.c.sessionOf(Request{Session: "u1"}).Machine != "m1"; i++ {
		h.step()
	}
	m1.set(func(f *fake) { f.unreachable = true })
	h.now = h.now.Add(time.Duration(cfg.Projects["tauceti"].DeadlineSeconds)*time.Second + deadlineGrace + 2*callLimit)
	h.step()
	if record, err := h.store.Load("u1-r1"); err != nil || !record.Terminal() {
		t.Fatalf("the build on the lost head: %+v %v", record, err)
	}
	// The machine has been unreachable for longer than unreachableAfter.
	h.now = h.now.Add(unreachableAfter + time.Second)
	r := h.request("u1-r2")
	r.Session = "u1"
	if _, _, err := h.c.Submit(users["u1"], r); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		h.step()
	}
	if record, err := h.store.Load("u1-r2"); err != nil || record.Current() == nil || record.Current().Machine != "m2" {
		t.Fatalf("the next build after the loss of the head was not placed on m2: %+v %v", record.Attempts, err)
	}
}

func TestSessionChangesToolchainAfterSourcePreparation(t *testing.T) {
	cfg := config()
	second := "leanprover/lean4:v4.37.0-rc2"
	cfg.Toolchains[second] = buildcontext.ToolchainEntry{CacheKey: "rc2_amd64", SHA256: strings.Repeat("e", 64)}
	m := machine("m1", envA)
	m.status.Toolchains = cfg.Toolchains
	h := start(t, cfg, m)
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
	if _, _, err := h.c.OpenSession(user, "s1", "tauceti"); err != nil {
		t.Fatal(err)
	}
	for i, selected := range []string{pin, second} {
		name := []string{"first", "second"}[i]
		m.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: selected, ToolchainSHA256: cfg.Toolchains[selected].SHA256, SourceSHA256: sourceA, SourceBytes: 100}
		request := h.request(name)
		request.Session = "s1"
		if _, _, err := h.c.Submit(user, request); err != nil {
			t.Fatal(err)
		}
		h.step()
		if r, err := h.store.Load(name); err != nil || r.State != StateRunning || r.Toolchain != selected {
			t.Fatalf("%+v %v", r, err)
		}
		m.end(name+"-a1", "succeeded", "", "")
		h.step()
	}
	session, err := h.store.LoadSession("s1")
	if err != nil || session.State != SessionOpen {
		t.Fatalf("%+v %v", session, err)
	}
}

// A session whose machine is no longer a head leaves that machine: the next
// build of the session runs on another head.
func TestSessionLeavesAMachineThatIsNoLongerAHead(t *testing.T) {
	machines := map[string]*fake{"m1": machine("m1", envA), "m2": machine("m2", envA)}
	h := start(t, config(), machines["m1"], machines["m2"])
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
	if _, _, err := h.c.OpenSession(user, "s1", "tauceti"); err != nil {
		t.Fatal(err)
	}
	build := func(name string) *Attempt {
		t.Helper()
		r := h.request(name)
		r.Session = "s1"
		if _, _, err := h.c.Submit(user, r); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			h.step()
		}
		record, err := h.store.Load(name)
		if err != nil || record.Current() == nil {
			t.Fatalf("%s was not placed: %+v %v", name, record, err)
		}
		return record.Current()
	}
	first := build("r1")
	machines[first.Machine].end(first.Name, "failed", "build", "")
	h.step()
	if v, err := h.store.LoadSession("s1"); err != nil || v.Machine != first.Machine {
		t.Fatalf("the session after its first build: %+v %v", v, err)
	}
	machines[first.Machine].set(func(f *fake) { f.status.Head = false })
	h.step()
	if v, err := h.store.LoadSession("s1"); err != nil || v.Machine != "" {
		t.Fatalf("the session kept a machine that is no longer a head: %+v %v", v, err)
	}
	if second := build("r2"); second.Machine == first.Machine {
		t.Fatalf("the next build ran on %s", second.Machine)
	}
}

func TestSessionKeepsFrontendAfterRestart(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
	v, _, err := h.c.OpenSession(user, "s1", "tauceti")
	if err != nil || v.Frontend != "default" {
		t.Fatalf("open: %q %v", v.Frontend, err)
	}
	h.open(alternateFrontendConfig())
	r := h.request("r")
	r.Session = "s1"
	record, _, err := h.c.Submit(user, r)
	if err != nil || record.Frontend != "default" {
		t.Fatalf("session submission: %q %v", record.Frontend, err)
	}
}

// The closed sessions of one caller do not stop the other callers. A caller at
// its share of the records gives up its oldest one when that is old enough,
// and a full store refuses an open.
func TestSessionRecordsPerOwner(t *testing.T) {
	h := start(t, config(), machine("m1", envA))
	user := func(n int) identity.Caller {
		return identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: fmt.Sprintf("github:user:%d", n), Projects: []string{"tauceti"}}
	}
	open := func(n int, id string) error {
		_, _, err := h.c.OpenSession(user(n), id, "tauceti")
		return err
	}
	closed := func(n, i int, at time.Time) string {
		v := Session{ID: fmt.Sprintf("u%d-%d", n, i), Project: "tauceti", Principal: "agent", Owner: user(n).Owner, State: SessionClosed, Reason: "closed", Opened: at, Used: at, Closed: at}
		if err := h.store.SaveSession(v); err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	// A short request retention does not free a session name early.
	h.c.config.RequestRetentionSeconds = 3600
	early := closed(5, 0, h.now.Add(-2*time.Hour))
	h.step()
	if _, err := h.store.LoadSession(early); err != nil {
		t.Fatalf("a session name was free while a machine could hold its state: %v", err)
	}
	h.now = h.now.Add(SessionLifetime)
	h.step()
	if _, err := h.store.LoadSession(early); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an expired session record stayed: %v", err)
	}
	oldest := closed(1, 0, h.now)
	for i := 1; i < maxOwnerSessions; i++ {
		closed(1, i, h.now.Add(time.Minute))
	}
	if err := open(1, "more"); !errors.Is(err, ErrBusy) {
		t.Fatalf("an owner went over its share: %v", err)
	}
	if err := open(2, "other"); err != nil {
		t.Fatalf("one owner's records refused another owner: %v", err)
	}
	h.now = h.now.Add(SessionLifetime + time.Second)
	if err := open(1, "more"); err != nil {
		t.Fatalf("an old closed record blocked its owner: %v", err)
	}
	if _, err := h.store.LoadSession(oldest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oldest closed record stayed: %v", err)
	}
	for n := 3; ; n++ {
		all, _, err := h.store.Sessions()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) == maxSessions {
			break
		}
		for i := range min(maxOwnerSessions, maxSessions-len(all)) {
			closed(n, i, h.now)
		}
	}
	if err := open(99, "full"); !errors.Is(err, ErrBusy) {
		t.Fatalf("a full store: %v", err)
	}
	h.now = h.now.Add(SessionLifetime + time.Second)
	if err := open(99, "later"); err != nil {
		t.Fatalf("a store full of old closed records: %v", err)
	}
	if _, err := h.c.ListSessions(user(2)); err != nil {
		t.Fatalf("a full store does not list sessions: %v", err)
	}
}

// A machine that comes back after a session ended releases the session's
// attempt without a seal: another caller can own the session name by then.
func TestLateReleaseSealsNothingForAnotherSession(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	user := func(owner string) identity.Caller {
		return identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: owner, Projects: []string{"tauceti"}}
	}
	if _, _, err := h.c.OpenSession(user("github:user:1"), "s1", "tauceti"); err != nil {
		t.Fatal(err)
	}
	r := h.request("r1")
	r.Session = "s1"
	if _, _, err := h.c.Submit(user("github:user:1"), r); err != nil {
		t.Fatal(err)
	}
	h.step()
	m1.set(func(f *fake) { f.releaseError = errDown })
	m1.end("r1-a1", "failed", "build", "")
	h.step()
	if _, err := h.c.CloseSession(user("github:user:1"), "s1"); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(SessionLifetime + time.Minute)
	for range 3 {
		h.step()
	}
	if v, err := h.store.LoadSession("s1"); err != nil || v.State != SessionClosed {
		t.Fatalf("the session of a lost machine: %+v %v", v, err)
	}
	if err := h.store.RemoveSession("s1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.c.OpenSession(user("github:user:2"), "s1", "tauceti"); err != nil {
		t.Fatal(err)
	}
	m1.set(func(f *fake) { f.releaseError = nil })
	for range 3 {
		h.step()
	}
	if !m1.released["r1-a1"] || m1.sealed["r1-a1"] {
		t.Fatalf("released %t, sealed %t", m1.released["r1-a1"], m1.sealed["r1-a1"])
	}
}
