// Package diskspace keeps free space on one filesystem. Each minute a pass
// measures the free space. When it is below the target, the pass computes
// the need (the target minus the free space) and removes the oldest
// candidates of its sources until the removed bytes cover the need.
//
// A source is one owner of data on the filesystem: the templates of a
// workspace manager, one cache directory, or the runtime logs of the
// controller's store. It lists its candidates in windows and removes one
// candidate at a time; the loop counts the bytes that each removal frees.
// Each source keeps its own safety rules, such as a store lock or the
// protection of unpublished outputs; this package does not know them. A pass
// ends when the removed bytes cover the need, when no source has more to
// give, or when its time ends. The time stops a new round of windows; the
// removals of a round that is listed go on, within the need.
//
// Tasks keeps the status of the cleanup tasks that run outside the loop,
// such as the expiry of small records after RecordLifetime.
package diskspace

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// MaxTarget is the free space that the loop keeps on a filesystem of
	// at least four times this size.
	MaxTarget = 60 << 30
	// Interval is the time between the starts of two passes.
	Interval = time.Minute
	// PassTime is the time after which a pass starts no new round.
	PassTime = 30 * time.Second
	// RecordLifetime is how long a small record of ended work stays, for
	// example the record of a released workspace. Such a record goes after
	// this time, also when the filesystem has free space.
	RecordLifetime = 48 * time.Hour
)

// Target is the free space that the loop keeps on a filesystem of total
// bytes: MaxTarget, but at most a quarter of the filesystem. The installer
// computes the same value (deploy/host/contracts.py free_space_target).
func Target(total uint64) uint64 { return min(MaxTarget, total/4) }

// Candidate is one item that a source can remove.
type Candidate struct {
	// Time orders the candidates of all sources; the oldest goes first.
	Time time.Time
	// Ref identifies the candidate for its source. It is valid until the
	// next Window call of that source.
	Ref int
}

// Window is one part of the listing of a source.
type Window struct {
	Candidates []Candidate
	// More is true when the listing continues after this window. After a
	// window with More false, the next Window starts a new listing. A pass
	// asks a source for windows until a whole listing gives nothing to
	// remove.
	More bool
	// Skip is the reason why the source lists nothing now, for example
	// because a build holds its lock. The pass asks it no more.
	Skip string
	// Kept counts the entries of the window that a rule of the source
	// keeps.
	Kept int64
	// Limit, when it is not zero, is the most candidates of the source that
	// one pass removes.
	Limit int64
	// Release, when set, releases what the window holds, such as a store
	// lock. The loop calls it after the removals of the round.
	Release func()
}

// Source is one owner of data on the filesystem.
type Source interface {
	// Window returns the next window of the listing.
	Window() Window
	// Remove removes one candidate of the last window, before its
	// Release. It returns the bytes that it freed, or the reason why the
	// source can remove nothing more now. Zero bytes and no reason means
	// that the source kept or did not find the candidate, or, for a source
	// with a Limit, that the space comes free later.
	Remove(c Candidate) (freed int64, skip string)
}

// Task is a source with the name that the status gives it.
type Task struct {
	Name   string
	Source Source
}

// TaskStatus is the result of the last pass for one task of the loop.
type TaskStatus struct {
	Name string `json:"name"`
	// Removed and RemovedBytes count the candidates that the last pass
	// removed and the bytes that they freed. For a source without a
	// Limit, Removed counts only the removals that freed bytes.
	Removed      int64 `json:"removed,omitempty"`
	RemovedBytes int64 `json:"removed_bytes,omitempty"`
	// Skip is the reason of the last skip, and Skips the number of
	// passes in a row that skipped the source.
	Skip  string `json:"skip,omitempty"`
	Skips int    `json:"consecutive_skips,omitempty"`
	// Kept counts the entries that the last pass kept by a rule of the
	// source.
	Kept int64 `json:"kept,omitempty"`
}

// CleanupStatus is the result of the last run of a cleanup task outside
// the loop (Tasks).
type CleanupStatus struct {
	Name string `json:"name"`
	// LastRun is the start of the last run, and LastComplete the start of
	// the last run without a skip or an error.
	LastRun      time.Time `json:"last_run,omitzero"`
	LastComplete time.Time `json:"last_complete,omitzero"`
	// Removed and RemovedBytes count the entries that the last run removed
	// and their bytes, when the task knows them.
	Removed      int64 `json:"removed,omitempty"`
	RemovedBytes int64 `json:"removed_bytes,omitempty"`
	// Skip is the reason of the last skip, and Skips the number of runs in
	// a row that skipped the task or failed. Error is the error of the
	// last run.
	Skip  string `json:"skip,omitempty"`
	Skips int    `json:"consecutive_skips,omitempty"`
	Error string `json:"error,omitempty"`
	// Counts are other counts of the last run, by name, for example the
	// stale workspaces of the workspace task.
	Counts map[string]int64 `json:"counts,omitempty"`
}

