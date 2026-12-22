package preparation

import (
	"errors"
	"strings"
	"testing"
)

func TestColdDerivationIdentity(t *testing.T) {
	f := newFixture(t, 2)
	s := f.store
	s.config.Native = &Native{Runtime: "release"}
	record := Record{Spec: f.spec("first", 0), PackageDir: "lean", Prepare: "post_update", Repository: rootURL}
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for range 2 {
		if err := s.checkDerived(record, t.TempDir(), first); err != nil {
			t.Fatal(err)
		}
	}
	id, index := s.identity(record)
	explicit := record
	explicit.Spec.Frontend = "default"
	if other, path := s.identity(explicit); other != id || path != index || other.Frontend != "default" {
		t.Fatal("omitted and explicit default have different preparation keys")
	}
	record.Spec.Name = "second"
	if err := s.checkDerived(record, t.TempDir(), second); !errors.Is(err, errDiverged) || !s.diverged(index) {
		t.Fatal(err)
	}
	if err := s.checkDerived(record, t.TempDir(), first); !errors.Is(err, errDiverged) {
		t.Fatal("accepted divergent input", err)
	}
	for _, change := range []func(*Record){
		func(r *Record) { r.Spec.Frontend = "alternative" },
		func(r *Record) { r.PackageDir = "." },
		func(r *Record) { r.Prepare = "locked" },
		func(r *Record) { r.Spec.Patch = second },
		func(r *Record) { s.config.Native.Runtime = "next" },
	} {
		other := record
		change(&other)
		if err := s.checkDerived(other, t.TempDir(), second); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDefaultFrontendRetry(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		f := newFixture(t, 1)
		first := f.spec("retry", 0)
		again := first
		if explicit {
			first.Frontend = "default"
		} else {
			again.Frontend = "default"
		}
		accepted := f.accept(first)
		if got := f.accept(again); !got.Accepted.Equal(accepted.Accepted) {
			t.Fatal("replaced the original preparation")
		}
		again.Frontend = "alternative"
		if _, err := f.store.Accept(t.Context(), again); !errors.Is(err, ErrConflict) {
			t.Fatalf("frontend change: %v", err)
		}
	}
}

func TestPolicyChangeDuringPreparation(t *testing.T) {
	f := newFixture(t, 1)
	spec := f.spec("pending", 0)
	f.accept(spec)
	record, err := f.store.Load(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	project := f.store.config.Projects.Projects[spec.Project]
	project.PackageDir = "elsewhere"
	f.store.config.Projects.Projects[spec.Project] = project
	if _, err := f.store.Accept(t.Context(), spec); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if result := f.store.finish(spec.Name, record, false, true); result.State != Failed || !strings.Contains(result.Message, "policy changed") {
		t.Fatal(result)
	}
}
