package controller

import (
	"errors"
	"testing"
)

const (
	instance1 = "11111111-1111-4111-8111-111111111111"
	instance2 = "22222222-2222-4222-8222-222222222222"
)

// instances gives the fake machines their installation identities.
func (h *harness) instances(ids map[string]string) {
	for name, id := range ids {
		h.m[name].set(func(f *fake) { f.instance = id })
	}
}

func (h *harness) outboxMarks() []OutboxRelease {
	h.t.Helper()
	marks, err := h.store.PendingOutboxReleases()
	if err != nil {
		h.t.Fatal(err)
	}
	return marks
}

func (f *fake) outboxCalls() []OutboxRelease {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]OutboxRelease{}, f.outboxes...)
}

// Only an attempt that can no longer publish gets marks, one per machine of
// the attempt that has an installation identity.
func TestOutboxMarksOnlyForAttemptsThatCannotPublish(t *testing.T) {
	h := start(t, nativeConfig(), machine("m1", envA), machine("m2", envA))
	h.instances(map[string]string{"m1": instance1, "m2": instance2})
	record := Record{Request: h.request("r")}
	base := Attempt{Name: "r-a1", Machine: "m1", Workers: []string{"m2", "m3"}, NativeCache: true, CacheKey: envA}
	held := []func(*Attempt, *Record){
		func(a *Attempt, _ *Record) { a.NativeCache = false },
		func(a *Attempt, _ *Record) { a.CachePreparationPending = true },
		func(a *Attempt, _ *Record) { a.HeadRecoveryRequired = true },
		func(a *Attempt, r *Record) { r.Cache = &CacheFinalization{Attempt: a.Name} },
	}
	for i, change := range held {
		a, r := base, record
		change(&a, &r)
		if err := h.c.queueOutboxRelease(r, a); err != nil || len(h.outboxMarks()) != 0 {
			t.Fatalf("case %d marked: %v %v", i, err, h.outboxMarks())
		}
	}
	if err := h.c.queueOutboxRelease(record, base); err != nil {
		t.Fatal(err)
	}
	marks := h.outboxMarks()
	authority, ack := outboxBinding(record, base)
	if len(marks) != 2 {
		t.Fatalf("%+v", marks)
	}
	for _, m := range marks {
		if m.Attempt != "r-a1" || m.AuthoritySHA256 != authority || m.AckSHA256 != ack || m.InstanceID != map[string]string{"m1": instance1, "m2": instance2}[m.Machine] {
			t.Fatalf("%+v", m)
		}
	}
}

// An attempt that ended with an infrastructure failure releases its outbox
// through the host after its own release; the mark outlives the request.
func TestAbandonedOutboxIsReleasedThroughTheHost(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, nativeConfig(), m1, m2)
	h.instances(map[string]string{"m1": instance1, "m2": instance2})
	h.submit(h.request("r"))
	h.step()
	head := h.m[h.get("r").Current().Machine]
	head.set(func(f *fake) { f.releaseError = errDown })
	head.end("r-a1", "failed", "infrastructure", "executor")
	h.step()
	// The attempt's own release is held: no outbox call yet.
	if len(h.outboxMarks()) != 1 || len(head.outboxCalls()) != 0 {
		t.Fatalf("marks %v calls %v", h.outboxMarks(), head.outboxCalls())
	}
	head.set(func(f *fake) { f.releaseError = nil })
	h.step()
	if calls := head.outboxCalls(); len(calls) != 1 || calls[0].Attempt != "r-a1" || calls[0].Machine != head.name || len(h.outboxMarks()) != 0 {
		t.Fatalf("marks %v calls %v", h.outboxMarks(), calls)
	}
}

// One host call per step, in turn; a replaced installation settles its mark
// without a call.
func TestOutboxReleasesTakeTurnsAndFollowTheInstallation(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	h.instances(map[string]string{"m1": instance1, "m2": instance2})
	for _, o := range []OutboxRelease{
		{Attempt: "a-a1", Machine: "m1", InstanceID: instance1},
		{Attempt: "b-a1", Machine: "m2", InstanceID: instance2},
		{Attempt: "c-a1", Machine: "m1", InstanceID: instance2},
	} {
		if err := h.store.AddPendingOutboxRelease(o); err != nil {
			t.Fatal(err)
		}
	}
	failing := errors.New("the host is busy")
	m1.set(func(f *fake) { f.outboxError = failing })
	m2.set(func(f *fake) { f.outboxError = failing })
	h.step()
	h.step()
	h.step()
	calls := append(m1.outboxCalls(), m2.outboxCalls()...)
	if len(calls) != 3 || len(m1.outboxCalls()) != 2 || len(m2.outboxCalls()) != 1 {
		t.Fatalf("m1 %v m2 %v", m1.outboxCalls(), m2.outboxCalls())
	}
	for _, c := range m1.outboxCalls() {
		if c.Attempt == "c-a1" {
			t.Fatal("a mark of a replaced installation reached the host")
		}
	}
	if marks := h.outboxMarks(); len(marks) != 2 {
		t.Fatalf("%+v", marks)
	}
	m1.set(func(f *fake) { f.outboxError = nil })
	m2.set(func(f *fake) { f.outboxError = nil })
	h.step()
	h.step()
	if marks := h.outboxMarks(); len(marks) != 0 {
		t.Fatalf("%+v", marks)
	}
}

// The outbox of a worker machine waits while the attempt has a pending
// release on any machine: the head's release waits for the end of the
// build, which can still start a worker there.
func TestOutboxReleaseWaitsForEveryReleaseOfTheAttempt(t *testing.T) {
	m1, m2 := machine("m1", envA), machine("m2", envA)
	h := start(t, config(), m1, m2)
	h.instances(map[string]string{"m1": instance1, "m2": instance2})
	h.submit(h.request("r"))
	h.step()
	head := h.m[h.get("r").Current().Machine]
	other := m1
	if head == m1 {
		other = m2
	}
	instance := map[*fake]string{m1: instance1, m2: instance2}[other]
	if err := h.store.AddPendingOutboxRelease(OutboxRelease{Attempt: "r-a1", Machine: other.name, InstanceID: instance}); err != nil {
		t.Fatal(err)
	}
	// The head's release fails while the build runs.
	head.set(func(f *fake) { f.releaseError = errDown })
	head.end("r-a1", "failed", "infrastructure", "executor")
	h.step()
	h.step()
	if len(other.outboxCalls()) != 0 {
		t.Fatalf("calls %v marks %v", other.outboxCalls(), h.outboxMarks())
	}
	head.set(func(f *fake) { f.releaseError = nil })
	h.step()
	h.step()
	if calls := other.outboxCalls(); len(calls) != 1 || calls[0].Attempt != "r-a1" {
		t.Fatalf("calls %v marks %v", calls, h.outboxMarks())
	}
}
