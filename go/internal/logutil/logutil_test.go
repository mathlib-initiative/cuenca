package logutil

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// capture runs f with os.Stderr replaced and returns what f wrote to it.
func capture(t *testing.T, f func()) string {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = write
	defer func() { os.Stderr = old }()
	f()
	write.Close()
	b, _ := io.ReadAll(read)
	return string(b)
}

func TestFileOwnsRecordsKeepsStderrForErrors(t *testing.T) {
	for _, owns := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "log")
		stderr := capture(t, func() {
			log, done, err := Setup(Options{Level: slog.LevelInfo, Component: "stub", FilePath: path, FileOwnsRecords: owns})
			if err != nil {
				t.Fatal(err)
			}
			log = log.With("job", "j1")
			log.Debug("hidden")
			log.Info("job complete")
			log.Warn("fallback")
			log.Error("transfer failed")
			if err := done(); err != nil {
				t.Fatal(err)
			}
		})
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// The file holds every record at the configured level, with the attributes.
		if got := strings.Count(string(file), "\n"); got != 3 || strings.Contains(string(file), "hidden") || strings.Count(string(file), "component=stub job=j1") != 3 {
			t.Fatalf("file with owns=%v:\n%s", owns, file)
		}
		want := map[bool]int{true: 1, false: 3}[owns]
		if got := strings.Count(stderr, "\n"); got != want || !strings.Contains(stderr, "transfer failed") || !strings.Contains(stderr, "component=stub job=j1") {
			t.Fatalf("stderr with owns=%v: %d records, want %d:\n%s", owns, got, want, stderr)
		}
	}
	// Without a file the option has no effect.
	stderr := capture(t, func() {
		log, _, _ := Setup(Options{FileOwnsRecords: true})
		log.Info("still here")
	})
	if !strings.Contains(stderr, "still here") {
		t.Fatalf("records lost without a file: %q", stderr)
	}
}

type failedFile struct{ calls int }

func (f *failedFile) Write(p []byte) (int, error) { f.calls++; return 0, syscall.ENOSPC }
func (f *failedFile) Close() error                { return nil }

func TestFileLoggingFailureDrainsAndReportsOnce(t *testing.T) {
	f := &failedFile{}
	var stderr strings.Builder
	w := &fileLog{writer: f, stderr: &stderr}
	for range 3 {
		if n, err := w.Write([]byte("diagnostic\n")); n != 11 || err != nil {
			t.Fatalf("log failure escaped: %d %v", n, err)
		}
	}
	if f.calls != 1 || strings.Count(stderr.String(), "diagnostic log write failed") != 1 || !errors.Is(w.Close(), syscall.ENOSPC) {
		t.Fatalf("failure not retained once: calls=%d %q", f.calls, stderr.String())
	}
}
