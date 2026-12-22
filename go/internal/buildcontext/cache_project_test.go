package buildcontext

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
)

// Two projects share one store. Each keeps its own warm indices, so the
// sequence A, B, A, B reuses both private generations in the second round.
func TestProjectIndicesSurviveAnotherProjectsBuild(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	if !btrfs.Supported(dir) {
		t.Skip("test requires a Btrfs temporary directory")
	}
	indexTestProfile(t, p, filepath.Join(dir, "work"))
	indexTestLake(t, tc)
	cleanupMappingIndexTrees(t, p.Directory)
	rh, tauceti := *p, *p
	rh.Project, tauceti.Project = "rh", "tauceti"
	// Another public map gives the second project another index key.
	tauceti.Mappings = append([]CacheMapping(nil), p.Mappings...)
	tauceti.Mappings[1].Path += "-tauceti"
	tauceti.Mappings[1].SHA256 = mappingPin("tauceti overlay\n")
	writeCacheTestFile(t, tauceti.Mappings[1].Path, "tauceti overlay\n", 0600)
	for _, project := range []string{"rh", "tauceti"} {
		cleanupMappingIndexTrees(t, filepath.Join(p.Directory, "projects", project))
	}
	base := indexTestEnvironment(dir)
	steps := []*CacheProfile{&rh, &tauceti, &rh, &tauceti}
	modes := []string{"index=miss", "index=miss", "index=tail-hit", "index=tail-hit"}
	for i, profile := range steps {
		var log bytes.Buffer
		if err := buildWithCache(t.Context(), desc, nil, base, profile, outputs, &log, &log); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), modes[i]) {
			t.Fatalf("build %d of %s: want %s: %s", i, profile.Project, modes[i], &log)
		}
	}
	for _, project := range []string{"rh", "tauceti"} {
		for _, name := range []string{publicIndexName, privateIndexName} {
			if _, err := os.Lstat(filepath.Join(p.Directory, "projects", project, name, "key")); err != nil {
				t.Fatalf("%s lacks its %s: %v", project, name, err)
			}
		}
	}
	for _, name := range []string{publicIndexName, privateIndexName, publicIndexWork} {
		if _, err := os.Lstat(filepath.Join(p.Directory, name)); !os.IsNotExist(err) {
			t.Fatalf("a project build used the legacy %s: %v", name, err)
		}
	}
}
