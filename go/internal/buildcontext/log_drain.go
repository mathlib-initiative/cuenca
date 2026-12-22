package buildcontext

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
)

// LogDrain records log sink failures without closing a child process's output
// pipe. Each failed sink discards subsequent bytes; healthy sinks keep receiving
// them. It stores no output and keeps the sink's existing storage limits.
// Callers must report Err separately from the process outcome.
type LogDrain struct {
	mu       sync.Mutex
	failures []error
	// locks serialize the writes to each sink. Wrappers of one sink share
	// its lock, because a sink need not be safe for concurrent writes; a
	// slow sink delays only its own writers.
	locks  map[io.Writer]*sync.Mutex
	shared sync.Mutex
}

func (d *LogDrain) Writer(name string, writer io.Writer) io.Writer {
	return &drainingLog{owner: d, name: name, writer: writer, lock: d.lockOf(writer)}
}

// lockOf is the lock of a sink. A sink that cannot be a map key gets the
// shared lock.
func (d *LogDrain) lockOf(writer io.Writer) *sync.Mutex {
	if writer == nil || !reflect.TypeOf(writer).Comparable() {
		return &d.shared
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.locks == nil {
		d.locks = map[io.Writer]*sync.Mutex{}
	}
	if d.locks[writer] == nil {
		d.locks[writer] = &sync.Mutex{}
	}
	return d.locks[writer]
}

func (d *LogDrain) Record(name string, err error) {
	if err == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failures = append(d.failures, fmt.Errorf("%s: %w", name, err))
}

func (d *LogDrain) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Join(d.failures...)
}

type drainingLog struct {
	owner  *LogDrain
	name   string
	writer io.Writer
	lock   *sync.Mutex
	failed bool
}

func (w *drainingLog) Write(p []byte) (int, error) {
	w.lock.Lock()
	defer w.lock.Unlock()
	if !w.failed && w.writer != nil {
		n, err := w.writer.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.failed = true
			w.owner.Record(w.name, err)
		}
	}
	return len(p), nil
}
