package buildcontext

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceMapRecordImportsOnlyTheDelta(t *testing.T) {
	desc, p, outputs, tc := cacheBuildFixture(t)
	dir := filepath.Dir(desc)
	indexTestProfile(t, p, filepath.Join(dir, "work"))
	tailTestLake(t, tc)
	cleanupMappingIndexTrees(t, p.Directory)
	setTestMap(t, p, 0, tailHeader+tailLine(1, "base")+tailLine(2, "base"))
	setTestMap(t, p, 1, tailHeader+tailLine(2, "overlay")+tailLine(3, "overlay"))
	recorded, calls := filepath.Join(dir, TemplateMaps), filepath.Join(dir, "calls")
	entry := func(n int) string { return fmt.Sprintf("%016x.json", n) }
	imports := func() int { return strings.Count("\n"+readIndexTestText(t, calls), "\ncache|") }
	var log bytes.Buffer
	build := func(tail string, args []string, extra ...string) (string, error) {
		t.Helper()
		setTestMap(t, p, 2, tail)
		log.Reset()
		if err := os.Remove(calls); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := buildWithCache(t.Context(), desc, args, append(indexTestEnvironment(dir), extra...), p, outputs, &log, &log); err != nil {
			return "", err
		}
		return readIndexTestText(t, outputs), nil
	}
	mustBuild := func(tail string, delta bool) string {
		t.Helper()
		dump, err := build(tail, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(log.String(), "index="+templateDelta+" prefix_maps=2 tail_maps=1 ") != delta {
			t.Fatalf("want delta import %t: %s", delta, &log)
		}
		// Every successful build of the default targets leaves the record of its maps.
		w, _ := workspaceMapsOf(Description{CacheKey: p.CacheKey}, p)
		if again := prepareWorkspaceMapDelta(recorded, Description{CacheKey: p.CacheKey}, p, []string{p.Mappings[0].Path, p.Mappings[1].Path, p.Mappings[2].Path}, dir); !again.ok || again.entries != 0 || again.prefix != 2 {
			t.Fatalf("the build left no record of its maps %+v: %+v", w, again)
		}
		if _, err := os.Lstat(filepath.Join(dir, templateMapsStage)); !os.IsNotExist(err) {
			t.Fatalf("a record stage remains: %v", err)
		}
		return dump
	}

	// A new workspace imports every map.
	first := tailHeader + tailLine(3, "p1") + tailLine(4, "p1")
	if dump := mustBuild(first, false); !strings.Contains(dump, entry(1)) || !strings.Contains(dump, entry(4)) {
		t.Fatalf("first build did not import every map: %s", dump)
	}

	// The same maps: no import, and an empty view.
	if dump := mustBuild(first, true); dump != tailHeader || !strings.Contains(log.String(), "delta_entries=0 ") || imports() != 0 {
		t.Fatalf("an unchanged map set was imported: %q\n%s\n%s", dump, &log, readIndexTestText(t, calls))
	}

	// One changed and one new entry: only they enter the view.
	second := tailHeader + tailLine(3, "p1") + tailLine(4, "p2") + tailLine(5, "p2")
	dump := mustBuild(second, true)
	if !strings.Contains(log.String(), "delta_entries=2 ") || imports() != 1 || !strings.Contains(readIndexTestText(t, calls), templateDeltaFile) {
		t.Fatalf("delta was not imported once: %s\n%s", &log, readIndexTestText(t, calls))
	}
	if strings.Count(dump, ".json ") != 2 || !strings.Contains(dump, entry(4)+" --service=private --scope=cuenca/tree ") || !strings.Contains(dump, entry(5)) {
		t.Fatalf("view does not hold exactly the delta: %s", dump)
	}

	// A build of named targets, and a failed build, keep the record before
	// them: the next build imports the delta against it again.
	if _, err := build(second, []string{"Target"}); err != nil || !strings.Contains(log.String(), "index="+templateDelta+" ") {
		t.Fatalf("build of a named target: %v\n%s", err, &log)
	}
	if mustBuild(second, true); !strings.Contains(log.String(), "delta_entries=0 ") {
		t.Fatalf("a build of named targets changed the record: %s", &log)
	}
	third := second + tailLine(6, "p3")
	if _, err := build(third, nil, "CACHE_TEST_IMPORT_FAIL=yes"); err == nil {
		t.Fatal("failed delta import was ignored")
	}
	if mustBuild(third, true); !strings.Contains(log.String(), "delta_entries=1 ") || imports() != 1 {
		t.Fatalf("the build after a failed one did not import the delta against the older record: %s", &log)
	}

	// An undefined delta gives the ordinary import.
	removed := tailHeader + tailLine(3, "p1") + tailLine(5, "p2")
	dump = mustBuild(removed, false)
	if !strings.Contains(log.String(), "workspace map record not used: an input hash left the tail") || !strings.Contains(dump, entry(1)) || strings.Contains(dump, entry(4)) {
		t.Fatalf("a removed hash did not give the full import: %s\n%s", &log, dump)
	}
	writeCacheTestFile(t, filepath.Join(recorded, tailMapName(0)), tailHeader, 0600)
	if mustBuild(removed+tailLine(7, "p4"), false); !strings.Contains(log.String(), "digest mismatch") {
		t.Fatalf("a corrupted recorded map was used: %s", &log)
	}
	setTestMap(t, p, 0, tailHeader+tailLine(1, "base2"))
	if mustBuild(removed+tailLine(7, "p4"), false); !strings.Contains(log.String(), "different maps before the profile route") {
		t.Fatalf("a changed public map was skipped: %s", &log)
	}
	p.Scope = "cuenca/other"
	if mustBuild(removed+tailLine(7, "p4"), false); !strings.Contains(log.String(), "different environment, configuration or route") {
		t.Fatalf("another route used the record: %s", &log)
	}
	if err := os.RemoveAll(recorded); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, recorded); err != nil {
		t.Fatal(err)
	}
	if mustBuild(removed+tailLine(7, "p4"), false); !strings.Contains(log.String(), "unreadable record") {
		t.Fatalf("a link was read as a record: %s", &log)
	}
}
