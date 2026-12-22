package diaglog

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestPhaseTimesSumStepsInFirstUseOrderWithinBound(t *testing.T) {
	// Without PhaseTimes in the context, AddPhase does nothing.
	AddPhase(context.Background(), "ignored", time.Now())
	p := &PhaseTimes{}
	ctx := WithPhaseTimes(context.Background(), p)
	p.Add("fetch", 1500*time.Millisecond)
	p.Add("copy", 250*time.Millisecond)
	p.Add("fetch", 1000*time.Millisecond+400*time.Microsecond)
	AddPhase(ctx, "finish", time.Now())
	got := p.List()
	if len(got) != 3 || got[2].Name != "finish" || got[2].Count != 1 || got[2].Seconds < 0 || got[2].Seconds > 1 {
		t.Fatalf("steps: %+v", got)
	}
	want := []PhaseTime{{Name: "fetch", Seconds: 2.5, Count: 2}, {Name: "copy", Seconds: 0.25, Count: 1}}
	if !reflect.DeepEqual(got[:2], want) {
		t.Fatalf("steps: %+v, want %+v", got[:2], want)
	}
	if s := (&PhaseTimes{steps: want}).String(); s != "fetch=2.500s/2 copy=0.250s/1" {
		t.Fatalf("summary line: %q", s)
	}
	for i := range 2 * MaxPhases {
		p.Add(fmt.Sprint("step-", i), time.Millisecond)
	}
	if len(p.List()) != MaxPhases {
		t.Fatalf("steps exceed the bound: %d", len(p.List()))
	}
	if (*PhaseTimes)(nil).List() != nil {
		t.Fatal("a nil PhaseTimes lists steps")
	}
}
