package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// observerFixture is the owner-side controller record used to check that the
// public observation fixture matches the projection served by the controller.
var observerFixture = filepath.Join("..", "..", "..", "deploy", "tests", "testdata", "controller-record.json")

func strictDecode(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(value)
}

func TestObserverFixtureIsARecord(t *testing.T) {
	data, err := os.ReadFile(observerFixture)
	if err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := strictDecode(data, &record); err != nil {
		t.Fatalf("the observer fixture is not a controller record: %v", err)
	}
	if len(record.Attempts) != 2 || record.Cache == nil || record.Cache.CleanupReconciliation == nil {
		t.Fatalf("the observer fixture lost the attempts or the cache it covers")
	}
	for _, a := range record.Attempts {
		if len(a.Result) == 0 {
			continue
		}
		var result buildrun.Result
		if err := strictDecode(a.Result, &result); err != nil {
			t.Fatalf("the result of %s is not a build result: %v", a.Name, err)
		}
	}
}

func TestObservedZeroTimesAreNull(t *testing.T) {
	view := observeRecord(Record{Attempts: []Attempt{{Name: "build-1-a1"}}})
	a := view.Attempts[0]
	if view.Submitted != nil || view.Ended != nil || a.Placed != nil || a.Started != nil || a.Seen != nil || a.Ended != nil || a.CachePublicationDeadline != nil {
		t.Fatalf("zero times must be absent: %+v", view)
	}
}
