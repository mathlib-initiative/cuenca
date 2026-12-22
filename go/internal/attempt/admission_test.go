package attempt

import (
	"errors"
	"os"
	"slices"
	"testing"
)

func lateSpec(name string) Spec {
	s := spec(name)
	s.Workers, s.WorkerSlots = []string{"old"}, 6
	s.MaxLateWorkers, s.MaxLateSlots = 2, 48
	return s
}

func TestAdmissionOnlyGrowsWithinTheFrozenCeilings(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), lateSpec("r-a1")); err != nil {
		t.Fatal(err)
	}
	if list, err := s.Admitted("r-a1"); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	first := []Admission{{Name: "big", Slots: 24}}
	both := append(slices.Clone(first), Admission{Name: "small", Slots: 2})
	if err := s.Admit("r-a1", first); err != nil {
		t.Fatal(err)
	}
	// The same list again is an answer that a caller lost.
	if err := s.Admit("r-a1", first); err != nil {
		t.Fatal(err)
	}
	if err := s.Admit("r-a1", both); err != nil {
		t.Fatal(err)
	}
	for _, refused := range []struct {
		list []Admission
		want error
	}{
		{first, ErrConflict}, // shorter
		{[]Admission{{Name: "small", Slots: 2}, {Name: "big", Slots: 24}}, ErrConflict}, // reordered
		{[]Admission{{Name: "big", Slots: 23}, {Name: "small", Slots: 2}}, ErrConflict}, // other slots
		{append(slices.Clone(both), Admission{Name: "third", Slots: 1}), ErrInvalid},    // over the count
	} {
		if err := s.Admit("r-a1", refused.list); !errors.Is(err, refused.want) {
			t.Fatalf("%v: %v", refused.list, err)
		}
	}
	if list, err := s.Admitted("r-a1"); err != nil || !slices.Equal(list, both) {
		t.Fatal(list, err)
	}
	// A reopened store reads the same list.
	again, err := Open(s.root)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := again.Admitted("r-a1"); err != nil || !slices.Equal(list, both) {
		t.Fatal(list, err)
	}
}

func TestAdmissionRefusesWhatTheSpecDoesNotAllow(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), lateSpec("r-a1")); err != nil {
		t.Fatal(err)
	}
	s.MaxRunningAttempts = 2
	plain := spec("r-a2")
	if _, err := s.Accept(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]Admission{
		{{Name: "old", Slots: 1}},                       // an initial worker
		{{Name: "a", Slots: 1}, {Name: "a", Slots: 1}},  // twice
		{{Name: "a", Slots: 0}},                         // no slots
		{{Name: "a", Slots: 40}, {Name: "b", Slots: 9}}, // over the slot ceiling
		{{Name: "Bad_Name", Slots: 1}},
	} {
		if err := s.Admit("r-a1", list); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v: %v", list, err)
		}
	}
	if err := s.Admit("r-a2", []Admission{{Name: "a", Slots: 1}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("an attempt without a ceiling took a late worker:", err)
	}
	if err := s.Admit("r-none", []Admission{{Name: "a", Slots: 1}}); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestAdmissionAfterTheEndAddsNothing(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), lateSpec("r-a1")); err != nil {
		t.Fatal(err)
	}
	first := []Admission{{Name: "big", Slots: 24}}
	if err := s.Admit("r-a1", first); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if err := s.Admit("r-a1", first); err != nil {
		t.Fatal("a repeated list after the end:", err)
	}
	if err := s.Admit("r-a1", append(slices.Clone(first), Admission{Name: "small", Slots: 2})); !errors.Is(err, ErrOver) {
		t.Fatal(err)
	}
}

func TestLateCeilingsValidation(t *testing.T) {
	for _, bad := range []func(*Spec){
		func(s *Spec) { s.MaxLateSlots = 0 },
		func(s *Spec) { s.MaxLateWorkers = 0 },
		func(s *Spec) { s.MaxLateSlots = 1024*s.MaxLateWorkers + 1 },
		func(s *Spec) { s.MaxLateWorkers, s.MaxLateSlots = 64, 64 },
		func(s *Spec) { s.MaxLateWorkers = -1 },
	} {
		s := lateSpec("r-a1")
		bad(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	if err := lateSpec("r-a1").Validate(); err != nil {
		t.Fatal(err)
	}
}
