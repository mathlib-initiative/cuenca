package attempt

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// The project of a spec is optional. A spec without a project encodes no
// project field, and a record without the field loads.
func TestSpecProjectIsOptionalAndValidated(t *testing.T) {
	legacy := spec("r-a1")
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"project"`)) {
		t.Fatalf("a spec without a project names one: %s", data)
	}
	var decoded Spec
	if err := buildcontext.Decode(bytes.NewReader(data), &decoded); err != nil || decoded.Project != "" || decoded.Validate() != nil {
		t.Fatalf("legacy spec: %+v %v", decoded, err)
	}
	with := spec("r-a1")
	with.Project = "tauceti"
	if data, err = json.Marshal(with); err != nil {
		t.Fatal(err)
	}
	decoded = Spec{}
	if err := buildcontext.Decode(bytes.NewReader(data), &decoded); err != nil || decoded.Project != "tauceti" || decoded.Validate() != nil {
		t.Fatalf("spec with a project: %+v %v", decoded, err)
	}
	for _, project := range []string{"TauCeti", "../rh", "rh/x", "-rh", strings.Repeat("a", 65)} {
		v := spec("r-a1")
		v.Project = project
		if err := v.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("project %q: %v", project, err)
		}
	}
}

// The store keeps the project of an accepted attempt.
func TestAcceptedRecordKeepsTheProject(t *testing.T) {
	s, _ := open(t)
	v := spec("r-a1")
	v.Project = "rh"
	if _, err := s.Accept(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	record, err := s.Load("r-a1")
	if err != nil || record.Spec.Project != "rh" {
		t.Fatalf("%+v %v", record, err)
	}
}
