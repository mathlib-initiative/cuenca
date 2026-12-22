package cacheservice

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
)

// journal writes a published journal of attempt <request>-a1 whose hosts
// are the head and workers; released marks hosts that already released.
func (f *fixture) journal(request string, workers []string, done bool, released ...string) string {
	f.t.Helper()
	attempt := request + "-a1"
	a := authority{Version: 1, RequestID: request, Project: "rh", Toolchain: "leanprover/lean4:v4.37.0-rc1", Attempt: attempt,
		Machine: "head", Workers: workers, SourceSHA256: strings.Repeat("5", 64), CacheKey: environment, ToolchainSHA256: strings.Repeat("d", 64),
		OutputsSHA256: strings.Repeat("6", 64), ProfileSHA256: strings.Repeat("7", 64), Hosts: map[string]string{}}
	for _, h := range append([]string{"head"}, workers...) {
		a.Hosts[h] = f.config.Hosts[h].InstanceID
	}
	dir := f.service.journal(attempt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	answer := ack{Status: "published", AcceptedMapSHA256: strings.Repeat("1", 64), PublicationSHA256: strings.Repeat("2", 64),
		PublishedProfileSHA256: strings.Repeat("3", 64)}
	files := map[string][]byte{"job.json": encodeJSON(a), "ack.json": encodeJSON(answer)}
	if done {
		files["done"] = []byte("1\n")
	}
	progress := map[string]hostRelease{}
	for _, h := range released {
		progress[h] = hostRelease{Complete: true}
	}
	files["released.json"] = encodeJSON(progress)
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	ackRecord := f.service.controllerAck(a, answer)
	f.controller.records[request] = controller.Record{Request: controller.Request{RequestID: request, Project: "rh"},
		Cache: &controller.CacheFinalization{State: "published", Ack: &ackRecord}}
	return dir
}

func (f *fixture) passes(n int) {
	for range n {
		f.service.releasePass(context.Background())
	}
}

func TestRetainedJournalsDoNotStarveALaterLostAcknowledgment(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	// More released journals than one pass can check; the controller still has their requests.
	for i := range releaseChecks + 4 {
		f.journal("a"+string(rune('a'+i)), []string{"w1"}, true, "head", "w1")
	}
	late := f.journal("zz", []string{"w1"}, false)
	f.passes(2)
	if !exists(filepath.Join(late, "done")) {
		t.Fatal("a lost acknowledgment after many retained journals is not confirmed within two passes")
	}
}

func TestUnavailableHostsDoNotStarveLaterJournals(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.hosts.down["w2"] = true
	for _, name := range []string{"a1", "a2", "a3", "a4", "a5"} {
		f.journal(name, []string{"w2"}, true, "head")
	}
	f.journal("zz", []string{"w1"}, true)
	f.passes(2)
	asked := map[string]int{}
	for _, h := range f.hosts.cleanups {
		asked[h]++
	}
	if asked["head"] != 1 || asked["w1"] != 1 {
		t.Fatalf("the later journal's hosts are not released within two passes: %v", f.hosts.cleanups)
	}
	if asked["w2"] > 2 {
		t.Fatalf("an unavailable host is asked more than once per pass: %v", f.hosts.cleanups)
	}
}

func TestABusyHeadDoesNotHideItsWorkers(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.hosts.down["head"] = true
	dir := f.journal("req1", []string{"w1"}, true)
	f.passes(1)
	if strings.Join(f.hosts.cleanups, ",") != "head,w1" {
		t.Fatalf("cleanups %v", f.hosts.cleanups)
	}
	var progress map[string]hostRelease
	if err := readJSON(filepath.Join(dir, "released.json"), 1<<20, &progress); err != nil || !progress["w1"].Complete || progress["head"].settled() {
		t.Fatalf("progress %+v %v", progress, err)
	}
	// The head is retried later; the journal stays until every host released it.
	delete(f.hosts.down, "head")
	f.passes(1)
	if err := readJSON(filepath.Join(dir, "released.json"), 1<<20, &progress); err != nil || !progress["head"].Complete {
		t.Fatalf("progress %+v %v", progress, err)
	}
}

func TestHostsFailingEveryPassDoNotStarveLaterHostsOfOneJournal(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	workers := []string{"w1", "w2", "w3", "w4", "w5"}
	for i, w := range workers[2:] {
		f.service.config.Hosts[w] = Host{URL: "https://10.79.0.2" + string(rune('0'+i)) + ":8090", Certificate: f.config.Hosts["head"].Certificate,
			InstanceID: "4444444" + string(rune('0'+i)) + "-4444-4444-4444-444444444444"}
	}
	// The first four distinct hosts are unavailable in every pass; more hosts than one pass's calls.
	for _, h := range []string{"head", "w1", "w2", "w3"} {
		f.hosts.down[h] = true
	}
	dir := f.journal("req1", workers, true)
	f.passes(2)
	var progress map[string]hostRelease
	if err := readJSON(filepath.Join(dir, "released.json"), 1<<20, &progress); err != nil ||
		!progress["w4"].Complete || !progress["w5"].Complete {
		t.Fatalf("the reachable later hosts are not released within two passes: %+v %v (calls %v)", progress, err, f.hosts.cleanups)
	}
}

func TestAPerBuildRefusalDoesNotHideTheHostFromOtherJournals(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.journal("a1", []string{"w1"}, true, "head")
	late := f.journal("zz", []string{"w1"}, true, "head")
	f.hosts.refuse["a1-a1"] = true
	f.passes(1)
	var progress map[string]hostRelease
	if err := readJSON(filepath.Join(late, "released.json"), 1<<20, &progress); err != nil || !progress["w1"].Complete {
		t.Fatalf("a refusal of one build hid the host from a later journal: %+v %v", progress, err)
	}
}