// Run is the result of one run of a task outside the loop.
type Run struct {
	Start                 time.Time
	Removed, RemovedBytes int64
	Skip                  string
	Err                   error
	Counts                map[string]int64
}

// Tasks keeps the status of the cleanup tasks that run outside the loop,
// such as the expiry of records. Its zero value is ready for use.
type Tasks struct {
	mu   sync.Mutex
	list []CleanupStatus
}

// Report records a run of the task name. A run that removed something or
// failed goes to the log.
func (t *Tasks) Report(name string, r Run) {
	t.mu.Lock()
	defer t.mu.Unlock()
	i := slices.IndexFunc(t.list, func(s CleanupStatus) bool { return s.Name == name })
	if i < 0 {
		i = len(t.list)
		t.list = append(t.list, CleanupStatus{Name: name})
	}
	s := &t.list[i]
	s.LastRun, s.Removed, s.RemovedBytes, s.Skip, s.Error, s.Counts = r.Start, r.Removed, r.RemovedBytes, r.Skip, "", r.Counts
	if r.Err != nil {
		s.Error = r.Err.Error()
	}
	if r.Skip == "" && r.Err == nil {
		s.LastComplete, s.Skips = r.Start, 0
	} else {
		s.Skips++
	}
	if r.Removed > 0 || r.Err != nil {
		slog.Info("cleanup", "task", name, "removed", r.Removed, "removed_bytes", r.RemovedBytes, "skip", r.Skip, "error", s.Error, "counts", r.Counts)
	}
}

// Status returns a copy of the status of each task, in the order of their
// first report.
func (t *Tasks) Status() []CleanupStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.list)
}

// Allocated sums the allocated bytes of the files below path, without
// following a link.
func Allocated(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				total += st.Blocks * 512
			}
		}
		return nil
	})
	return total
}

// Status is the state of the loop after its last pass.
type Status struct {
	FreeBytes   uint64 `json:"free_bytes"`
	TotalBytes  uint64 `json:"total_bytes"`
	TargetBytes uint64 `json:"target_bytes"`
	// LastPass is the start of the last pass. LastComplete is the start of
	// the last pass that ended before its time: it reached the target, or
	// no source had more to give.
	LastPass     time.Time    `json:"last_pass,omitzero"`
	LastComplete time.Time    `json:"last_complete,omitzero"`
	Error        string       `json:"error,omitempty"`
	Tasks        []TaskStatus `json:"tasks"`
}

// Loop keeps the free space of the filesystem that holds Path.
type Loop struct {
	Path  string
	Tasks []Task
	// Measure reads the free and the total bytes of the filesystem of a
	// path; nil reads them with statfs. Now is the clock. A test replaces
	// both.
	Measure func(path string) (free, total uint64, err error)
	Now     func() time.Time

	mu     sync.Mutex
	status Status
}

// Measure reads the free bytes (for an unprivileged process) and the total
// bytes of the filesystem that holds path.
func Measure(path string) (free, total uint64, err error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return 0, 0, err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), uint64(fs.Blocks) * uint64(fs.Bsize), nil
}

// Space reads the free and the total bytes of the filesystem that holds
// path, with the loop's Measure.
func (l *Loop) Space(path string) (free, total uint64, err error) {
	if l.Measure != nil {
		return l.Measure(path)
	}
	return Measure(path)
}

func (l *Loop) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Run runs a pass at once and then each Interval until ctx ends.
func (l *Loop) Run(ctx context.Context) {
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		l.Pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Status returns a copy of the status after the last pass.
func (l *Loop) Status() Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.status
	s.Tasks = slices.Clone(s.Tasks)
	return s
}

// taskRun is what one pass did with one task.
type taskRun struct {
	// end: the last window ended a listing. ended: a listing removed
	// nothing, or the task reached its limit; the pass asks it no more.
	// cycle counts the removals since the start of the listing.
	end, ended     bool
	cycle, limit   int64
	skip           string
	removed, bytes int64
	kept           int64
}

// entry is a candidate of a task.
type entry struct {
	task int
	c    Candidate
}

