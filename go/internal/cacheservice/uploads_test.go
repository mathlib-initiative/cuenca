package cacheservice

import (
	"context"
	"errors"
	"testing"
)

func (f *fixture) ensure(artifacts []Artifact, workers []string, head string) (Stats, error) {
	return f.service.uploader("rh", environment).ensure(context.Background(), artifacts, workers, head)
}

func TestEnsureOfKnownObjectsCallsNoHostAndSignsNothing(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	data := []byte("known archive")
	a := artifactOf("00000000000000a1.ltar", data)
	if err := f.service.ledgers["rh"].Record([]Entry{a.entry()}); err != nil {
		t.Fatal(err)
	}
	a.MD5Base64 = "" // a ledger descriptor has no MD5
	stats, err := f.ensure([]Artifact{a, {Name: "00000000000000a1.olean", Bytes: a.Bytes, SHA256: a.SHA256}}, []string{"w1"}, "head")
	if err != nil || stats.Known != 1 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	if f.hosts.count("locate")+f.hosts.count("upload") != 0 || f.store.Calls["presign-put"] != 0 {
		t.Fatalf("known objects reached a host or a signer: %v %v", f.hosts.calls, f.store.Calls)
	}
}

func TestEnsureUploadsFromOutboxesThenTheHeadStore(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	packed, other, lost := []byte("packed on w1"), []byte("olean on head"), []byte("packed on w2")
	f.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a1": packed}
	f.hosts.outboxes["w2"] = map[string][]byte{"00000000000000a3": lost}
	f.hosts.head["00000000000000a2.olean"] = other
	f.hosts.head["00000000000000a3.ltar"] = lost
	f.hosts.down["w2"] = true
	artifacts := []Artifact{artifactOf("00000000000000a1.ltar", packed), artifactOf("00000000000000a2.olean", other), artifactOf("00000000000000a3.ltar", lost)}
	stats, err := f.ensure(artifacts, []string{"w1", "w2"}, "head")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Located != 1 || stats.FromStore != 2 || stats.Uploaded != 3 {
		t.Fatalf("stats %+v", stats)
	}
	for _, a := range artifacts {
		if got, ok := f.store.Object("artifacts/owner/repo/" + a.Name[:16] + ".art"); !ok || describe(got).SHA256 != a.SHA256 {
			t.Fatalf("object %s missing", a.Name)
		}
		if _, ok := f.service.ledgers["rh"].Lookup(a.Name[:16]); !ok {
			t.Fatalf("ledger lacks %s", a.Name)
		}
	}
}

func TestLostAcknowledgmentIsSettledByOneReadback(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	data := []byte("uploaded before a crash")
	a := artifactOf("00000000000000a1.ltar", data)
	f.store.Set("artifacts/owner/repo/00000000000000a1.art", data, nil)
	f.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a1": data}
	stats, err := f.ensure([]Artifact{a}, []string{"w1"}, "head")
	if err != nil || stats.Reconciled != 1 || f.store.Calls["get"] != 1 {
		t.Fatalf("stats %+v gets %d %v", stats, f.store.Calls["get"], err)
	}
	if f.service.ledgers["rh"].Len() != 1 {
		t.Fatal("the reconciled object is recorded")
	}
	// Another object with the same key and other bytes is a conflict.
	g := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	g.store.Set("artifacts/owner/repo/00000000000000a1.art", []byte("other bytes"), nil)
	g.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a1": data}
	if _, err := g.ensure([]Artifact{a}, []string{"w1"}, "head"); err == nil {
		t.Fatal("a mismatching existing object is accepted")
	}
	if g.service.ledgers["rh"].Len() != 0 {
		t.Fatal("a mismatching object reached the ledger")
	}
}

func TestEarlyUploadKeepsVerifiedObjectsAfterReadbackFailure(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	fresh, existing, conflict := []byte("new"), []byte("existing"), []byte("expected")
	f.hosts.outboxes["head"] = map[string][]byte{
		"00000000000000a1": fresh,
		"00000000000000a2": conflict,
		"00000000000000a3": existing,
	}
	f.store.Set("artifacts/owner/repo/00000000000000a2.art", []byte("mismatch"), nil)
	f.store.Set("artifacts/owner/repo/00000000000000a3.art", existing, nil)
	stats, err := f.ensure([]Artifact{
		artifactOf("00000000000000a1.ltar", fresh),
		artifactOf("00000000000000a2.ltar", conflict),
		artifactOf("00000000000000a3.ltar", existing),
	}, []string{"head"}, "")
	if !errors.Is(err, ErrNotAvailable) || stats.Uploaded != 1 || stats.Reconciled != 1 {
		t.Fatalf("stats %+v, error %v", stats, err)
	}
	ledger := f.service.ledgers["rh"]
	if _, ok := ledger.Lookup("00000000000000a2"); ok || ledger.Len() != 2 {
		t.Fatal("only the successful PUT and matching readback should reach the ledger")
	}
}

func TestLedgerConflictStopsBeforeAnyUpload(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	a := artifactOf("00000000000000a1.ltar", []byte("new bytes"))
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", []byte("old bytes")).entry()})
	if _, err := f.ensure([]Artifact{a, artifactOf("00000000000000a2.ltar", []byte("x"))}, []string{"w1"}, "head"); !errors.Is(err, ErrLedgerConflict) {
		t.Fatalf("conflict: %v", err)
	}
	if f.hosts.count("locate")+f.hosts.count("upload") != 0 || f.store.Calls["presign-put"] != 0 {
		t.Fatal("a conflict must stop before any host call")
	}
}
