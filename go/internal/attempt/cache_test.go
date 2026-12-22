package attempt

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeCacheEvidenceIsExactBoundedAndOnlyAfterEnd(t *testing.T) {
	s, _ := open(t)
	if _, err := s.Accept(t.Context(), spec("cache-a1")); err != nil {
		t.Fatal(err)
	}
	run, err := s.Begin("cache-a1")
	if err != nil {
		t.Fatal(err)
	}
	dir := s.ResultDirectory("cache-a1")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lake-outputs.jsonl")
	if err = os.WriteFile(path, []byte("native map"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.OpenCacheFile("cache-a1", "outputs"); !errors.Is(err, ErrRunning) {
		t.Fatal(err)
	}
	if err = run.End(); err != nil {
		t.Fatal(err)
	}
	f, n, err := s.OpenCacheFile("cache-a1", "outputs")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil || n != 10 || string(data) != "native map" {
		t.Fatal(n, string(data), err)
	}
	if _, _, err = s.OpenCacheFile("cache-a1", "../result.json"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err = os.Truncate(path, (128<<20)+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.OpenCacheFile("cache-a1", "outputs"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("/etc/passwd", path); err != nil {
		t.Fatal(err)
	}
	if f, _, err = s.OpenCacheFile("cache-a1", "outputs"); err == nil {
		f.Close()
		t.Fatal("followed evidence symlink")
	}
}
