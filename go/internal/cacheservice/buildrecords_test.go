package cacheservice

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

func buildRecord(request, key, content string) controller.BuildRecordUpload {
	sum := sha256.Sum256([]byte(content))
	return controller.BuildRecordUpload{RequestID: request, Key: key, SHA256: hex.EncodeToString(sum[:]), Record: []byte(content)}
}

func TestBuildRecordsAreCopiedAndConfirmed(t *testing.T) {
	f := newFixture(t, Project{Store: "public", Scope: "owner/repo", RevisionMaps: true}, mapOf(t))
	private := f.stores[f.config.BuildRecordsStore].(*objectstore.Memory)
	good := buildRecord("done", "2027/01/done.json", "{\n  \"version\": 1\n}\n")
	wrongDigest := buildRecord("bad", "2027/01/bad.json", "{}")
	wrongDigest.SHA256 = good.SHA256
	f.controller.buildRecords = []controller.BuildRecordUpload{
		good, wrongDigest,
		buildRecord("other", "2027/01/done.json", "{}"),     // the key names another request
		buildRecord("escape", "../escape.json", "{}"),       // not a record key
		buildRecord("long-name", "2027/01/name.json", "{}"), // shorter key than the name
	}
	f.service.copyBuildRecords(t.Context())
	if data, ok := private.Object(BuildRecordPrefix + "2027/01/done.json"); !ok || string(data) != string(good.Record) {
		t.Fatalf("copied record: %q %v", data, ok)
	}
	if private.Keys() != 1 || f.store.Keys() != 0 {
		t.Fatalf("records: %d private objects, %d public objects", private.Keys(), f.store.Keys())
	}
	if len(f.controller.recordAcks) != 1 || f.controller.recordAcks[0] != "done" || len(f.controller.buildRecords) != 4 {
		t.Fatalf("acks %v, left %d", f.controller.recordAcks, len(f.controller.buildRecords))
	}
}