// Pass runs one pass.
func (l *Loop) Pass(ctx context.Context) {
	start := l.now()
	free, total, err := l.Space(l.Path)
	if err != nil {
		l.mu.Lock()
		l.status.LastPass, l.status.Error = start, fmt.Sprintf("measure the free space: %v", err)
		l.mu.Unlock()
		slog.Warn("disk space pass", "path", l.Path, "cause", err)
		return
	}
	target := Target(total)
	var need int64
	if free < target {
		need = int64(target - free)
	}
	runs := make([]taskRun, len(l.Tasks))
	var removed int64
	complete := true
	if need > 0 {
		removed, complete = l.remove(ctx, runs, need, start.Add(PassTime))
	}
	l.record(runs, start, free, total, target, need, removed, complete)
}

// remove removes candidates, the oldest first, until the removed bytes
// cover need, no source has more, or the deadline stops a new round. Each
// round merges one window of each source. A source whose listing ended
// starts a new listing, until a listing removes nothing. It returns the
// removed bytes, and whether the pass reached the need or found nothing
// more to remove.
func (l *Loop) remove(ctx context.Context, runs []taskRun, need int64, deadline time.Time) (int64, bool) {
	var removed int64
	for removed < need {
		if ctx.Err() != nil || !l.now().Before(deadline) {
			return removed, false
		}
		var candidates []entry
		var releases []func()
		asked := false
		for i, t := range l.Tasks {
			r := &runs[i]
			if r.ended || r.skip != "" {
				continue
			}
			asked = true
			w := t.Source.Window()
			if w.Release != nil {
				releases = append(releases, w.Release)
			}
			r.kept += w.Kept
			r.limit = w.Limit
			if w.Skip != "" {
				r.skip = w.Skip
				continue
			}
			r.end = !w.More
			for _, c := range w.Candidates {
				candidates = append(candidates, entry{i, c})
			}
		}
		if !asked {
			break
		}
		slices.SortStableFunc(candidates, func(a, b entry) int { return a.c.Time.Compare(b.c.Time) })
		for _, e := range candidates {
			r := &runs[e.task]
			if removed >= need || ctx.Err() != nil {
				break
			}
			if r.skip != "" || r.limit > 0 && r.removed >= r.limit {
				continue
			}
			freed, skip := l.Tasks[e.task].Source.Remove(e.c)
			if skip != "" {
				r.skip = skip
				continue
			}
			// A removal that freed no bytes, for example of a mirror in
			// use, is not counted, so it starts no new listing. A source
			// with a Limit frees its space later and counts each removal.
			if freed == 0 && r.limit == 0 {
				continue
			}
			r.removed++
			r.cycle++
			r.bytes += freed
			removed += freed
		}
		for _, release := range releases {
			release()
		}
		// A source whose listing ended starts a new one in the next round,
		// unless the listing removed nothing.
		for i := range runs {
			r := &runs[i]
			if r.end {
				r.end, r.ended, r.cycle = false, r.cycle == 0, 0
			}
			if r.limit > 0 && r.removed >= r.limit {
				r.ended = true
			}
		}
	}
	return removed, true
}

func (l *Loop) record(runs []taskRun, start time.Time, free, total, target uint64, need, removed int64, complete bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.status.Tasks) != len(l.Tasks) {
		l.status.Tasks = make([]TaskStatus, len(l.Tasks))
	}
	var lines []string
	for i, t := range l.Tasks {
		r, s := runs[i], &l.status.Tasks[i]
		s.Name, s.Removed, s.RemovedBytes, s.Kept = t.Name, r.removed, r.bytes, r.kept
		if r.skip != "" {
			s.Skip, s.Skips = r.skip, s.Skips+1
		} else {
			s.Skip, s.Skips = "", 0
		}
		if r.removed > 0 || r.skip != "" {
			lines = append(lines, fmt.Sprintf("%s: removed %d (%d bytes), kept %d, skip %q", t.Name, r.removed, r.bytes, r.kept, r.skip))
		}
	}
	l.status.FreeBytes, l.status.TotalBytes, l.status.TargetBytes, l.status.LastPass, l.status.Error = free, total, target, start, ""
	if complete {
		l.status.LastComplete = start
	}
	if need > 0 {
		slog.Info("disk space pass", "path", l.Path, "free", free, "target", target, "need", need, "removed_bytes", removed,
			"seconds", l.now().Sub(start).Seconds(), "tasks", strings.Join(lines, "; "))
	}
}
