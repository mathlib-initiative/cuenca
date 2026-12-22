package cacheoutbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

// pack preserves an archive and its receipt the way a worker does.
func pack(t *testing.T, dir, build, job string, data []byte) (archive, receiptPath string) {
	t.Helper()
	sha := preserve(t, dir, data)
	identity := sha256.Sum256([]byte(build + "\x00" + job))
	receiptPath = filepath.Join(dir, hex.EncodeToString(identity[:])+"-"+sha+".json")
	value := Receipt{Schema: ReceiptSchema, AttemptID: build, JobID: job, SourceOutput: "build/module.ltar", SHA256: sha, Size: int64(len(data)), Path: sha + ".ltar"}
	if err := os.WriteFile(receiptPath, mustJSON(t, value), 0600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, sha+".ltar"), receiptPath
}

func cleanupBody(t *testing.T, build, ack string) []byte {
	return encode(t, Cleanup, map[string]any{build: map[string]any{
		"authority_sha256": strings.Repeat("a", 64), "ack_sha256": ack, "instance_id": testInstance}})
}

func runCleanup(t *testing.T, o *Outbox, build string) (map[string]any, error) {
	t.Helper()
	out, err := o.Handle(t.Context(), Cleanup, cleanupBody(t, build, strings.Repeat("b", 64)))
	if err != nil {
		return nil, err
	}
	var answer map[string]any
	if err := json.Unmarshal(out, &answer); err != nil {
		t.Fatal(err)
	}
	return answer, nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestCleanupKeepsArchivesThatOtherBuildsReference(t *testing.T) {
	o, dir := testOutbox(t)
	shared, receiptA := pack(t, dir, "build-a", "job-1", []byte("shared"))
	_, receiptB := pack(t, dir, "build-b", "job-1", []byte("shared"))
	own, ownReceipt := pack(t, dir, "build-a", "job-2", []byte("own"))
	orphan := preserve(t, dir, []byte("orphan"))
	temporary := filepath.Join(dir, ".cache-upload-pending")
	if err := os.WriteFile(temporary, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	answer, err := runCleanup(t, o, "build-a")
	if err != nil {
		t.Fatal(err)
	}
	// The orphan goes: no worker is between its link and a receipt.
	if answer["complete"] != true || answer["deleted_files"] != 4.0 || answer["unlinked_bytes"] != 9.0 || answer["instance_id"] != testInstance {
		t.Fatal(answer)
	}
	if exists(receiptA) || exists(own) || exists(ownReceipt) || !exists(shared) || !exists(receiptB) ||
		exists(filepath.Join(dir, orphan+".ltar")) || !exists(temporary) {
		t.Fatal("cleanup removed a referenced or recent temporary file, or kept its own or an orphan")
	}
	age(t, temporary)
	if _, err := runCleanup(t, o, "build-c"); err != nil || exists(temporary) {
		t.Fatal("an old temporary file stayed", err)
	}
	if _, err := runCleanup(t, o, "build-b"); err != nil {
		t.Fatal(err)
	}
	if exists(shared) || exists(receiptB) {
		t.Fatal("last reference did not release the archive")
	}
	// A repeated acknowledgment is idempotent; a new receipt after completion is refused.
	if answer, err := runCleanup(t, o, "build-b"); err != nil || answer["complete"] != true {
		t.Fatal(answer, err)
	}
	pack(t, dir, "build-b", "job-9", []byte("late"))
	if _, err := runCleanup(t, o, "build-b"); err == nil {
		t.Fatal("completed build reclaimed new receipts")
	}
}

// The bound of deletions splits a cleanup into steps; the archives of the
// build go once no receipt names them, also in a later call.
func TestCleanupResumesAfterBoundAndCrash(t *testing.T) {
	o, dir := testOutbox(t)
	o.deletes = 2
	var archives []string
	for i, job := range []string{"job-1", "job-2", "job-3"} {
		archive, _ := pack(t, dir, "build-a", job, []byte{byte('a' + i)})
		archives = append(archives, archive)
	}
	// A crash removed the first archive before its receipt.
	if err := os.Remove(archives[0]); err != nil {
		t.Fatal(err)
	}
	answer, err := runCleanup(t, o, "build-a")
	if err != nil || answer["complete"] != false || answer["remaining_receipts"] != 1.0 {
		t.Fatal(answer, err)
	}
	for _, step := range []any{true, true} {
		if answer, err = runCleanup(t, o, "build-a"); err != nil || answer["complete"] != step {
			t.Fatal(answer, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 || entries[0].Name() != "cleanup" || entries[1].Name() != LockFile {
		t.Fatal("cleanup left build files", entries)
	}
}

// An archive of the build goes with its last receipt whatever it is: a link
// goes without its target.
func TestCleanupRemovesAChangedArchive(t *testing.T) {
	o, dir := testOutbox(t)
	archive, receipt := pack(t, dir, "build-a", "job-1", []byte("own"))
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("own"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, archive); err != nil {
		t.Fatal(err)
	}
	if answer, err := runCleanup(t, o, "build-a"); err != nil || answer["complete"] != true {
		t.Fatal(answer, err)
	}
	if exists(archive) || exists(receipt) || !exists(target) {
		t.Fatal("cleanup kept the build or followed its link")
	}
}

// age sets the modification time of path, not of a link's target, to
// longer ago than diskspace.RecordLifetime.
func age(t *testing.T, path string) {
	t.Helper()
	ts := unix.NsecToTimespec(time.Now().Add(-diskspace.RecordLifetime - time.Hour).UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

// An invalid receipt does not stop the cleanup of other receipts: the scan
// skips it and counts it, and a later cleanup removes it after
// diskspace.RecordLifetime. The receipts of empty archives are the case of
// a head outbox where every cleanup failed.
func TestCleanupSkipsInvalidReceipts(t *testing.T) {
	o, dir := testOutbox(t)
	own, ownReceipt := pack(t, dir, "build-a", "job-1", []byte("own"))
	shared, _ := pack(t, dir, "build-a", "job-2", []byte("shared"))
	_, sharedReceipt := pack(t, dir, "build-b", "job-1", []byte("shared"))
	var invalid []string
	for i := range 34 {
		_, receipt := pack(t, dir, "build-r", fmt.Sprintf("job-%d", i), nil)
		invalid = append(invalid, receipt)
	}
	_, extra := pack(t, dir, "build-c", "job-1", []byte("extra"))
	data, _ := os.ReadFile(extra)
	_ = os.WriteFile(extra, []byte(strings.TrimSuffix(strings.TrimSpace(string(data)), "}")+`,"note":"x"}`), 0600)
	_, forged := pack(t, dir, "build-d", "job-1", []byte("forged"))
	data, _ = os.ReadFile(forged)
	_ = os.WriteFile(forged, []byte(strings.Replace(string(data), "build-d", "build-e", 1)), 0600)
	unknown := filepath.Join(dir, "other.json")
	_ = os.WriteFile(unknown, []byte("{}"), 0600)
	link := filepath.Join(dir, strings.Repeat("1", 64)+"-"+strings.Repeat("2", 64)+".json")
	_ = os.Symlink(filepath.Join(t.TempDir(), "r.json"), link)
	invalid = append(invalid, extra, forged, unknown, link)

	answer, err := runCleanup(t, o, "build-a")
	if err != nil || answer["complete"] != true || answer["invalid_receipts"] != float64(len(invalid)) {
		t.Fatal(answer, err)
	}
	if exists(own) || exists(ownReceipt) || !exists(shared) || !exists(sharedReceipt) {
		t.Fatal("cleanup did not reclaim the build beside invalid receipts")
	}
	// The empty archive that only invalid receipts name is an orphan.
	if exists(filepath.Join(dir, digest(nil)+".ltar")) {
		t.Fatal("the empty archive stayed")
	}
	for _, path := range invalid {
		if !exists(path) {
			t.Fatal("a recent invalid receipt was removed", path)
		}
		age(t, path)
	}
	answer, err = runCleanup(t, o, "build-b")
	if err != nil || answer["complete"] != true || answer["invalid_receipts"] != float64(len(invalid)) {
		t.Fatal(answer, err)
	}
	for _, path := range invalid {
		if exists(path) {
			t.Fatal("an expired invalid receipt stayed", path)
		}
	}
	if answer, err = runCleanup(t, o, "build-c"); err != nil || answer["invalid_receipts"] != 0.0 {
		t.Fatal(answer, err)
	}
}

// The cleanup records of the journal go after diskspace.RecordLifetime.
func TestCleanupRemovesOldRecords(t *testing.T) {
	o, dir := testOutbox(t)
	for _, build := range []string{"build-a", "build-b"} {
		if _, err := runCleanup(t, o, build); err != nil {
			t.Fatal(err)
		}
	}
	old, recent := filepath.Join(dir, "cleanup", "build-a.json"), filepath.Join(dir, "cleanup", "build-b.json")
	age(t, old)
	if _, err := runCleanup(t, o, "build-c"); err != nil || exists(old) || !exists(recent) {
		t.Fatal("cleanup records stay after their lifetime only", err)
	}
}

// A worker holds the outbox lock shared from the link of an archive to its
// receipt. Cleanup waits for it and then completes; it needs no idle host.
// A receipt that the scan cannot read stops the call: it can be valid, and
// its archive keeps its protection.
func TestCleanupStopsAtAnUnreadableReceipt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	o, dir := testOutbox(t)
	var tasks diskspace.Tasks
	o.ReportTo(&tasks)
	archive, receipt := pack(t, dir, "build-a", "job-1", []byte("shared"))
	_, other := pack(t, dir, "build-b", "job-1", []byte("shared"))
	if err := os.Chmod(other, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := runCleanup(t, o, "build-a"); err == nil {
		t.Fatal("cleanup went on without a receipt that it could not read")
	}
	if status := tasks.Status(); len(status) != 1 || status[0].Error == "" || status[0].Skips != 1 {
		t.Fatalf("%+v", status)
	}
	if !exists(archive) || !exists(receipt) {
		t.Fatal("cleanup deleted after a read error")
	}
}

// Each cleanup goes to the status of its outbox.
func TestCleanupReportsToTheStatus(t *testing.T) {
	o, dir := testOutbox(t)
	var tasks diskspace.Tasks
	o.ReportTo(&tasks)
	pack(t, dir, "build-a", "job-1", []byte("own"))
	pack(t, dir, "build-r", "job-1", nil)
	if _, err := runCleanup(t, o, "build-a"); err != nil {
		t.Fatal(err)
	}
	status := tasks.Status()
	if len(status) != 1 || status[0].Name != "outbox-cleanup/"+testEnvironment || status[0].Removed != 3 ||
		status[0].Counts["invalid_receipts"] != 1 || status[0].LastComplete.IsZero() {
		t.Fatalf("%+v", status)
	}
}

func TestCleanupWaitsForAWriter(t *testing.T) {
	o, dir := testOutbox(t)
	archive, receipt := pack(t, dir, "build-a", "job-1", []byte("own"))
	writer, err := buildcontext.Lock(filepath.Join(dir, LockFile), false, true)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		close(released)
		writer.Close()
	}()
	answer, err := runCleanup(t, o, "build-a")
	select {
	case <-released:
	default:
		t.Fatal("cleanup did not wait for the writer")
	}
	if err != nil || answer["complete"] != true || exists(archive) || exists(receipt) {
		t.Fatal(answer, err)
	}
}

// Above a scan limit, cleanup removes the receipts of the build and the
// archives that only they name. It keeps orphan archives until a call below
// the limits. A build with more receipts than the limit blocks the call.
func TestCleanupMakesProgressAboveTheScanLimits(t *testing.T) {
	o, dir := testOutbox(t)
	var tasks diskspace.Tasks
	o.ReportTo(&tasks)
	own, ownReceipt := pack(t, dir, "build-a", "job-1", []byte("own"))
	shared, sharedReceipt := pack(t, dir, "build-a", "job-2", []byte("shared"))
	_, otherReceipt := pack(t, dir, "build-b", "job-1", []byte("shared"))
	other, _ := pack(t, dir, "build-b", "job-2", []byte("other"))
	orphan := filepath.Join(dir, preserve(t, dir, []byte("orphan"))+".ltar")
	o.receipts = 2
	answer, err := runCleanup(t, o, "build-a")
	if err != nil || answer["complete"] != true || answer["deleted_files"] != 3.0 {
		t.Fatal(answer, err)
	}
	if exists(ownReceipt) || exists(sharedReceipt) || exists(own) || !exists(shared) || !exists(otherReceipt) ||
		!exists(other) || !exists(orphan) {
		t.Fatal("cleanup above the receipt limit removed the wrong files")
	}
	if status := tasks.Status(); len(status) != 1 || status[0].Skip != BlockedReceipts || status[0].Removed != 3 {
		t.Fatalf("%+v", status)
	}
	// Below the limits the orphan archive goes.
	if answer, err = runCleanup(t, o, "build-b"); err != nil || answer["complete"] != true || exists(shared) ||
		exists(other) || exists(orphan) {
		t.Fatal(answer, err)
	}
	// The entry limit, and a build with more receipts than the limit.
	_, first := pack(t, dir, "build-c", "job-1", []byte("c1"))
	_, second := pack(t, dir, "build-c", "job-2", []byte("c2"))
	o.receipts, o.entries = 1, 2
	answer, err = runCleanup(t, o, "build-c")
	if err != nil || answer["blocked"] != BlockedReceipts || answer["complete"] != false || len(answer) != 8 {
		t.Fatal(answer, err)
	}
	if !exists(first) || !exists(second) {
		t.Fatal("blocked cleanup deleted files")
	}
	o.receipts = 2
	if answer, err = runCleanup(t, o, "build-c"); err != nil || answer["complete"] != true || exists(first) || exists(second) {
		t.Fatal(answer, err)
	}
}

// Above a scan limit, repeated cleanup with a small deletion bound removes
// the receipts of the build in steps. An archive goes with the last receipt
// of the build that names it, so no call leaves an archive of the build
// without a receipt.
func TestCleanupAboveTheScanLimitsLeavesNoArchiveWithoutAReceipt(t *testing.T) {
	o, dir := testOutbox(t)
	var archives []string
	receipts := map[string][]string{}
	for i, data := range []string{"d1", "d2", "d3", "d4", "d1", "shared"} {
		archive, receipt := pack(t, dir, "build-a", fmt.Sprintf("job-%d", i), []byte(data))
		if data != "shared" && receipts[archive] == nil {
			archives = append(archives, archive)
		}
		receipts[archive] = append(receipts[archive], receipt)
	}
	shared, other := pack(t, dir, "build-b", "job-1", []byte("shared"))
	pack(t, dir, "build-b", "job-2", []byte("b2"))
	o.entries, o.deletes = 4, 3
	remaining := 6.0
	for call := 0; remaining > 0; call++ {
		answer, err := runCleanup(t, o, "build-a")
		if err != nil || call == 6 || answer["deleted_files"].(float64) > 3 || answer["remaining_receipts"].(float64) >= remaining {
			t.Fatal(call, answer, err)
		}
		remaining = answer["remaining_receipts"].(float64)
		for _, archive := range archives {
			if exists(archive) && !slices.ContainsFunc(receipts[archive], exists) {
				t.Fatalf("call %d left %s without a receipt", call, archive)
			}
		}
	}
	for _, archive := range archives {
		if exists(archive) {
			t.Fatal("an archive of the build stayed", archive)
		}
	}
	if !exists(shared) || !exists(other) || slices.ContainsFunc(receipts[shared], exists) {
		t.Fatal("cleanup removed the wrong files")
	}
}

// A receipt longer than the scan reads is not valid.
func TestParseReceiptRefusesALongReceipt(t *testing.T) {
	job := strings.Repeat("\u20ac", 4000)
	sha := digest([]byte("data"))
	value := Receipt{Schema: ReceiptSchema, AttemptID: "build-a", JobID: job, SourceOutput: job, SHA256: sha, Size: 4, Path: sha + ".ltar"}
	data := mustJSON(t, value)
	if len(data) <= maxReceipt {
		t.Fatal("the receipt is short", len(data))
	}
	if _, err := ParseReceipt(value.Name(), data); err == nil {
		t.Fatal("a long receipt is valid")
	}
	value.SourceOutput = "build/module.ltar"
	if _, err := ParseReceipt(value.Name(), mustJSON(t, value)); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupBindsAcknowledgmentAndInstallation(t *testing.T) {
	o, dir := testOutbox(t)
	_, first := pack(t, dir, "build-a", "job-1", []byte("own"))
	_, second := pack(t, dir, "build-a", "job-2", []byte("more"))
	o.deletes = 1
	if answer, err := runCleanup(t, o, "build-a"); err != nil || answer["complete"] != false {
		t.Fatal(answer, err)
	}
	// Another acknowledgment cannot continue this build's reclamation.
	if _, err := o.Handle(t.Context(), Cleanup, cleanupBody(t, "build-a", strings.Repeat("c", 64))); err == nil {
		t.Fatal("different acknowledgment accepted")
	}
	replaced := strings.Replace(string(cleanupBody(t, "build-a", strings.Repeat("b", 64))), testInstance, "00000000-0000-4000-8000-000000000002", 1)
	if _, err := o.Handle(t.Context(), Cleanup, []byte(replaced)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("cleanup for another installation accepted", err)
	}
	if _, err := o.Handle(t.Context(), Cleanup, cleanupBody(t, "../build", strings.Repeat("b", 64))); !errors.Is(err, ErrInvalidRequest) {
		t.Fatal("unsafe attempt name accepted", err)
	}
	if exists(first) == exists(second) {
		t.Fatal("refused cleanup deleted files")
	}
}

// cancelAfter is cancelled once ready holds and left more checks passed.
type cancelAfter struct {
	context.Context
	ready func() bool
	left  int
}

func (c *cancelAfter) Err() error {
	if c.ready() {
		if c.left == 0 {
			return context.Canceled
		}
		c.left--
	}
	return nil
}

// A cancelled cleanup stops during the scan or between unlinks; the next call
// with the same binding finishes.
func TestCleanupCancellationResumes(t *testing.T) {
	o, dir := testOutbox(t)
	var archives, receipts []string
	for i, job := range []string{"job-1", "job-2", "job-3"} {
		archive, receipt := pack(t, dir, "build-a", job, []byte{byte('a' + i)})
		archives, receipts = append(archives, archive), append(receipts, receipt)
	}
	other, otherReceipt := pack(t, dir, "build-b", "job-1", []byte("other"))
	record := filepath.Join(dir, "cleanup", "build-a.json")
	body := cleanupBody(t, "build-a", strings.Repeat("b", 64))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := o.Handle(cancelled, Cleanup, body); !errors.Is(err, context.Canceled) || exists(record) {
		t.Fatal("cancelled scan proceeded", err)
	}
	// Cancel after three unlinks: one archive and its receipt, then one archive.
	ctx := &cancelAfter{Context: t.Context(), ready: func() bool { return exists(record) }, left: 3}
	if _, err := o.Handle(ctx, Cleanup, body); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	remaining := 0
	for _, path := range append(archives, receipts...) {
		if exists(path) {
			remaining++
		}
	}
	if remaining != 3 {
		t.Fatalf("%d of 6 build files remain, want 3", remaining)
	}
	answer, err := runCleanup(t, o, "build-a")
	if err != nil || answer["complete"] != true {
		t.Fatal(answer, err)
	}
	for _, path := range append(archives, receipts...) {
		if exists(path) {
			t.Fatal("resumed cleanup kept", path)
		}
	}
	if !exists(other) || !exists(otherReceipt) {
		t.Fatal("cleanup removed another build's files")
	}
}

// Each scan reads the whole directory, also from a descriptor that was scanned before.
func TestDirectoryScanRepeats(t *testing.T) {
	o, dir := testOutbox(t)
	pack(t, dir, "build-a", "job-1", []byte("a"))
	fd, err := o.openOutbox(false)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	var scans [2][]string
	for i := range scans {
		if err := readDirectory(fd, 10, func(name string) error { scans[i] = append(scans[i], name); return nil }); err != nil {
			t.Fatal(err)
		}
		slices.Sort(scans[i])
	}
	if len(scans[0]) != 2 || !slices.Equal(scans[0], scans[1]) {
		t.Fatal(scans)
	}
}
