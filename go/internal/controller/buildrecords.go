package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Build records. When a request's record is final (it ended and its cache
// publication needs nothing more), the controller keeps one build record of
// it under its state, outside the request retention: the request's
// observation view (observeRecord), which holds names, states, times and
// counts and no free text. The cache service copies each record to the
// bucket (BuildRecordUploads, AckBuildRecord). A record that changes after
// that, for example by a later cleanup reconciliation, is written and copied
// again.
//
// Two marks carry the work, each durable:
//
//	build-records-pending/NAME  the record is to be written (Save sets it)
//	build-records-unsent/NAME   the written record is to be copied; it holds
//	                            the record's path under build-records/
//
// The controller keeps a request while it has a pending mark, so the record
// is written before the request expires. The ack of a copy removes the
// local record: the bucket has it, and a later change of the request writes
// it again.

// BuildRecordVersion is the format of a build record.
const BuildRecordVersion = 1

// BuildRecord is the content of one build record file.
type BuildRecord struct {
	Version int `json:"version"`
	// ObservationVersion is the format of Request (ObservationVersion).
	ObservationVersion int            `json:"observation_version"`
	Request            ObservedRecord `json:"request"`
}

// BuildRecordUpload is one build record that the cache service is to copy.
// Key is the record's path below the bucket prefix of build records:
// YYYY/MM/NAME.json by the request's end.
type BuildRecordUpload struct {
	RequestID string `json:"request_id"`
	Key       string `json:"key"`
	SHA256    string `json:"sha256"`
	// Record is the file's exact bytes (base64 in JSON), which SHA256 names.
	Record []byte `json:"record"`
}

// BuildRecordAck confirms the copy of the record with this digest.
type BuildRecordAck struct {
	SHA256 string `json:"sha256"`
}

const (
	buildRecords        = "build-records"
	buildRecordsPending = "build-records-pending"
	buildRecordsUnsent  = "build-records-unsent"
	// MaxBuildRecordUploads bounds one list of BuildRecordUploads.
	MaxBuildRecordUploads = 32
	// maxBuildRecordBytes bounds one record file.
	maxBuildRecordBytes = 1 << 20
	// buildRecordsPerStep bounds the records that one Step writes.
	buildRecordsPerStep = 64
)

var buildRecordKey = regexp.MustCompile(`^[0-9]{4}/[0-9]{2}/[a-z0-9][a-z0-9-]{0,53}\.json$`)

// ValidBuildRecordKey reports whether key has the form YYYY/MM/NAME.json.
func ValidBuildRecordKey(key string) bool { return buildRecordKey.MatchString(key) }

// buildRecordFinal reports whether a record is ready for its build record.
func buildRecordFinal(record Record) bool { return record.Terminal() && !cacheNeedsFollow(record) }

