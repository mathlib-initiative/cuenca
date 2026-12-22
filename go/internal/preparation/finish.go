package preparation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// Report is the content of out/done, which the capture process writes last.
// The host uses it only to classify a failure and to show a diagnostic.
type Report struct {
	Version int    `json:"version"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// finish decides the outcome of a preparation whose capture is over. The
// caller holds control/lock and marked control/ended.
func (s *Store) finish(name string, record Record, damaged, started bool) Result {
	fail := func(reason, message string) Result {
		return Result{State: Failed, Reason: reason, Message: clean(message)}
	}
	switch {
	case damaged:
		return fail(ReasonInfrastructure, "the preparation record cannot be read")
	case exists(s.control(name, "cancel")):
		return Result{State: Cancelled}
	}
	project, ok := s.config.Projects.Projects[record.Spec.Project]
	if !ok || project.Repository != record.Repository || project.PackageDir != record.PackageDir || project.Prepare != record.Prepare {
		return fail(ReasonInfrastructure, "the installed project policy changed during preparation")
	}
	archive, errA := openRegular(s.out(name, prep.PinnedArchive))
	if errA == nil {
		defer archive.Close()
	}
	evidence, errE := openRegular(s.out(name, prep.PinnedEvidence))
	if errE == nil {
		defer evidence.Close()
	}
	if errA == nil && errE == nil {
		return s.publish(record, archive, evidence)
	}
	if exists(s.control(name, "expired")) {
		return fail(ReasonInfrastructure, "the preparation deadline passed")
	}
	if !started {
		return fail(ReasonInfrastructure, "the capture did not start in time")
	}
	var report Report
	if b, err := readRegular(s.out(name, "done"), maxDoneBytes); err == nil && json.Unmarshal(b, &report) == nil && report.State == Failed {
		reason := ReasonInfrastructure
		if report.Reason == ReasonSource {
			reason = ReasonSource
		}
		return fail(reason, report.Message)
	}
	return fail(ReasonInfrastructure, "the capture ended without a source")
}

// publish verifies the sandbox's outputs and writes the verified archive
// bytes, not the sandbox's file, as the source object.
func (s *Store) publish(record Record, archive, evidence io.Reader) Result {
	want := prep.PinnedSource{PackageDir: record.PackageDir, Repository: record.Repository, Commit: record.Spec.Commit}
	f, err := s.stageSource()
	if err != nil {
		return storageFailure(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	v, err := prep.VerifyPinned(io.TeeReader(archive, f), evidence, want)
	if err != nil {
		// The capture ran the same verifier before it left these outputs. A
		// refusal here means that the host and root views, the host and the
		// image, or the sandbox differ; it is not the commit's fault. Only
		// the sandbox's done report says "source".
		return Result{State: Failed, Reason: ReasonInfrastructure, Message: clean("source verification: " + err.Error())}
	}
	if err := s.installSource(f, v.SHA256); err != nil {
		return Result{State: Failed, Reason: ReasonInfrastructure, Message: clean("store the source: " + err.Error())}
	}
	result := Result{State: Succeeded, SourceSHA256: v.SHA256, SourceBytes: v.Bytes, Toolchain: v.Toolchain, FixedToolchain: v.FixedToolchain}
	for _, d := range v.Dependencies {
		result.Dependencies = append(result.Dependencies, dependency(d))
	}
	if s.config.Native != nil {
		if record.Spec.Patch != "" {
			result = s.applyPatch(record, result)
			if result.State != Succeeded {
				return result
			}
		}
		result = s.derive(record, result)
		if result.State == Succeeded {
			_ = s.remember(record, result)
		}
		return result
	}
	// A lost index entry costs one capture; it is no error. The entry is
	// always the commit's own source, never a patched one.
	_ = s.remember(record, result)
	if record.Spec.Patch != "" {
		return s.applyPatch(record, result)
	}
	return result
}

// applyPatch derives the patched source from the verified source of the
// base commit. A patch that does not apply is a source failure.
func (s *Store) applyPatch(record Record, base Result) Result {
	fail := func(reason, message string) Result {
		return Result{State: Failed, Reason: reason, Message: clean(message)}
	}
	archive, err := openRegular(filepath.Join(s.config.Sources, base.SourceSHA256))
	if err != nil {
		return storageFailure(err)
	}
	defer archive.Close()
	patch, err := openRegular(filepath.Join(s.config.Sources, record.Spec.Patch))
	if err != nil {
		return fail(ReasonInfrastructure, "open the patch: "+err.Error())
	}
	defer patch.Close()
	f, err := s.stageSource()
	if err != nil {
		return storageFailure(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	selected, err := prep.WritePatched(archive, patch, io.MultiWriter(f, h))
	if errors.Is(err, prep.ErrPatch) {
		return fail(ReasonSource, err.Error())
	}
	if err != nil {
		return fail(ReasonInfrastructure, "apply the patch: "+err.Error())
	}
	digest := hex.EncodeToString(h.Sum(nil))
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return storageFailure(err)
	}
	if err := s.installSource(f, digest); err != nil {
		return storageFailure(err)
	}
	result := base
	if selected != "" {
		result.Toolchain = selected
	}
	result.SourceSHA256, result.SourceBytes = digest, size
	return result
}

func storageFailure(err error) Result {
	return Result{State: Failed, Reason: ReasonInfrastructure, Message: clean("source store: " + err.Error())}
}

func (s *Store) stageSource() (*os.File, error) {
	if err := os.MkdirAll(s.config.Sources, 0700); err != nil {
		return nil, err
	}
	return os.CreateTemp(s.config.Sources, ".upload-preparation-*")
}

func (s *Store) installSource(f *os.File, digest string) error {
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(s.config.Sources, digest)); err != nil {
		return err
	}
	return syncDir(s.config.Sources)
}

// The reuse identity binds a derived recipe to the selected software and policy.
type identity struct {
	Frontend                                   frontend.Name `json:"frontend,omitempty"`
	PackageDir, Prepare, Patch, Runtime, Table string
	Format                                     string `json:"format"`
	Project                                    string `json:"project"`
	Repository                                 string `json:"repository"`
	Commit                                     string `json:"commit"`
}

type reuseEntry struct {
	Identity identity `json:"identity"`
	Result   Result   `json:"result"`
}

func (s *Store) identity(record Record) (identity, string) {
	id := identity{Format: Format, Project: record.Spec.Project, Repository: record.Repository, Commit: record.Spec.Commit}
	id.Frontend = record.Spec.Frontend.Effective()
	id.PackageDir, id.Prepare = record.PackageDir, record.Prepare
	if n := s.config.Native; n != nil {
		table, _ := json.Marshal(n.Toolchains)
		digest := sha256.Sum256(table)
		id.Table, id.Runtime, id.Patch = hex.EncodeToString(digest[:]), n.Runtime, record.Spec.Patch
	}
	b, _ := json.Marshal(id)
	sum := sha256.Sum256(b)
	return id, filepath.Join(s.root, "reuse", hex.EncodeToString(sum[:])+".json")
}

func (s *Store) remember(record Record, result Result) error {
	id, path := s.identity(record)
	result.Ended, result.Reused = s.Now().UTC(), false
	b, err := json.Marshal(reuseEntry{Identity: id, Result: result})
	if err != nil {
		return err
	}
	return writeFile(path, b)
}

// reuse returns the outcome of an earlier verified capture of the same
// identity whose source object is still here, or nil. The index is host
// state that only the host writes; the object is checked by size, and it
// counts as used now so that source expiry keeps it.
func (s *Store) reuse(record Record) *Result {
	id, path := s.identity(record)
	if s.config.Native != nil && s.diverged(path) {
		return nil
	}
	b, err := readRegular(path, MaxResultBytes)
	if err != nil {
		return nil
	}
	var entry reuseEntry
	if json.Unmarshal(b, &entry) != nil || entry.Identity != id || entry.Result.State != Succeeded || !buildcontext.DigestValid(entry.Result.SourceSHA256) {
		_ = os.Remove(path)
		return nil
	}
	source := filepath.Join(s.config.Sources, entry.Result.SourceSHA256)
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() || info.Size() != entry.Result.SourceBytes {
		_ = os.Remove(path)
		return nil
	}
	now := s.Now()
	if os.Chtimes(source, now, now) != nil {
		return nil
	}
	result := entry.Result
	result.Version, result.Reused = Version, true
	return &result
}

// clean bounds a diagnostic to printable text of maxMessage bytes.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > maxMessage {
		s = s[:maxMessage]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
