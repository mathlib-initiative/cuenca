// Package logutil constructs the slog.Logger every binary uses.
//
// Writes a human-readable text record to stderr. If FilePath is set, the
// same record goes to its bounded prefix/tail log. A process lock keeps records
// together even when multiple stub processes share the log. A process
// whose stderr belongs to someone else (Lake shows a stub's stderr as the
// compiler's output) sets FileOwnsRecords: the file is then the log, and
// stderr carries only errors. Such a process can also send its stderr records
// to a Held writer and release them only when they belong there.
package logutil

import (
	"context"
	"errors"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
)

// Options configures Setup. Zero value yields an INFO-level stderr-only
// logger with no component tag.
type Options struct {
	Level     slog.Level
	Component string // attached as a "component" attribute on every record
	FilePath  string // empty → stderr only
	// FileOwnsRecords, with a FilePath, keeps records below ERROR out of
	// stderr. Without a FilePath it has no effect.
	FileOwnsRecords bool
	// Stderr receives the stderr records and the report of a failed file
	// write. Nil means os.Stderr.
	Stderr io.Writer
}

// Held keeps the records of a process in memory until the process knows
// that they belong on its stderr. It keeps whole records up to a limit of
// bytes and counts the records after the limit.
type Held struct {
	mu      sync.Mutex
	limit   int
	records []byte
	dropped int
}

// NewHeld returns a Held that keeps at most limit bytes.
func NewHeld(limit int) *Held { return &Held{limit: limit} }

func (h *Held) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.records)+len(p) > h.limit {
		h.dropped++
	} else {
		h.records = append(h.records, p...)
	}
	return len(p), nil
}

// WriteTo writes the held records and the count of dropped records to w.
func (h *Held) WriteTo(w io.Writer) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data := h.records
	if h.dropped > 0 {
		data = fmt.Appendf(slices.Clip(data), "cuenca: %d later log records were dropped from stderr\n", h.dropped)
	}
	n, err := w.Write(data)
	return int64(n), err
}

// both sends a record to two handlers, each with its own level.
type both struct{ a, b slog.Handler }

// Diagnostic I/O failures must not affect a stub's compiler result. Report the
// first failure to stderr and keep consuming subsequent records.
type fileLog struct {
	mu     sync.Mutex
	writer io.WriteCloser
	stderr io.Writer
	err    error
}

func (w *fileLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		n, err := w.writer.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.err = err
			fmt.Fprintln(w.stderr, "cuenca: diagnostic log write failed:", err)
		}
	}
	return len(p), nil
}

func (w *fileLog) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return errors.Join(w.err, w.writer.Close())
}

func (h both) Enabled(ctx context.Context, l slog.Level) bool {
	return h.a.Enabled(ctx, l) || h.b.Enabled(ctx, l)
}

func (h both) Handle(ctx context.Context, r slog.Record) error {
	var first error
	for _, t := range []slog.Handler{h.a, h.b} {
		if t.Enabled(ctx, r.Level) {
			if err := t.Handle(ctx, r.Clone()); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

func (h both) WithAttrs(attrs []slog.Attr) slog.Handler {
	return both{h.a.WithAttrs(attrs), h.b.WithAttrs(attrs)}
}

func (h both) WithGroup(name string) slog.Handler {
	return both{h.a.WithGroup(name), h.b.WithGroup(name)}
}

// Setup returns the logger and a cleanup func. The cleanup closes the
// optional file sink; safe to call even when no file was opened.
func Setup(opts Options) (*slog.Logger, func() error, error) {
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	var h slog.Handler = slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: opts.Level})
	cleanup := func() error { return nil }
	if opts.FilePath != "" {
		f, err := diaglog.Open(opts.FilePath, diaglog.Stub)
		if err != nil {
			return nil, nil, fmt.Errorf("open log file %s: %w", opts.FilePath, err)
		}
		if opts.FileOwnsRecords {
			h = slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: max(opts.Level, slog.LevelError)})
		}
		file := &fileLog{writer: f, stderr: stderr}
		h = both{h, slog.NewTextHandler(file, &slog.HandlerOptions{Level: opts.Level})}
		cleanup = file.Close
	}
	log := slog.New(h)
	if opts.Component != "" {
		log = log.With("component", opts.Component)
	}
	return log, cleanup, nil
}

// ParseLevel maps DEBUG|INFO|WARN|ERROR to a slog.Level. Unknown or empty
// inputs yield INFO.
func ParseLevel(s string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