func buildRecordBytes(record Record) ([]byte, string, error) {
	end := record.Ended
	if end.IsZero() {
		end = record.Submitted
	}
	end = end.UTC()
	key := fmt.Sprintf("%04d/%02d/%s.json", end.Year(), int(end.Month()), record.Request.RequestID)
	if !ValidBuildRecordKey(key) {
		return nil, "", fmt.Errorf("request %s has no valid build record key", record.Request.RequestID)
	}
	b, err := json.MarshalIndent(BuildRecord{Version: BuildRecordVersion, ObservationVersion: ObservationVersion,
		Request: observeRecord(record)}, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return append(b, '\n'), key, nil
}

func (s *Store) openBuildRecords() error {
	for _, dir := range []string{buildRecords, buildRecordsPending, buildRecordsUnsent} {
		if err := os.MkdirAll(filepath.Join(s.root, dir), 0700); err != nil {
			return err
		}
	}
	return nil
}

// markBuildRecord sets the pending mark of a final record. The caller holds s.mu.
func (s *Store) markBuildRecord(record Record) error {
	if !buildRecordFinal(record) {
		return nil
	}
	return writeFile(filepath.Join(s.root, buildRecordsPending, record.Request.RequestID), nil)
}

func (s *Store) buildRecordNames(dir string, limit int) ([]string, error) {
	f, err := os.Open(filepath.Join(s.root, dir))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names := []string{}
	for len(names) < limit {
		entries, err := f.ReadDir(256)
		for _, e := range entries {
			if requestName.MatchString(e.Name()) && len(names) < limit {
				names = append(names, e.Name())
			}
		}
		if err != nil {
			break
		}
	}
	return names, nil
}

// PendingBuildRecords lists the requests whose build record is to be written,
// at most limit.
func (s *Store) PendingBuildRecords(limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildRecordNames(buildRecordsPending, limit)
}

// WriteBuildRecord writes the build record of a request with a pending mark,
// marks it unsent and removes the pending mark. A request that is gone loses
// its mark; one that is not final keeps it.
func (s *Store) WriteBuildRecord(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := filepath.Join(s.root, buildRecordsPending, name)
	if !requestName.MatchString(name) {
		return fmt.Errorf("invalid request name")
	}
	record, err := s.load(s.requestDir(name))
	if os.IsNotExist(err) {
		return removeIfPresent(pending)
	}
	if err != nil || !buildRecordFinal(record) {
		return err
	}
	content, key, err := buildRecordBytes(record)
	if err != nil {
		return err
	}
	path := filepath.Join(s.root, buildRecords, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, content) {
		if err := writeFile(path, content); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(s.root, buildRecordsUnsent, name), []byte(key)); err != nil {
		return err
	}
	return removeIfPresent(pending)
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// unsentBuildRecord reads the record that an unsent mark names. The caller holds s.mu.
func (s *Store) unsentBuildRecord(name string) (BuildRecordUpload, error) {
	key, err := os.ReadFile(filepath.Join(s.root, buildRecordsUnsent, name))
	if err != nil {
		return BuildRecordUpload{}, err
	}
	if !ValidBuildRecordKey(string(key)) || !strings.HasSuffix(string(key), "/"+name+".json") {
		return BuildRecordUpload{}, fmt.Errorf("build record %s: invalid mark", name)
	}
	content, err := readBounded(filepath.Join(s.root, buildRecords, filepath.FromSlash(string(key))), maxBuildRecordBytes)
	if err != nil {
		return BuildRecordUpload{}, err
	}
	sum := sha256.Sum256(content)
	return BuildRecordUpload{RequestID: name, Key: string(key), SHA256: hex.EncodeToString(sum[:]), Record: content}, nil
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), limit)
	}
	return b, nil
}

// UnsentBuildRecords lists at most limit written records that the cache
// service has not confirmed.
func (s *Store) UnsentBuildRecords(limit int) ([]BuildRecordUpload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names, err := s.buildRecordNames(buildRecordsUnsent, limit)
	if err != nil {
		return nil, err
	}
	out := []BuildRecordUpload{}
	for _, name := range names {
		upload, err := s.unsentBuildRecord(name)
		if err != nil {
			// A damaged mark or file is written again from the record, while it is kept.
			_ = writeFile(filepath.Join(s.root, buildRecordsPending, name), nil)
			_ = removeIfPresent(filepath.Join(s.root, buildRecordsUnsent, name))
			continue
		}
		out = append(out, upload)
	}
	return out, nil
}

// AckBuildRecord removes the local record of a request and its unsent mark
// when the record still has this digest. An ack of an older version leaves
// both. The mark goes last, so an interruption leaves no record without a
// mark. UnsentBuildRecords then finds the mark without its record and
// writes the record again, or forgets a request that is gone.
func (s *Store) AckBuildRecord(name, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !requestName.MatchString(name) {
		return fmt.Errorf("%w: invalid request name", ErrRefused)
	}
	upload, err := s.unsentBuildRecord(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if upload.SHA256 != digest {
		return fmt.Errorf("%w: the build record changed since it was listed", ErrRefused)
	}
	if err := removeIfPresent(filepath.Join(s.root, buildRecords, filepath.FromSlash(upload.Key))); err != nil {
		return err
	}
	return removeIfPresent(filepath.Join(s.root, buildRecordsUnsent, name))
}

// writeBuildRecords writes the pending build records, at most
// buildRecordsPerStep in one Step.
func (c *Controller) writeBuildRecords() error {
	names, err := c.store.PendingBuildRecords(buildRecordsPerStep)
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range names {
		if err := c.store.WriteBuildRecord(name); err != nil {
			failures = append(failures, fmt.Errorf("build record %s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

// BuildRecordUploads lists build records that the cache service is to copy.
func (c *Controller) BuildRecordUploads(p Principal) ([]BuildRecordUpload, error) {
	if !p.CachePublisher {
		return nil, ErrForbidden
	}
	return c.store.UnsentBuildRecords(MaxBuildRecordUploads)
}

// AckBuildRecord confirms the copy of a build record.
func (c *Controller) AckBuildRecord(p Principal, name string, ack BuildRecordAck) error {
	if !p.CachePublisher {
		return ErrForbidden
	}
	return c.store.AckBuildRecord(name, ack.SHA256)
}
