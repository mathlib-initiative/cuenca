package cacheservice

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// TestCatalogKeepsSelectedAndRecentMaps runs publications that advance the
// selection while an earlier publication waits for its head. A replaced map
// stays for mapRetention, for the profile sync of the heads; the current map
// stays; maps whose selection ended more than mapRetention ago go.
func TestCatalogKeepsSelectedAndRecentMaps(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`))
	first := f.installedProfile().Mappings[1].SHA256
	// A map whose selection ended long ago.
	old := filepath.Join(f.projectDir(), strings.Repeat("9", 64)+".jsonl")
	if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	long := time.Now().Add(-mapRetention - time.Hour)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	// The build of "waiting" selected the first map; its head lacks an
	// output, so its publication waits. The build of "next" publishes and
	// ends the selection of the first map.
	f.job("waiting", mapOf(t, `["00000000000000c1","00000000000000c1.olean"]`), false, "")
	f.hosts.head["00000000000000c2.olean"] = []byte("next output")
	f.job("next", mapOf(t, `["00000000000000c2","00000000000000c2.olean"]`), false, "")
	f.once()
	if len(f.acks("published")) != 1 || f.installedProfile().Mappings[1].SHA256 == first {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	f.service.pruneCatalog(time.Now())
	f.service.report(context.Background())
	if _, err := os.Stat(filepath.Join(f.projectDir(), first+".jsonl")); err != nil {
		t.Fatalf("a recently replaced map went: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("an old map stays: %v", err)
	}
	status := f.controller.status
	if status == nil || status.Catalog.Removed != 1 || status.Catalog.Kept != 1 || status.Catalog.Error != "" || status.Journals != 2 ||
		status.JournalBytes == 0 || status.MaxLedgerEntries != MaxLedgerEntries || len(status.Projects) != 1 || status.Projects[0].Name != "rh" ||
		status.Projects[0].LedgerEntries != 1 {
		t.Fatalf("status %+v", status)
	}
	selected := f.installedProfile().Mappings[1]
	info, err := os.Stat(selected.Path)
	if err != nil || status.Projects[0].AcceptedMapBytes[environment] != info.Size() {
		t.Fatalf("accepted map bytes %v: %v", status.Projects[0].AcceptedMapBytes, err)
	}
	// The head gains the output: the waiting publication merges onto the current map.
	f.hosts.head["00000000000000c1.olean"] = []byte("waiting output")
	f.once()
	if len(f.acks("published")) != 2 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	// After mapRetention, only the selected maps stay.
	current := f.installedProfile().Mappings[1].SHA256
	f.service.pruneCatalog(time.Now().Add(mapRetention + time.Minute))
	catalog, accepted := f.service.catalog, f.service.accepted
	maps, _ := filepath.Glob(filepath.Join(f.projectDir(), "*.jsonl"))
	if catalog.Removed != 2 || catalog.Kept != 0 || len(maps) != 1 || filepath.Base(maps[0]) != current+".jsonl" || accepted["rh"][environment] == 0 {
		t.Fatalf("catalog %+v, maps %v", catalog, maps)
	}
	if _, err := os.Stat(filepath.Join(f.projectDir(), "profile.json")); err != nil {
		t.Fatal(err)
	}
}

// A publication whose plan was sealed before the project's catalog started
// over writes no revision map: it is refused before that step.
func TestPublicationOfAnEarlierGenerationWritesNoRevisionMap(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	f.hosts.head["00000000000000c1.olean"] = []byte("output")
	f.job("sealed", mapOf(t, `["00000000000000c1","00000000000000c1.olean"]`), false, commit)
	// The revision map cannot be written: the plan is sealed, and the publication waits.
	f.store.Fail["put"] = fmt.Errorf("map unavailable")
	f.once()
	if len(f.acks("retryable")) != 1 || !exists(filepath.Join(f.service.journal("sealed-a1"), "plan.json")) {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	delete(f.store.Fail, "put")
	p := f.installedProfile()
	p.CatalogGeneration = strings.Repeat("3", 32)
	raw, _ := json.Marshal(p)
	if err := os.WriteFile(filepath.Join(f.projectDir(), "profile.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	f.once()
	key, _ := RevisionKey("owner/repo", f.config.Platform, "leanprover/lean4:v4.37.0-rc1", commit, false)
	if len(f.acks("refused")) != 1 || len(f.acks("published")) != 0 {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	if _, ok := f.store.Object(key); ok {
		t.Fatal("a refused publication wrote the revision map")
	}
}

// A head with a stale replica starts from its template and compiles nothing.
// Its publication still exports, and writes as the commit's revision map, the
// catalog's current map: the build's outputs merge onto the current selection
// of its catalog generation, not onto the older map that the build read.
func TestStaleBuildPublishesTheCurrentCatalogMap(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	job := f.job("stale", mapOf(t), false, commit)
	current := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`, `["00000000000000a2","00000000000000a2.olean"]`)
	f.service.ledgers["rh"].Record([]Entry{artifactOf("00000000000000a1.ltar", []byte("one")).entry(), artifactOf("00000000000000a2.olean", []byte("two")).entry()})
	f.installProfile(current)
	f.once()
	acks := f.acks("published")
	if len(acks) != 1 || acks[0].AcceptedArtifacts == nil || *acks[0].AcceptedArtifacts != 2 || acks[0].AcceptedMapSHA256 != digest(current.Encode()) {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	query := "?request_id=stale&accepted_map_sha256=" + acks[0].AcceptedMapSHA256
	if w := serve(t, f.service.ExportHandler(headerRole), "GET", "/v1/publications/"+job.Attempt+"/map"+query, "127.0.0.1", servicetls.RoleController, ""); w.Code != http.StatusOK ||
		w.Body.String() != string(current.Encode()) {
		t.Fatalf("export %d %q", w.Code, w.Body)
	}
	key, _ := RevisionKey("owner/repo", f.config.Platform, "leanprover/lean4:v4.37.0-rc1", commit, false)
	if revision, ok := f.store.Object(key); !ok || digest(revision) != digest(current.Encode()) {
		t.Fatalf("revision map %q", revision)
	}
}

