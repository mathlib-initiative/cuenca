package cacheservice

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

const commit = "0123456789abcdef0123456789abcdef01234567"

// published sets up a build whose baseline names a1 (already accepted) and
// whose outputs add a2 (an outbox pack on w1) and a3 (only in the head store).
func published(t *testing.T) (*fixture, controller.CacheFinalization) {
	return publishedInStore(t, "private")
}

func publishedInStore(t *testing.T, store string) (*fixture, controller.CacheFinalization) {
	f := newFixture(t, Project{Store: store, Scope: "owner/repo", RevisionMaps: true}, mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`))
	a1, a2, a3 := []byte("accepted earlier"), []byte("packed on w1"), []byte("olean on the head")
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", a1).entry()})
	f.hosts.outboxes["w1"] = map[string][]byte{"00000000000000a2": a2}
	f.hosts.head["00000000000000a1.ltar"] = a1
	f.hosts.head["00000000000000a2.ltar"] = a2
	f.hosts.head["00000000000000a3.olean"] = a3
	outputs := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`, `["00000000000000a2",{"o":["00000000000000a2.ltar"]}]`,
		`["00000000000000a3","00000000000000a3.olean"]`)
	return f, f.job("req1", outputs, false, commit)
}

func TestPublicationOrderAndAcknowledgment(t *testing.T) {
	f, job := published(t)
	keys := []string{"artifacts/owner/repo/00000000000000a2.art", "artifacts/owner/repo/00000000000000a3.art"}
	revisionKey, _ := RevisionKey("owner/repo", f.config.Platform, "leanprover/lean4:v4.37.0-rc1", commit, false)
	f.store.BeforePut = func(key string) {
		if key != revisionKey {
			return
		}
		for _, k := range keys {
			if _, ok := f.store.Object(k); !ok {
				t.Errorf("revision map written before object %s", k)
			}
		}
		if len(f.installedProfile().Mappings) != 2 || f.installedProfile().Mappings[1].SHA256 != digest(mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`).Encode()) {
			t.Error("the profile advanced before the revision map")
		}
	}
	f.controller.onAck = func(ack controller.CacheAck) {
		if ack.Status != "published" {
			return
		}
		if _, ok := f.store.Object(revisionKey); !ok {
			t.Error("acknowledged before the revision map")
		}
		if digest(mustRead(t, filepath.Join(f.projectDir(), "profile.json"))) != ack.PublishedProfileSHA256 {
			t.Error("acknowledged before the profile advance")
		}
	}
	f.once()
	acks := f.acks("published")
	if len(acks) != 1 || len(f.acks("retryable")) != 0 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	ack := acks[0]
	// The accepted map names the three artifacts of the outputs.
	if ack.Attempt != job.Attempt || ack.OutputsSHA256 != job.OutputsSHA256 || ack.ProfileSHA256 != job.ProfileSHA256 || ack.AcceptedArtifacts == nil || *ack.AcceptedArtifacts != 3 {
		t.Fatalf("ack pins %+v", ack)
	}
	dir := f.service.journal(job.Attempt)
	if digest(mustRead(t, filepath.Join(dir, "plan.json"))) != ack.PublicationSHA256 ||
		digest(mustRead(t, filepath.Join(dir, "accepted.jsonl"))) != ack.AcceptedMapSHA256 || !exists(filepath.Join(dir, "done")) {
		t.Fatal("journal and acknowledgment differ")
	}
	// The live selection is the old private map with the delta applied.
	profile := f.installedProfile()
	if len(profile.Mappings) != 2 || profile.Mappings[0].Scope != "upstream" {
		t.Fatalf("profile mappings %+v", profile.Mappings)
	}
	selected, err := lakemap.Parse(mustRead(t, profile.Mappings[1].Path))
	if err != nil || selected.Len() != 3 {
		t.Fatalf("selected map: %v", err)
	}
	revision, ok := f.store.Object(revisionKey)
	if !ok || digest(revision) != ack.AcceptedMapSHA256 {
		t.Fatal("the revision map is the accepted map")
	}
	// Only the delta's unknown artifacts were described on the head.
	if f.hosts.count("described") != 2 || f.store.Calls["presign-put"] != 2 {
		t.Fatalf("described %d, signed %d", f.hosts.count("described"), f.store.Calls["presign-put"])
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRepeatsReadNoArtifactBytes(t *testing.T) {
	f, job := published(t)
	f.once()
	described, signed := f.hosts.count("described"), f.store.Calls["presign-put"]
	// A lost answer: the job comes again; the journal answers it.
	f.controller.jobs = append(f.controller.jobs, job)
	os.Remove(filepath.Join(f.service.journal(job.Attempt), "done"))
	f.once()
	// A repeat build and a clean build of the same outputs: every artifact
	// is known, so no head read, upload or signature happens.
	outputs := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`, `["00000000000000a2",{"o":["00000000000000a2.ltar"]}]`,
		`["00000000000000a3","00000000000000a3.olean"]`)
	f.job("req2", outputs, false, commit)
	f.job("req3", outputs, true, "")
	f.once()
	acks := f.acks("published")
	if len(acks) != 4 || !reflect.DeepEqual(acks[0], acks[1]) {
		t.Fatalf("acks %+v retryable %+v", acks, f.acks("retryable"))
	}
	if f.hosts.count("described") != described || f.store.Calls["presign-put"] != signed || f.hosts.count("locate") != 1 {
		t.Fatalf("repeats read or signed artifacts: described %d signed %d locate %d", f.hosts.count("described"), f.store.Calls["presign-put"], f.hosts.count("locate"))
	}
	var p plan
	json.Unmarshal(mustRead(t, filepath.Join(f.service.journal("req3-a1"), "plan.json")), &p)
	// A clean project build merges its outputs onto the current selection too.
	if len(p.BaselineSHA256) != 1 || len(p.Artifacts) != 0 || p.AcceptedArtifacts != 3 {
		t.Fatalf("a clean project build: %+v", p)
	}
}

func TestFailedBuildPublishesItsArtifacts(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	data := []byte("built before the failure")
	f.hosts.head["00000000000000b1.olean"] = data
	job := f.job("req1", mapOf(t, `["00000000000000b1","00000000000000b1.olean"]`), false, "")
	result, _ := json.Marshal(map[string]any{"attempt_id": job.Attempt, "state": "failed", "failure": "build", "build_exit_code": 1,
		"head_retained": true, "cleanup": true, "toolchain_sha256": strings.Repeat("d", 64)})
	f.controller.jobs[0].Result = result
	f.once()
	if len(f.acks("published")) != 1 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	// An infrastructure failure has no publishable outcome.
	g := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	g.job("req1", mapOf(t), false, "")
	result, _ = json.Marshal(map[string]any{"attempt_id": "req1-a1", "state": "failed", "failure": "infrastructure", "build_exit_code": 1,
		"head_retained": true, "cleanup": true, "toolchain_sha256": strings.Repeat("d", 64)})
	g.controller.jobs[0].Result = result
	g.once()
	// It is refused before any journal; an invalid job gets no acknowledgment.
	if len(g.controller.acks) != 0 || exists(g.service.journal("req1-a1")) {
		t.Fatalf("acks %+v", g.controller.acks)
	}
}

func TestAMissingArtifactOrOtherReadersChangeNothing(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	before := mustRead(t, filepath.Join(f.projectDir(), "profile.json"))
	f.job("req1", mapOf(t, `["00000000000000c1","00000000000000c1.olean"]`), false, commit)
	f.once()
	if len(f.acks("retryable")) != 1 || f.store.Keys() != 0 || string(mustRead(t, filepath.Join(f.projectDir(), "profile.json"))) != string(before) {
		t.Fatal("a publication without its artifact changed state")
	}
	// The head gains the artifact; a later pass completes the same plan.
	f.hosts.head["00000000000000c1.olean"] = []byte("late")
	f.once()
	if len(f.acks("published")) != 1 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	// A build whose readers differ from the installed profile is refused.
	g := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	g.job("req1", mapOf(t), false, "")
	p := g.installedProfile()
	p.ConfigSHA256 = strings.Repeat("d", 64)
	raw, _ := json.Marshal(p)
	os.WriteFile(filepath.Join(g.projectDir(), "profile.json"), raw, 0o644)
	g.once()
	if len(g.acks("retryable")) != 1 || len(g.acks("published")) != 0 {
		t.Fatalf("acks %+v", g.controller.acks)
	}
}

func TestReleaseUsesTheFrozenInstallationsAndRetiresJournals(t *testing.T) {
	f, job := published(t)
	f.once()
	f.service.releasePass(context.Background())
	if len(f.hosts.cleanups) != 2 || f.hosts.cleanups[0] != "head" || f.hosts.cleanups[1] != "w1" {
		t.Fatalf("cleanups %v", f.hosts.cleanups)
	}
	f.service.releasePass(context.Background())
	if len(f.hosts.cleanups) != 2 || !exists(f.service.journal(job.Attempt)) {
		t.Fatal("a released journal stays while the controller has the request")
	}
	delete(f.controller.records, job.RequestID)
	f.service.releasePass(context.Background())
	if exists(f.service.journal(job.Attempt)) {
		t.Fatal("the journal of a forgotten request is removed")
	}
	// A host whose installation changed is not asked.
	g, _ := published(t)
	g.once()
	h := g.service.config.Hosts["w1"]
	h.InstanceID = "44444444-4444-4444-4444-444444444444"
	g.service.config.Hosts["w1"] = h
	g.service.releasePass(context.Background())
	if len(g.hosts.cleanups) != 1 || g.hosts.cleanups[0] != "head" {
		t.Fatalf("cleanups %v", g.hosts.cleanups)
	}
}

func TestFixedToolchainPublication(t *testing.T) {
	f, job := published(t)
	f.controller.jobs[0].FixedToolchain = true
	f.once()
	key := "revisions/owner/repo/pt/" + f.config.Platform + "/" + commit + ".jsonl"
	if _, ok := f.store.Object(key); !ok || len(f.acks("published")) != 1 {
		t.Fatalf("no published map at %s", key)
	}
	if _, _, err := f.service.freeze(t.Context(), job); err == nil {
		t.Fatal("accepted different fixedToolchain on retry")
	}
	if _, err := RevisionKey("openai/math", f.config.Platform, "invalid", commit, true); err == nil {
		t.Fatal("accepted invalid toolchain")
	}
}
