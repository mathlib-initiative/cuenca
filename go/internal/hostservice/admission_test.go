package hostservice

import (
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
)

func TestLateWorkersOfARunningAttempt(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	spec.MaxLateWorkers, spec.MaxLateSlots = 2, 48
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	// The head can reach only its peers.
	if err := client.AdmitAttempt(t.Context(), "r-a1", []attempt.Admission{{Name: "m9", Slots: 24}}); code(err) != http.StatusConflict {
		t.Fatal(err)
	}
	list := []attempt.Admission{{Name: "m2", Slots: 24}}
	for range 2 {
		if err := client.AdmitAttempt(t.Context(), "r-a1", list); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.Admitted("r-a1"); err != nil || !slices.Equal(got, list) {
		t.Fatal(got, err)
	}
	if err := client.AdmitAttempt(t.Context(), "r-a1", []attempt.Admission{{Name: "m2", Slots: 30}}); code(err) != http.StatusConflict {
		t.Fatal("changed slots:", err)
	}
	if err := client.AdmitAttempt(t.Context(), "r-a1", nil); code(err) != http.StatusConflict {
		t.Fatal("shorter list:", err)
	}
	if err := client.AdmitAttempt(t.Context(), "r-none", list); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
