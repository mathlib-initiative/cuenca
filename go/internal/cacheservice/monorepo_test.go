package cacheservice

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

func TestLargeCacheCatalog(t *testing.T) {
	c := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t)).config
	for i := range 40 {
		name := fmt.Sprintf("package-%d", i)
		store := c.Stores["private"]
		store.Bucket = name
		c.Stores[name] = store
		c.Projects[name] = Project{Store: name, Scope: "owner/" + name, RevisionMaps: true}
		c.Projects[name+"-sibling"] = c.Projects[name]
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryNeedsOneDestination(t *testing.T) {
	f := newFixture(t, Project{Scope: "Owner/repo", RevisionMaps: true}, mapOf(t))
	c := f.config
	c.Projects["second"] = c.Projects["rh"]
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Project{
		{Store: "private", Scope: "owner/repo", RevisionMaps: true},
		{Store: "public", Scope: "Owner/repo", RevisionMaps: true},
		{Store: "private", Scope: "Owner/repo", RevisionMaps: false},
		{Store: "private", Scope: "Owner/repo", RevisionMaps: true, PlatformIndependent: true},
	} {
		c.Projects["second"] = bad
		if err := c.Validate(); err == nil {
			t.Fatalf("accepted conflicting publication settings: %+v", bad)
		}
	}
}

// Start with an existing single-package deployment. Add another package
// without moving the first ledger, changing the revision key or copying data.
func addSibling(t *testing.T, f *fixture) *fixture {
	t.Helper()
	f.service.Close()
	f.config.Projects["second"] = f.config.Projects[f.project]
	if err := f.config.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := New(f.config, f.stores, f.controller, f.hosts, f.service.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	f.service = s
	other := *f
	other.project = "second"
	other.installProfile(mapOf(t))
	return &other
}

func TestMonorepoPublication(t *testing.T) {
	f := newFixture(t, Project{Store: "public", Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	a := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`)
	b := mapOf(t, `["00000000000000b1","00000000000000b1.ltar"]`)
	c := mapOf(t, `["00000000000000c1","00000000000000c1.ltar"]`)
	f.hosts.head["00000000000000a1.ltar"] = []byte("original")
	f.hosts.head["00000000000000b1.ltar"] = []byte("sibling")
	f.hosts.head["00000000000000c1.ltar"] = []byte("later")
	job := f.job("original", a, false, commit)
	f.once()
	key, err := RevisionKey("owner/repo", f.config.Platform, job.Toolchain, commit, false)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want lakemap.Map) {
		t.Helper()
		raw, ok := f.store.Object(key)
		if !ok || digest(raw) != digest(want.Encode()) {
			t.Fatalf("unexpected revision at %s: %s", key, raw)
		}
	}
	check(a)
	g := addSibling(t, f)
	// Both builds are ready together. The sibling fails at the map PUT,
	// the original publishes, then the sibling retries against the new map.
	g.job("sibling", b, false, commit)
	f.job("later", c, false, commit)
	f.store.Fail["put"] = errors.New("interrupted write")
	f.once()
	check(lakemap.Merge(a, c))
	f.once()
	check(lakemap.Merge(lakemap.Merge(a, c), b))
	if len(f.acks("published")) != 3 || f.store.Calls["upload"] != 3 {
		t.Fatalf("acks %v calls %v", f.controller.acks, f.store.Calls)
	}
	for project, want := range map[*fixture]lakemap.Map{f: lakemap.Merge(a, c), g: b} {
		selected := project.installedProfile().Mappings[1]
		if selected.SHA256 != digest(want.Encode()) || filepath.Dir(selected.Path) != project.projectDir() {
			t.Fatalf("%s accepted another package's outputs", project.project)
		}
	}
	h, err := f.service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"00000000000000a1", "00000000000000b1", "00000000000000c1"} {
		w := serve(t, h, "GET", "/artifacts/owner/repo/"+hash+".art", "10.79.0.20", "", "")
		if w.Code != http.StatusFound {
			t.Fatalf("gateway for %s: %d", hash, w.Code)
		}
	}
	// Export grants still require membership in this attempt's accepted map.
	path := "/v1/publications/" + job.Attempt + "/read?request_id=original&accepted_map_sha256=" + digest(a.Encode())
	w := serve(t, f.service.ExportHandler(headerRole), "POST", path, "127.0.0.1", servicetls.RoleController, `{"artifacts":["00000000000000b1.ltar"]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected refusal for sibling artifact, got %d", w.Code)
	}
}

func TestMonorepoSharedArtifact(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	g := addSibling(t, f)
	shared := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`)
	f.hosts.head["00000000000000a1.ltar"] = []byte("common")
	f.job("first", shared, false, commit)
	f.once()
	g.job("second", shared, false, commit)
	f.once()
	if len(f.acks("published")) != 2 || f.store.Calls["upload"] != 1 {
		t.Fatalf("acks %v calls %v", f.controller.acks, f.store.Calls)
	}
	for _, project := range []string{f.project, g.project} {
		entry, ok := f.service.ledgers[project].Lookup("00000000000000a1")
		if !ok || entry.SHA256 != digest([]byte("common")) {
			t.Fatalf("missing shared artifact in %s", project)
		}
	}
}

func TestMonorepoConflictingArtifact(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	g := addSibling(t, f)
	output := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`)
	f.hosts.head["00000000000000a1.ltar"] = []byte("first")
	f.job("first", output, false, commit)
	f.once()
	f.hosts.head["00000000000000a1.ltar"] = []byte("different")
	g.job("second", output, false, commit)
	f.once()
	if len(f.acks("refused")) != 1 || f.store.Calls["upload"] != 1 || f.service.ledgers[g.project].Len() != 0 {
		t.Fatalf("acks %v calls %v", f.controller.acks, f.store.Calls)
	}
}

func TestOversizedMapIsTerminal(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	f.job("large", mapOf(t), false, commit)
	f.store.Fail["put"] = errors.New("temporary failure")
	f.once()
	if len(f.acks("retryable")) != 1 {
		t.Fatalf("expected a deferred publication, got %v", f.controller.acks)
	}
	// Another job can grow the repository map before the deferred job resumes.
	// Exercise the byte boundary without allocating a 128 MiB map.
	if err := checkMapSize("selected native map", lakemap.MaxBytes); err != nil {
		t.Fatal(err)
	}
	f.store.Fail["put"] = checkMapSize("merged repository map", lakemap.MaxBytes+1)
	f.once()
	if len(f.acks("refused")) != 1 {
		t.Fatalf("acks %v", f.controller.acks)
	}
}

func TestRevisionMergeRetriesAfterConcurrentPublication(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	key := "revisions/owner/repo/" + commit + ".jsonl"
	a := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`)
	b := mapOf(t, `["00000000000000b1","00000000000000b1.ltar"]`)
	ledger := f.service.ledgers["rh"]
	if err := ledger.Record([]Entry{artifactOf("00000000000000a1.ltar", []byte("a")).entry()}); err != nil {
		t.Fatal(err)
	}
	// Another publisher wins the first conditional create.
	f.store.BeforePut = func(k string) {
		f.store.BeforePut = nil
		f.store.Set(k, b.Encode(), map[string]string{"publisher": revisionPublisher, "sha256": digest(b.Encode())})
	}
	sha, err := f.service.repository(f.project).publishRevision(t.Context(), ledger, key, a)
	want := digest(lakemap.Merge(a, b).Encode())
	if err != nil || sha != want || f.store.Calls["put"] != 2 {
		t.Fatalf("merge after conflict: %s %v %v", sha, err, f.store.Calls)
	}
}
