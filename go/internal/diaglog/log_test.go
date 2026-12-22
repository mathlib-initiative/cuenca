package diaglog

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func readLog(t *testing.T, path string) string {
	t.Helper()
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	b, err := io.ReadAll(v)
	if err != nil || int64(len(b)) != v.Size {
		t.Fatalf("view size=%d bytes=%d: %v", v.Size, len(b), err)
	}
	return string(b)
}

func TestSmallLogsStayByteIdenticalAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	for _, text := range []string{"first\n", "second\n"} {
		w, err := Open(path, Limits{64, 64})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, text); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	want := "first\nsecond\n"
	if got := readLog(t, path); got != want {
		t.Fatalf("%q", got)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Fatalf("base: %q %v", b, err)
	}
}

func TestFloodRetainsPrefixRecentTailAndExactOmissionCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w, err := Open(path, Limits{64, 64})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	input := strings.Repeat("P", 64) + strings.Repeat("m", 10000) + strings.Repeat("Z", 64)
	for i := 0; i < len(input); i += 31 {
		if _, err = io.WriteString(w, input[i:min(i+31, len(input))]); err != nil {
			t.Fatal(err)
		}
	}
	s, err := readState(path)
	if err != nil {
		t.Fatal(err)
	}
	got := readLog(t, path)
	omitted := int64(len(input)) - s.Prefix - s.Sizes[0] - s.Sizes[1]
	if !strings.HasPrefix(got, strings.Repeat("P", 64)) || !strings.HasSuffix(got, strings.Repeat("Z", 64)) || !strings.Contains(got, fmt.Sprintf("omitted %d diagnostic bytes", omitted)) {
		t.Fatalf("retained view: %q", got)
	}
	assertDiskBound(t, path, 64+2*64+4096)
}

func assertDiskBound(t *testing.T, path string, bound int64) {
	t.Helper()
	files, err := filepath.Glob(path + "*")
	if err != nil {
		t.Fatal(err)
	}
	var size int64
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		size += st.Size()
	}
	if size > bound {
		t.Fatalf("diagnostic files %d bytes exceed %d", size, bound)
	}
}

func TestSlowReaderCannotBlockRotationOrRetainDiskGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.log")
	w, err := Open(path, Limits{64, 64})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Write(bytes.Repeat([]byte("a"), 192))
	v, err := OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	done := make(chan error, 1)
	go func() { _, err := w.Write(bytes.Repeat([]byte("b"), 4096)); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader blocked writer")
	}
	if _, err := io.ReadAll(v); err == nil || !strings.Contains(err.Error(), "changed during reading") {
		t.Fatalf("mixed live generations: %v", err)
	}
	assertDiskBound(t, path, 64+2*64+4096)
}

func TestConcurrentProcessesShareOneBound(t *testing.T) {
	if os.Getenv("CUENCA_DIAGLOG_CHILD") != "" {
		w, err := Open(os.Getenv("CUENCA_DIAGLOG_CHILD"), Limits{128, 128})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for range 50 {
			if _, err := w.Write(bytes.Repeat([]byte("x"), 23)); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	path := filepath.Join(t.TempDir(), "stub.log")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestConcurrentProcessesShareOneBound$")
			cmd.Env = append(os.Environ(), "CUENCA_DIAGLOG_CHILD="+path)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("child: %v %s", err, b)
			}
		})
	}
	wg.Wait()
	s, err := readState(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 4*50*23 {
		t.Fatalf("lost concurrent writes: %+v", s)
	}
	assertDiskBound(t, path, 128+2*128+4096)
	readLog(t, path)
}

func TestInterruptedAppendDiscardedBeforeNextWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w, err := Open(path, Limits{64, 64})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Write([]byte("committed\n"))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("uncommitted\n")
	f.Close()
	w.Write([]byte("next\n"))
	if got := readLog(t, path); got != "committed\nnext\n" {
		t.Fatalf("%q", got)
	}
}

func TestRemoveClearsSidecarsAndRejectsSpecialFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.log")
	w, err := Open(path, Limits{64, 64})
	if err != nil {
		t.Fatal(err)
	}
	w.Write(bytes.Repeat([]byte("x"), 400))
	w.Close()
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(path + "*")
	if len(files) != 0 {
		t.Fatal(files)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	os.WriteFile(outside, []byte("untouched"), 0600)
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if w, err := Open(path, Limits{64, 64}); err == nil {
		w.Close()
		t.Fatal("symlink accepted")
	}
	if _, err := OpenView(path); err == nil {
		t.Fatal("symlink reader accepted")
	}
	if b, _ := os.ReadFile(outside); string(b) != "untouched" {
		t.Fatal("modified symlink target")
	}
}

func TestStateWriteFailureKeepsCommittedViewAndCanResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	w, err := Open(path, Limits{64, 64})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := io.WriteString(w, "before\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".state.tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "uncommitted\n"); err == nil {
		t.Fatal("state write failure hidden")
	}
	if got := readLog(t, path); got != "before\n" {
		t.Fatalf("uncommitted suffix exposed: %q", got)
	}
	if err := os.Remove(path + ".state.tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "after\n"); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, path); got != "before\nafter\n" {
		t.Fatalf("recovery: %q", got)
	}
}
