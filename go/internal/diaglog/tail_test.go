package diaglog

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tailOf opens a view, checks that the whole view ends with the tail, and
// returns the tail text and its truncation flag.
func tailOf(t *testing.T, path string, limit int64) (string, bool) {
	t.Helper()
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	reader, n, truncated := v.Tail(limit)
	b, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != n || n > max(limit, 0) {
		t.Fatalf("tail of %d bytes reported %d, limit %d", len(b), n, limit)
	}
	if truncated != (n < v.Size) {
		t.Fatalf("truncated=%v with %d of %d bytes", truncated, n, v.Size)
	}
	whole := readLog(t, path)
	if !strings.HasSuffix(whole, string(b)) {
		t.Fatalf("tail %q is not the end of %q", b, whole)
	}
	return string(b), truncated
}

func writeLog(t *testing.T, path string, limits Limits, text string) *Writer {
	t.Helper()
	w, err := Open(path, limits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestTailOfShortAndPrefixOnlyLogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w := writeLog(t, path, Limits{64, 64}, "short\n")
	defer w.Close()
	if got, truncated := tailOf(t, path, 1024); got != "short\n" || truncated {
		t.Fatalf("%q %v", got, truncated)
	}
	if got, truncated := tailOf(t, path, 3); got != "rt\n" || !truncated {
		t.Fatalf("%q %v", got, truncated)
	}
	if got, truncated := tailOf(t, path, 0); got != "" || !truncated {
		t.Fatalf("%q %v", got, truncated)
	}
}

func TestTailSpansBothTailFilesAndStopsAtTheMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	// 64 prefix, then 64 + 64 + 32: the older tail is full, the active one
	// holds 32 bytes, and 64 bytes are omitted.
	input := strings.Repeat("P", 64) + strings.Repeat("o", 64) + strings.Repeat("A", 64) + strings.Repeat("B", 32)
	w := writeLog(t, path, Limits{64, 64}, input)
	defer w.Close()
	s, err := readState(path)
	if err != nil || s.Sizes[s.Active] != 32 || s.Sizes[1-s.Active] != 64 {
		t.Fatalf("unexpected layout %+v %v", s, err)
	}
	// Below the active tail.
	if got, truncated := tailOf(t, path, 10); got != strings.Repeat("B", 10) || !truncated {
		t.Fatalf("%q", got)
	}
	// Spans the two tail files.
	if got, _ := tailOf(t, path, 40); got != strings.Repeat("A", 8)+strings.Repeat("B", 32) {
		t.Fatalf("%q", got)
	}
	// Both tail files exactly.
	if got, _ := tailOf(t, path, 96); got != strings.Repeat("A", 64)+strings.Repeat("B", 32) {
		t.Fatalf("%q", got)
	}
	// The marker is never cut: a tail that reaches into it stops before it.
	if got, truncated := tailOf(t, path, 100); got != strings.Repeat("A", 64)+strings.Repeat("B", 32) || !truncated {
		t.Fatalf("%q", got)
	}
	// A larger tail holds the whole marker and the end of the prefix.
	whole := readLog(t, path)
	got, truncated := tailOf(t, path, int64(len(whole))-5)
	if !strings.Contains(got, "omitted 64 diagnostic bytes") || got[:59] != strings.Repeat("P", 59) || !truncated {
		t.Fatalf("%q", got)
	}
	if got, truncated := tailOf(t, path, int64(len(whole))); got != whole || truncated {
		t.Fatalf("whole view: %q %v", got, truncated)
	}
}

func TestTailOfUnmanagedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte("plain log text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, truncated := tailOf(t, path, 5); got != "text\n" || !truncated {
		t.Fatalf("%q %v", got, truncated)
	}
	if got, truncated := tailOf(t, path, 1<<20); got != "plain log text\n" || truncated {
		t.Fatalf("%q %v", got, truncated)
	}
}

func TestTailDetectsRotationBetweenOpenAndRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w := writeLog(t, path, Limits{64, 64}, strings.Repeat("a", 192))
	defer w.Close()
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	reader, _, _ := v.Tail(32)
	if _, err := w.Write(bytes.Repeat([]byte("b"), 4096)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(reader); err == nil || !strings.Contains(err.Error(), "changed during reading") {
		t.Fatalf("mixed generations in a tail: %v", err)
	}
}

func TestTailAfterAFullReadStartsAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w := writeLog(t, path, Limits{64, 64}, strings.Repeat("x", 100)+"END")
	defer w.Close()
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if _, err := io.ReadAll(v); err != nil {
		t.Fatal(err)
	}
	reader, n, _ := v.Tail(3)
	b, err := io.ReadAll(reader)
	if err != nil || string(b) != "END" || n != 3 {
		t.Fatalf("%q %d %v", b, n, err)
	}
}
