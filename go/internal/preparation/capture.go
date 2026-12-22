package preparation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"golang.org/x/sys/unix"
)

// ErrOver: the host decided the preparation before this capture took it.
var ErrOver = errors.New("the preparation is over")

// Dirs are the sandbox's view of one preparation.
type Dirs struct {
	// Control is the record's control/ directory, mounted read-only.
	Control string
	// Output is the record's out/ directory, the only writable host path.
	Output string
	// Mirrors is the capture Git mirror directory.
	Mirrors string
	// Work is private scratch space (a tmpfs).
	Work string
}

// beginWait bounds how long a capture waits for an inspection's lock.
var beginWait = 30 * time.Second

// Capture runs one preparation in the sandbox: it takes control/lock,
// refuses a preparation that the host ended or cancelled, captures the
// pinned source into out/ and writes out/done last. The capture's own
// outcome is in out/done; the returned error is only a protocol failure.
func Capture(ctx context.Context, d Dirs, source prep.PinnedSource) error {
	var lock *os.File
	for deadline := time.Now().Add(beginWait); ; {
		var err error
		lock, err = lockFile(filepath.Join(d.Control, "lock"))
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer lock.Close()
	for _, file := range []string{"ended", "cancel", "expired"} {
		if exists(filepath.Join(d.Control, file)) {
			return fmt.Errorf("%w: %s", ErrOver, file)
		}
	}
	if exists(filepath.Join(d.Output, "started")) {
		return fmt.Errorf("%w: a capture took it before", ErrOver)
	}
	if err := mark(filepath.Join(d.Output, "started")); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(d.Output, "log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	bounded := &boundedLog{w: log, remaining: MaxLogBytes}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopped := errors.New("stopped by the host")
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if exists(filepath.Join(d.Control, "cancel")) || exists(filepath.Join(d.Control, "expired")) {
					cancel(stopped)
					return
				}
			}
		}
	}()
	_, err = prep.CapturePinned(ctx, prep.PinnedCapture{Source: source, Mirrors: d.Mirrors, Work: d.Work, Output: d.Output, Log: bounded})
	report := Report{Version: Version, State: Succeeded}
	switch {
	case err == nil:
	case errors.Is(context.Cause(ctx), stopped):
		report = Report{Version: Version, State: Cancelled}
	case errors.Is(err, prep.ErrUnpinned):
		report = Report{Version: Version, State: Failed, Reason: ReasonSource, Message: clean(err.Error())}
	default:
		report = Report{Version: Version, State: Failed, Reason: ReasonInfrastructure, Message: clean(err.Error())}
	}
	if err != nil {
		fmt.Fprintf(bounded, "cuenca-capture failed: %s\n", clean(err.Error()))
	}
	b, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(d.Output, "done"), b)
}

// boundedLog keeps the first MaxLogBytes of the capture log.
type boundedLog struct {
	mu        sync.Mutex
	w         io.Writer
	remaining int64
}

func (l *boundedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := int64(len(p))
	if n > l.remaining {
		p = p[:l.remaining]
	}
	l.remaining -= int64(len(p))
	if len(p) > 0 {
		if _, err := l.w.Write(p); err != nil {
			return 0, err
		}
	}
	return int(n), nil
}
