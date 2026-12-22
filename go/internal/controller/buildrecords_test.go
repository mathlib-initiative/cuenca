package controller

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEndedRequestLeavesABuildRecordUntilItIsCopied(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, config(), m1)
	h.submit(h.request("done"))
	h.step()
	if records, err := h.c.BuildRecordUploads(publisher(h)); err != nil || len(records) != 0 {
		t.Fatalf("a running request has a build record: %v %v", records, err)
	}
	m1.end("done-a1", "succeeded", "", "")
	h.step()
	end := h.get("done").Ended.UTC()
	key := end.Format("2006/01") + "/done.json"
	path := filepath.Join(h.root, "build-records", filepath.FromSlash(key))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record BuildRecord
	if err := strictDecode(raw, &record); err != nil || record.Version != BuildRecordVersion ||
		record.ObservationVersion != ObservationVersion || record.Request.Request.RequestID != "done" ||
		record.Request.State != StateSucceeded || len(record.Request.Attempts) != 1 {
		t.Fatalf("build record: %s %v", raw, err)
	}
	if _, err := h.c.BuildRecordUploads(Principal{Name: "agent"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another principal lists build records: %v", err)
	}
	records, err := h.c.BuildRecordUploads(publisher(h))
	if err != nil || len(records) != 1 || records[0].RequestID != "done" || records[0].Key != key || string(records[0].Record) != string(raw) {
		t.Fatalf("uploads: %+v %v", records, err)
	}
	// The record travels as its exact bytes.
	wire, _ := json.Marshal(records[0])
	var back BuildRecordUpload
	if json.Unmarshal(wire, &back) != nil || string(back.Record) != string(raw) {
		t.Fatal("the record bytes changed in transit")
	}
	if err := h.c.AckBuildRecord(publisher(h), "done", BuildRecordAck{SHA256: "0"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("an ack of another digest: %v", err)
	}
	if err := h.c.AckBuildRecord(publisher(h), "done", BuildRecordAck{SHA256: records[0].SHA256}); err != nil {
		t.Fatal(err)
	}
	if records, _ := h.c.BuildRecordUploads(publisher(h)); len(records) != 0 {
		t.Fatalf("a copied record is listed again: %+v", records)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a copied record stays on the control node: %v", err)
	}
	// A later change of the final record writes and lists it again.
	r := h.get("done")
	r.Attempts[0].CleanupReconciliation = &CleanupReconciliation{Attempt: "done-a1", VerifiedAt: h.now}
	if err := h.store.Save(*r); err != nil {
		t.Fatal(err)
	}
	h.step()
	if records, _ := h.c.BuildRecordUploads(publisher(h)); len(records) != 1 || records[0].SHA256 == "" {
		t.Fatalf("a changed record is not listed: %+v", records)
	}
	// A record that is not copied outlives the request.
	h.advance(8 * day)
	if _, err := h.c.Get(h.agent, "done"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the request is still known: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("an unsent build record left with its request: %v", err)
	}
}

func TestBuildRecordMarksSurviveAReopenedStore(t *testing.T) {
	root := t.TempDir()
	s, err := OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	for _, name := range []string{"ended", "waiting"} {
		if _, _, err := s.Submit(stored(name), now); err != nil {
			t.Fatal(err)
		}
	}
	ended, _ := s.Load("ended")
	ended.State, ended.Ended = StateFailed, now
	if err := s.Save(ended); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = OpenStore(root); err != nil {
		t.Fatal(err)
	}
	if names, err := s.PendingBuildRecords(10); err != nil || len(names) != 1 || names[0] != "ended" {
		t.Fatalf("pending: %v %v", names, err)
	}
	if err := s.WriteBuildRecord("ended"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	// A written record leaves the pending list.
	if s, err = OpenStore(root); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if names, _ := s.PendingBuildRecords(10); len(names) != 0 {
		t.Fatalf("still pending: %v", names)
	}
	if uploads, err := s.UnsentBuildRecords(10); err != nil || len(uploads) != 1 || uploads[0].Key != "2027/01/ended.json" {
		t.Fatalf("unsent: %+v %v", uploads, err)
	}
	// An ack that stops after it removed the record leaves the mark. The
	// record is then written and listed again.
	if err := os.Remove(filepath.Join(root, buildRecords, "2027", "01", "ended.json")); err != nil {
		t.Fatal(err)
	}
	if uploads, err := s.UnsentBuildRecords(10); err != nil || len(uploads) != 0 {
		t.Fatalf("unsent without a record: %+v %v", uploads, err)
	}
	if names, _ := s.PendingBuildRecords(10); len(names) != 1 || s.WriteBuildRecord(names[0]) != nil {
		t.Fatalf("pending: %v", names)
	}
	if uploads, err := s.UnsentBuildRecords(10); err != nil || len(uploads) != 1 {
		t.Fatalf("unsent: %+v %v", uploads, err)
	}
}
