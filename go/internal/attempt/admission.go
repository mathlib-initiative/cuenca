package attempt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// Admission is one worker host that joins a running attempt: a late worker.
// The caller has reserved Slots compiler slots on the machine Name.
type Admission struct {
	Name  string `json:"name"`
	Slots int    `json:"slots"`
}

// MaxAdmissionBytes bounds admission.json. The attempt's Lake build runs as the
// owner of the attempt's directory and can shape the file.
const MaxAdmissionBytes = 64 << 10

// AdmissionFile lists the late workers of the attempt, in the order of their
// admission. Only Admit writes it, and the list only grows.
func (s *Store) AdmissionFile(name string) string {
	return filepath.Join(s.dir(name), "admission.json")
}

// ValidAdmission checks a list of late workers against the attempt's frozen
// ceilings: at most MaxLateWorkers hosts with at most MaxLateSlots slots
// together, none of them an initial worker host, none twice.
func (s Spec) ValidAdmission(workers []Admission) error {
	fail := func(text string) error { return fmt.Errorf("%w: %s", ErrInvalid, text) }
	if len(workers) > s.MaxLateWorkers || len(s.Workers)+len(workers) > workspace.MaxWorkers {
		return fail("more late workers than the attempt allows")
	}
	seen, slots := map[string]bool{}, 0
	for _, w := range s.Workers {
		seen[w] = true
	}
	for _, w := range workers {
		if !ValidName(w.Name) || seen[w.Name] {
			return fail("invalid or repeated late worker " + w.Name)
		}
		if w.Slots < 1 || w.Slots > 1024 {
			return fail("invalid late worker slots")
		}
		seen[w.Name] = true
		slots += w.Slots
	}
	if slots > s.MaxLateSlots {
		return fail("more late worker slots than the attempt allows")
	}
	return nil
}

// Admitted reads the late workers of an attempt. An attempt without them has
// an empty list.
func (s *Store) Admitted(name string) ([]Admission, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("attempt %q: %w", name, ErrUnknown)
	}
	return ReadAdmission(s.AdmissionFile(name))
}

// ReadAdmission reads an admission file. A missing file is an empty list.
func ReadAdmission(path string) ([]Admission, error) {
	b, err := readRegular(path, MaxAdmissionBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Admission
	if err := buildcontext.Decode(bytes.NewReader(b), &list); err != nil {
		return nil, fmt.Errorf("admission file: %w", err)
	}
	return list, nil
}

// Admit records the late workers of an attempt. workers is the whole list;
// the stored list must be its prefix. The same list again changes nothing and
// succeeds, also after the end of the attempt, so a caller that lost the
// answer can send it again. A longer list needs an attempt that has not
// ended (ErrOver) and must fit the attempt's ceilings (ErrInvalid). Another
// list is ErrConflict. The write is one rename: a refused call changes nothing.
func (s *Store) Admit(name string, workers []Admission) error {
	held, err := s.lockStore()
	if err != nil {
		return err
	}
	defer held.Close()
	record, err := s.Load(name)
	if err != nil {
		return err
	}
	stored, err := s.Admitted(name)
	if err != nil {
		return err
	}
	if len(stored) > len(workers) || !slices.Equal(stored, workers[:len(stored)]) {
		return fmt.Errorf("attempt %s: the late workers differ from the admitted ones: %w", name, ErrConflict)
	}
	if len(stored) == len(workers) {
		return nil
	}
	if err := record.Spec.ValidAdmission(workers); err != nil {
		return err
	}
	status, err := s.Inspect(name)
	if err != nil {
		return err
	}
	if status.State == StateEnded {
		return fmt.Errorf("attempt %s: %w", name, ErrOver)
	}
	b, err := json.Marshal(workers)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir(name), ".admission-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(f.Name(), s.AdmissionFile(name))
	}
	if err == nil {
		err = syncDir(s.dir(name))
	}
	return err
}
