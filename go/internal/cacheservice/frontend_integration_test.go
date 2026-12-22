package cacheservice

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

// Consume the actual packs produced by TestInstalledFrontends. Use the
// publication service with its in-memory object store and simulated hosts.
func TestInstalledPublication(t *testing.T) {
	dir := os.Getenv("CUENCA_TEST_PACKS")
	if dir == "" {
		t.Skip("no installed frontend outputs")
	}
	var previous []byte
	frontends := []string{"default"}
	if other := os.Getenv("CUENCA_TEST_ALTERNATE"); other != "" {
		frontends = append(frontends, other)
	}
	for _, name := range frontends {
		root := filepath.Join(dir, name)
		outputs, err := lakemap.Parse(mustRead(t, filepath.Join(root, "outputs.jsonl")))
		if err != nil || outputs.Len() == 0 {
			t.Fatalf("%s: invalid output map: %v", name, err)
		}
		f := newFixture(t, Project{Store: "private", Scope: "owner/repo", RevisionMaps: true}, lakemap.New())
		names, err := outputs.ArtifactNames()
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range names {
			f.hosts.head[item] = mustRead(t, filepath.Join(root, item))
		}
		job := f.job("req1", outputs, false, commit)
		f.once()
		acks := f.acks("published")
		if len(acks) != 1 || acks[0].AcceptedArtifacts == nil || *acks[0].AcceptedArtifacts != len(names) {
			t.Fatalf("%s: expected %d artifacts, got %+v", name, len(names), acks)
		}
		key, err := RevisionKey("owner/repo", f.config.Platform, job.Toolchain, commit, false)
		if err != nil {
			t.Fatal(err)
		}
		revision, ok := f.store.Object(key)
		if !ok || !bytes.Equal(revision, outputs.Encode()) || previous != nil && !bytes.Equal(previous, revision) {
			t.Fatalf("%s: published revision differs", name)
		}
		previous = revision
		for _, item := range names {
			blob, ok := f.store.Object("artifacts/owner/repo/" + lakemap.LakeHash(item) + ".art")
			if !ok || !bytes.Equal(blob, f.hosts.head[item]) {
				t.Fatalf("%s: artifact differs: %s", name, item)
			}
		}
	}
}
