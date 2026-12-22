package buildcontext

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
	"golang.org/x/sys/unix"
)

func artifactFileName(data, ext string) string {
	name := lakehash.Hex(lakehash.Bytes([]byte(data)))
	if ext != "" {
		name += "." + ext
	}
	return name
}

func readTestArtifact(t *testing.T, path string) (string, os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return readIndexTestText(t, path), info.Mode()
}

func TestIngestMovesOnlyVerifiedNewArtifacts(t *testing.T) {
	store := t.TempDir()
	upper := filepath.Join(store, BuildsDirectoryName, "s1", "upper")
	artifacts := filepath.Join(store, "artifacts")
	if err := os.MkdirAll(upper, 0700); err != nil {
		t.Fatal(err)
	}
	// Existing store bytes stay in place and are never replaced.
	kept := artifactFileName("first writer", "olean")
	writeCacheTestFile(t, filepath.Join(artifacts, kept), "first writer", 0444)
	writeCacheTestFile(t, filepath.Join(upper, kept), "second writer", 0600)

	binary := artifactFileName("\x00binary\xffbytes", "olean")
	writeCacheTestFile(t, filepath.Join(upper, binary), "\x00binary\xffbytes", 0644)
	// Lake stores a text artifact as normalized text and names it Hash.ofText.
	text := lakehash.Hex(lakehash.Text("line\r\nnext\r\n")) + ".ilean"
	writeCacheTestFile(t, filepath.Join(upper, text), "line\nnext\n", 0644)
	bare := artifactFileName("no extension", "")
	writeCacheTestFile(t, filepath.Join(upper, bare), "no extension", 0644)

	rejected := map[string]string{}
	// Bytes that do not hash to the name.
	rejected[artifactFileName("other bytes", "olean")] = "planted bytes"
	// A text file that Lake did not normalize does not have the ofText name.
	rejected[lakehash.Hex(lakehash.Text("crlf\r\n"))+".ilean"] = "crlf\r\n"
	// Names outside Lake's form, including an interrupted atomic write.
	rejected["ABCDEF0123456789"] = "uppercase"
	rejected["0123456789abcdef.olean.tmp~"] = "temporary"
	rejected["not-a-hash.olean"] = "not a hash"
	rejected[artifactFileName("long", strings.Repeat("e", 33))] = "long"
	for name, data := range rejected {
		writeCacheTestFile(t, filepath.Join(upper, name), data, 0644)
	}
	// One inode with two names: the store gets its own copy, never the inode.
	twice := artifactFileName("twice", "c")
	writeCacheTestFile(t, filepath.Join(upper, twice), "twice", 0644)
	if err := os.Link(filepath.Join(upper, twice), filepath.Join(upper, "linked-twice")); err != nil {
		t.Fatal(err)
	}
	rejected["linked-twice"] = "twice"
	// Lake's interrupted downloads and atomic writes are skipped.
	for _, name := range []string{binary + ".tmp", artifactFileName("part", "part.tmp")} {
		writeCacheTestFile(t, filepath.Join(upper, name), "partial", 0644)
	}
	// A sandbox member that still holds an upper file cannot change what the
	// store keeps.
	late, err := os.OpenFile(filepath.Join(upper, binary), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Close()
	// Links, directories, FIFOs and whiteouts are not artifacts.
	outside := filepath.Join(t.TempDir(), "outside")
	writeCacheTestFile(t, outside, "outside", 0644)
	link := artifactFileName("outside", "olean")
	if err := os.Symlink(outside, filepath.Join(upper, link)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(upper, artifactFileName("dir", "")), 0700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(upper, artifactFileName("fifo", "")), 0600); err != nil {
		t.Fatal(err)
	}
	// Modes are the sandbox's choice: an unreadable file is rejected, and an
	// inaccessible overlay root does not stop the ingest.
	if os.Geteuid() != 0 {
		unreadable := artifactFileName("unreadable", "olean")
		writeCacheTestFile(t, filepath.Join(upper, unreadable), "unreadable", 0200)
		rejected[unreadable] = "unreadable"
	}
	if err := os.Chmod(upper, 0); err != nil {
		t.Fatal(err)
	}

	stats, err := IngestArtifacts(store, upper)
	if err != nil {
		t.Fatal(err)
	}
	want := IngestStats{Ingested: 4, Bytes: int64(len("\x00binary\xffbytes") + len("line\nnext\n") + len("no extension") + len("twice")), Existing: 1, Rejected: len(rejected), Ignored: 5}
	if stats != want {
		t.Fatalf("stats = %+v, want %+v", stats, want)
	}
	if _, err := late.WriteAt([]byte("tampered"), 0); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{binary: "\x00binary\xffbytes", text: "line\nnext\n", bare: "no extension", twice: "twice"} {
		got, mode := readTestArtifact(t, filepath.Join(artifacts, name))
		if got != data || mode.Perm() != 0444 || !mode.IsRegular() {
			t.Fatalf("%s: %q %v", name, got, mode)
		}
		stored, err := os.Lstat(filepath.Join(artifacts, name))
		if err != nil {
			t.Fatal(err)
		}
		source, err := os.Lstat(filepath.Join(upper, name))
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(stored, source) {
			t.Fatalf("%s shares its inode with the upper file", name)
		}
	}
	for _, name := range []string{binary + ".tmp", artifactFileName("part", "part.tmp")} {
		if _, err := os.Lstat(filepath.Join(artifacts, name)); !os.IsNotExist(err) {
			t.Fatalf("temporary %s entered the store: %v", name, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(upper))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the private copies were not removed: %v, %v", entries, err)
	}
	if got, _ := readTestArtifact(t, filepath.Join(artifacts, kept)); got != "first writer" {
		t.Fatalf("an existing artifact was replaced: %q", got)
	}
	for _, name := range append(mapKeys(rejected), link, artifactFileName("dir", ""), artifactFileName("fifo", "")) {
		if _, err := os.Lstat(filepath.Join(artifacts, name)); !os.IsNotExist(err) {
			t.Fatalf("%s entered the store: %v", name, err)
		}
	}
	if got := readIndexTestText(t, outside); got != "outside" {
		t.Fatalf("a link target changed: %q", got)
	}
}

func mapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func TestReclaimIngestsLeftoverBuildsUnderTheLock(t *testing.T) {
	store := t.TempDir()
	if err := ReclaimBuilds(store, nil); err != nil {
		t.Fatalf("a store without builds: %v", err)
	}
	dir := BuildOverlayDirectory(store, "crashed")
	upper := filepath.Join(dir, "upper")
	name := artifactFileName("left behind", "ltar")
	writeCacheTestFile(t, filepath.Join(upper, name), "left behind", 0600)
	// Overlayfs leaves work/work without permissions.
	work := filepath.Join(dir, "work", "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, filepath.Join(work, "scratch"), "", 0600)
	if err := os.Chmod(work, 0); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(store, BuildsDirectoryName, "stray-file")
	writeCacheTestFile(t, stray, "", 0600)

	lock, err := Lock(filepath.Join(store, "cuenca.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := ReclaimBuilds(store, nil); !errors.Is(err, ErrStoreBusy) {
		t.Fatalf("reclaim ran beside a lock holder: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(upper, name)); err != nil {
		t.Fatalf("a busy store changed: %v", err)
	}
	lock.Close()

	if err := ReclaimBuilds(store, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := readTestArtifact(t, filepath.Join(store, "artifacts", name)); got != "left behind" {
		t.Fatalf("reclaimed artifact = %q", got)
	}
	for _, path := range []string{dir, stray} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
}

func TestBuildOverlayFinishKeepsLakeResultAndUnsettledDirectories(t *testing.T) {
	store := t.TempDir()
	lakeErr := &exec.ExitError{}
	name := artifactFileName("built", "olean")

	o, err := openBuildOverlay(&CacheProfile{Directory: store}, "unsettled", nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, filepath.Join(o.upper, name), "built", 0600)
	if got := o.finish(lakeErr, false, nil); got != error(lakeErr) {
		t.Fatalf("an unsettled phase changed Lake's result: %v", got)
	}
	if _, err := os.Lstat(filepath.Join(o.upper, name)); err != nil {
		t.Fatalf("an unsettled phase lost its upper directory: %v", err)
	}

	// The next phase reclaims the leftover under the lock before it starts.
	o, err = openBuildOverlay(&CacheProfile{Directory: store}, "settled", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(BuildOverlayDirectory(store, "unsettled")); !os.IsNotExist(err) {
		t.Fatalf("the leftover was not reclaimed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(store, "artifacts", name)); err != nil {
		t.Fatalf("the leftover's artifact was lost: %v", err)
	}
	other := artifactFileName("failed module's sibling", "ilean")
	writeCacheTestFile(t, filepath.Join(o.upper, other), "failed module's sibling", 0600)
	// A failed Lake build still ingests what it wrote and keeps its error.
	var exit *exec.ExitError
	if got := o.finish(lakeErr, true, nil); !errors.As(got, &exit) || exit != lakeErr {
		t.Fatalf("Lake's result was replaced: %v", got)
	}
	if _, err := os.Lstat(filepath.Join(store, "artifacts", other)); err != nil {
		t.Fatalf("a failed build's artifact was not ingested: %v", err)
	}
	if _, err := os.Lstat(o.dir); !os.IsNotExist(err) {
		t.Fatalf("the settled build directory remains: %v", err)
	}

	// An ingest failure keeps the directory and reports both results.
	o, err = openBuildOverlay(&CacheProfile{Directory: store}, "failing", nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, filepath.Join(o.upper, artifactFileName("pending", "ltar")), "pending", 0600)
	if err := os.Rename(filepath.Join(store, "artifacts"), filepath.Join(store, "artifacts.moved")); err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, filepath.Join(store, "artifacts"), "not a directory", 0600)
	got := o.finish(lakeErr, true, nil)
	if got == nil || !errors.As(got, &exit) || !strings.Contains(got.Error(), "ingest Lake artifacts") {
		t.Fatalf("ingest failure: %v", got)
	}
	if _, err := os.Lstat(filepath.Join(o.upper, artifactFileName("pending", "ltar"))); err != nil {
		t.Fatalf("a failed ingest lost a pending artifact: %v", err)
	}
}

// A build that does not publish cannot place an artifact where a publishing
// build reads: it writes to its own layer, which later builds of its kind see
// below the published one. A crash of such a build does not change that.
func TestUnpublishedArtifactsStayApart(t *testing.T) {
	store := t.TempDir()
	unpublished := &CacheProfile{Directory: store, Sandbox: &LakeSandbox{}}
	publishing := &CacheProfile{Directory: store, Sandbox: &LakeSandbox{}, Publishes: true}
	published, own := filepath.Join(store, "artifacts"), filepath.Join(store, UnpublishedDirectoryName, "artifacts")
	for i, settled := range []bool{true, false} {
		name := artifactFileName(fmt.Sprint("patch ", i), "olean")
		o, err := openBuildOverlay(unpublished, fmt.Sprint("patch-", i), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(o.lowers, []string{own, published}) {
			t.Fatalf("an unpublished build reads %v", o.lowers)
		}
		writeCacheTestFile(t, filepath.Join(o.upper, name), fmt.Sprint("patch ", i), 0600)
		if err := o.finish(nil, settled, nil); err != nil {
			t.Fatal(err)
		}
		if err := ReclaimBuilds(store, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(own, name)); err != nil {
			t.Fatalf("the artifact of an unpublished build was lost: %v", err)
		}
	}
	o, err := openBuildOverlay(publishing, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.lowers, []string{published}) {
		t.Fatalf("a publishing build reads %v", o.lowers)
	}
	if entries, err := os.ReadDir(published); err != nil || len(entries) != 0 {
		t.Fatalf("an unpublished build wrote to the published layer: %v %v", entries, err)
	}
	if err := o.finish(nil, true, nil); err != nil {
		t.Fatal(err)
	}
}
