package attempt

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoundedLogKeepsSmallLogsAndLateDiagnostics(t *testing.T) {
	for _, size := range []int{0, 127, 128, 129, 1024, 10000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			body := bytes.Repeat([]byte("x"), size)
			if size > 128 {
				copy(body, []byte("start\n"))
				copy(body[len(body)-len("panic: failed module\n"):], []byte("panic: failed module\n"))
			}
			path := filepath.Join(t.TempDir(), "build.log")
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			// Use a small budget to exercise the same reader without large fixtures.
			view, n, err := boundedLog(f, 128)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(view)
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(got)) != n || n > 128 {
				t.Fatalf("unbounded view: size=%d declared=%d", len(got), n)
			}
			if size <= 128 {
				if !bytes.Equal(got, body) {
					t.Fatalf("small log changed: %q", got)
				}
			} else {
				if !bytes.HasPrefix(got, []byte("start\n")) || !bytes.HasSuffix(got, []byte("module\n")) || !bytes.Contains(got, []byte("bytes from the middle")) {
					t.Fatalf("missing boundaries or marker: %q", got)
				}
			}
		})
	}
}

func TestBoundedLogSnapshotsSizeAndRejectsDirectories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(path, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	view, n, err := boundedLog(f, 128)
	if err != nil {
		t.Fatal(err)
	}
	appended, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(appended, strings.Repeat("later", 1000))
	appended.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(view)
	if err != nil || string(got) != "original\n" || n != 9 {
		t.Fatalf("view followed growing log: %q %d %v", got, n, err)
	}
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, _, err := BoundedLog(dir); err == nil {
		t.Fatal("directory accepted as log")
	}
}
