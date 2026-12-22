package hostservice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
)

// ObservationVersion is the format of the observation views.
const ObservationVersion = 1

// ObservationPrefix is the path prefix that only the role observer reaches.
const ObservationPrefix = "/v1/observation/"

// The bounds of an observed log tail.
const (
	MaxObservedLogTail     = 1 << 20
	DefaultObservedLogTail = 256 << 10
	// progressStaleAfter marks a snapshot that is older (or newer) than this
	// by the host clock.
	progressStaleAfter = 10 * time.Second
)

// ObservedStatus is the observer's view of this machine. It names no handle,
// coordinator address, environment, path or error text.
type ObservedStatus struct {
	Version         int               `json:"version"`
	ObservedAt      time.Time         `json:"observed_at"`
	Revision        string            `json:"revision"`
	MaxSlots        int               `json:"max_slots"`
	OOMRetries      uint64            `json:"oom_retries"`
	MemoryWaits     uint64            `json:"memory_waits"`
	MaxWorkers      int               `json:"max_workers"`
	HeadWorkerSlots *int              `json:"head_worker_slots"`
	FreeBytes       *uint64           `json:"free_bytes"`
	TotalBytes      *uint64           `json:"total_bytes"`
	Workers         []ObservedWorker  `json:"workers"`
	Attempts        []ObservedAttempt `json:"attempts"`
	Host            *HostUsage        `json:"host"`
}

type ObservedWorker struct {
	Attempt string `json:"attempt"`
	Slots   int    `json:"slots"`
	State   string `json:"state"`
}

type ObservedAttempt struct {
	Name     string            `json:"name"`
	State    string            `json:"state"`
	Progress *ObservedProgress `json:"progress"`
}

type ObservedProgress struct {
	ObservedAt time.Time             `json:"observed_at"`
	Stale      bool                  `json:"stale"`
	Head       attempt.ProgressGroup `json:"head"`
	Workers    attempt.ProgressGroup `json:"workers"`
}

// HostUsage is whole-machine totals. A field that cannot be read is nil.
type HostUsage struct {
	CPUs                 *int     `json:"cpus"`
	Load1                *float64 `json:"load1"`
	MemoryTotalBytes     *uint64  `json:"memory_total_bytes"`
	MemoryAvailableBytes *uint64  `json:"memory_available_bytes"`
}

func hostUsage() *HostUsage {
	cpus := runtime.NumCPU()
	usage := &HostUsage{CPUs: &cpus}
	readUsage(usage)
	return usage
}

// observationHandler serves the observation routes. The caller checked the
// role. Every route only reads; another method gets 405.
func (s *Service) observationHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/observation/status", func(w http.ResponseWriter, r *http.Request) {
		observedJSON(w, s.observedStatus())
	})
	mux.HandleFunc("GET /v1/observation/attempts/{name}/log", s.observedLog)
	return mux
}

func (s *Service) observedStatus() ObservedStatus {
	v := ObservedStatus{Version: ObservationVersion, ObservedAt: s.now().UTC(), Revision: s.Info.CuencaRevision,
		HeadWorkerSlots: s.HeadWorkerSlots, Workers: []ObservedWorker{}, Attempts: []ObservedAttempt{}, Host: hostUsage()}
	if v.Revision == "" {
		v.Revision = buildinfo.Revision()
	}
	limits := s.Execution.Limits()
	v.MaxWorkers, v.MaxSlots = limits.Workers, limits.Slots
	v.OOMRetries = hostslots.Retries(limits.HostSlotsDir)
	v.MemoryWaits = hostslots.MemoryWaits(limits.HostSlotsDir)
	for _, worker := range s.Execution.Active() {
		v.Workers = append(v.Workers, ObservedWorker{Attempt: worker.Attempt, Slots: worker.Spec.Slots, State: worker.State})
	}
	if s.State != "" {
		if free, total, err := s.space(); err == nil {
			v.FreeBytes, v.TotalBytes = &free, &total
		}
	}
	if s.Attempts != nil {
		list, err := s.Attempts.Observe()
		if err == nil {
			for _, status := range list {
				a := ObservedAttempt{Name: status.Name, State: status.State}
				if p, ok := s.Attempts.Progress(status.Name); ok {
					age := v.ObservedAt.Sub(p.ObservedAt)
					a.Progress = &ObservedProgress{ObservedAt: p.ObservedAt, Stale: age > progressStaleAfter || age < -progressStaleAfter, Head: p.Head, Workers: p.Workers}
				}
				v.Attempts = append(v.Attempts, a)
			}
		}
	}
	return v
}

// observedLog answers the bounded tail of an attempt's build log. It buffers
// the tail before the first byte and reopens the view after a rotation.
func (s *Service) observedLog(w http.ResponseWriter, r *http.Request) {
	limit, ok := LogTailLimit(r)
	if !ok {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := r.PathValue("name")
	if s.Attempts == nil || !attempt.ValidName(name) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if _, err := s.Attempts.Load(name); err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	for range 3 {
		body, truncated, err := ReadLogTail(s.Attempts.LogFile(name), limit)
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err == nil {
			WriteLogTail(w, body, truncated)
			return
		}
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, "unavailable", http.StatusServiceUnavailable)
}

// LogTailLimit reads ?tail=N: 1..MaxObservedLogTail, DefaultObservedLogTail
// when absent. The controller uses the same convention.
func LogTailLimit(r *http.Request) (int64, bool) {
	text, present := r.URL.Query()["tail"]
	if !present {
		return DefaultObservedLogTail, true
	}
	if len(text) != 1 {
		return 0, false
	}
	n, err := strconv.ParseInt(text[0], 10, 64)
	if err != nil || n < 1 || n > MaxObservedLogTail {
		return 0, false
	}
	return n, true
}

// ReadLogTail reads at most limit bytes from the end of a diagnostic log view.
// A missing, linked or special log wraps os.ErrNotExist.
func ReadLogTail(path string, limit int64) ([]byte, bool, error) {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = fmt.Errorf("%w: build log is not a regular file", os.ErrNotExist)
		}
		return nil, false, err
	}
	view, err := diaglog.OpenView(path)
	if err != nil {
		return nil, false, err
	}
	defer view.Close()
	reader, n, truncated := view.Tail(limit)
	body := make([]byte, n)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, false, err
	}
	return body, truncated, nil
}

// WriteLogTail answers a buffered tail with its exact length.
func WriteLogTail(w http.ResponseWriter, body []byte, truncated bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cuenca-Log-Truncated", strconv.FormatBool(truncated))
	_, _ = w.Write(body)
}

func observedJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)+1))
	_, _ = w.Write(append(b, '\n'))
}

// observationRoute reports whether a path is under ObservationPrefix, also
// before the mux cleans it.
func observationRoute(path string) bool {
	return strings.HasPrefix(path, ObservationPrefix) || path == strings.TrimSuffix(ObservationPrefix, "/")
}
