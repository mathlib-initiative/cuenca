package attempt

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"golang.org/x/sys/unix"
)

// ProgressVersion is the format of progress.json.
const ProgressVersion = 1

// MaxProgressBytes bounds progress.json. The build user can write the result
// directory, so the file is untrusted input.
const MaxProgressBytes = 4 << 10

// maxProgressCount bounds each count that the store reports.
const maxProgressCount = 1<<31 - 1

// ProgressGroup counts one group of coordinator workers. Assigned counts the
// slots held from assignment to release, including input and output transfer;
// it is not a count of running compilers. JobsDone counts observed job
// completions and never falls during an attempt.
type ProgressGroup struct {
	Workers  int64 `json:"workers"`
	Capacity int64 `json:"capacity"`
	Assigned int64 `json:"assigned"`
	JobsDone int64 `json:"jobs_done"`
}

func (g *ProgressGroup) clamp() {
	for _, n := range []*int64{&g.Workers, &g.Capacity, &g.Assigned, &g.JobsDone} {
		*n = min(max(*n, 0), maxProgressCount)
	}
}

// Progress is a best-effort snapshot of an attempt's coordinator. Head is the
// attempt's head worker; Workers sums every other worker.
type Progress struct {
	Version    int           `json:"version"`
	ObservedAt time.Time     `json:"observed_at"`
	Head       ProgressGroup `json:"head"`
	Workers    ProgressGroup `json:"workers"`
}

// ProgressFile is the name of the snapshot in the result directory.
const ProgressFile = "progress.json"

// WriteProgress replaces dir/progress.json through a temporary file and a
// rename. It does not sync: the snapshot is diagnostic and decides nothing.
func WriteProgress(dir string, p Progress) error {
	p.Version = ProgressVersion
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".progress-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, ProgressFile))
}

// Progress reads the snapshot of an attempt. A missing, linked, special,
// oversized or malformed file gives false. Counts are clamped.
func (s *Store) Progress(name string) (Progress, bool) {
	var p Progress
	if !ValidName(name) {
		return p, false
	}
	b, err := readRegular(filepath.Join(s.ResultDirectory(name), ProgressFile), MaxProgressBytes)
	if err != nil {
		return p, false
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	// One object and nothing after it: a second decode must reach the end.
	if decoder.Decode(&p) != nil || decoder.Decode(&struct{}{}) != io.EOF || p.Version != ProgressVersion || p.ObservedAt.IsZero() {
		return Progress{}, false
	}
	p.ObservedAt = p.ObservedAt.UTC()
	p.Head.clamp()
	p.Workers.clamp()
	return p, true
}

// Observe lists the attempts that run or wait to start, by name, without
// changing any attempt. Unlike Active, it never records an end: an attempt
// whose process is gone and that is not yet marked ended is left out.
func (s *Store) Observe() ([]Status, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "records"))
	if err != nil {
		return nil, err
	}
	list := []Status{}
	for _, e := range entries {
		if !ValidName(e.Name()) {
			continue
		}
		if status, ok := s.observe(e.Name()); ok {
			list = append(list, status)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

func (s *Store) observe(name string) (Status, bool) {
	dir := s.dir(name)
	if exists(filepath.Join(dir, "ended")) {
		return Status{}, false
	}
	record, err := s.Load(name)
	if err != nil {
		return Status{}, false
	}
	status := Status{Name: name, Accepted: record.Accepted}
	// The same serialization as Inspect, so that neither reads the other's
	// probe of the lock as a running process.
	s.inspecting.Lock()
	defer s.inspecting.Unlock()
	lock, err := buildcontext.Lock(filepath.Join(dir, "lock"), true, false)
	if err != nil {
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return Status{}, false
		}
		status.State = StateRunning
		if !exists(filepath.Join(dir, "started")) {
			status.State = StateStarting
		}
		return status, true
	}
	lock.Close()
	// No process holds it. It is over unless it may still start.
	if exists(filepath.Join(dir, "started")) || exists(filepath.Join(dir, "cancel")) || exists(filepath.Join(dir, "ended")) || s.Now().After(record.StartBy) {
		return Status{}, false
	}
	status.State = StateStarting
	return status, true
}