// A project without a profile for a cache key has nothing to prune: no error
// and no lock file.
func TestCatalogSkipsAbsentProfileDirectories(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.service.config.Projects["other"] = Project{Store: "private", Scope: "owner/other"}
	f.service.pruneCatalog(time.Now())
	lock := filepath.Join(f.config.Profiles, environment, ".other-advance.lock")
	if _, err := os.Lstat(lock); !os.IsNotExist(err) || f.service.catalog.Error != "" {
		t.Fatalf("catalog %+v, lock %v", f.service.catalog, err)
	}
}

// A publication keeps the catalog generation of the profile. A build that
// read its profile before the project's catalog started over is refused, and
// the new catalog stays as it is.
func TestPublicationOfAnotherCatalogGenerationIsRefused(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	generation := func(value string) {
		p := f.installedProfile()
		p.CatalogGeneration = value
		raw, _ := json.Marshal(p)
		if err := os.WriteFile(filepath.Join(f.projectDir(), "profile.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	first, second := strings.Repeat("1", 32), strings.Repeat("2", 32)
	generation(first)
	f.hosts.head["00000000000000c1.olean"] = []byte("first")
	f.job("same", mapOf(t, `["00000000000000c1","00000000000000c1.olean"]`), false, "")
	f.once()
	if len(f.acks("published")) != 1 || f.installedProfile().CatalogGeneration != first {
		t.Fatalf("acks %+v, profile %+v", f.controller.acks, f.installedProfile())
	}
	f.job("old", mapOf(t, `["00000000000000c2","00000000000000c2.olean"]`), false, "")
	generation(second)
	before, err := os.ReadFile(filepath.Join(f.projectDir(), "profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.once()
	refused := f.acks("refused")
	if len(refused) != 1 || len(f.acks("retryable")) != 0 || !strings.Contains(refused[0].Error, "started over") {
		t.Fatalf("acks %+v", f.controller.acks)
	}
	if after, _ := os.ReadFile(filepath.Join(f.projectDir(), "profile.json")); string(after) != string(before) {
		t.Fatal("a refused publication changed the profile")
	}
}
