package diaglog

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// MaxPhases bounds the step names of one PhaseTimes. The steps are fixed
// names in the code, so the bound only guards against a future loop.
const MaxPhases = 32

// PhaseTime is the summed duration and the count of one named step.
type PhaseTime struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
	Count   int     `json:"count"`
}

// PhaseTimes collects the durations of the named steps of one preparation,
// for diagnosis only. No build or cache decision reads it. A caller attaches
// one to a context with WithPhaseTimes; the components that receive the
// context add their steps with AddPhase. Steps of one name add up. It is safe
// for concurrent use.
type PhaseTimes struct {
	mu    sync.Mutex
	steps []PhaseTime
}

type phaseTimesKey struct{}

// WithPhaseTimes returns a context whose AddPhase calls add to p.
func WithPhaseTimes(ctx context.Context, p *PhaseTimes) context.Context {
	return context.WithValue(ctx, phaseTimesKey{}, p)
}

// AddPhase adds the time since started to the step name of the context's
// PhaseTimes. Without one it does nothing.
func AddPhase(ctx context.Context, name string, started time.Time) {
	if p, _ := ctx.Value(phaseTimesKey{}).(*PhaseTimes); p != nil {
		p.Add(name, time.Since(started))
	}
}

// Add adds d to the step name.
func (p *PhaseTimes) Add(name string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.steps {
		if p.steps[i].Name == name {
			p.steps[i].Seconds += d.Seconds()
			p.steps[i].Count++
			return
		}
	}
	if len(p.steps) < MaxPhases {
		p.steps = append(p.steps, PhaseTime{Name: name, Seconds: d.Seconds(), Count: 1})
	}
}

// List returns the steps in the order of their first use, with seconds
// rounded to milliseconds.
func (p *PhaseTimes) List() []PhaseTime {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]PhaseTime, len(p.steps))
	for i, s := range p.steps {
		s.Seconds = math.Round(s.Seconds*1000) / 1000
		out[i] = s
	}
	return out
}

// String gives the steps as one log line fragment: "name=1.234s/2 ...".
func (p *PhaseTimes) String() string {
	var b strings.Builder
	for i, s := range p.List() {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s=%.3fs/%d", s.Name, s.Seconds, s.Count)
	}
	return b.String()
}

// RoundSeconds gives d in seconds, rounded to milliseconds.
func RoundSeconds(d time.Duration) float64 {
	return math.Round(d.Seconds()*1000) / 1000
}
