package artifactio

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type failedReader struct{}

func (failedReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestFailedTransferPreservesDestination(t *testing.T) {
	for _, exists := range []bool{false, true} {
		dir := t.TempDir()
		dst := filepath.Join(dir, "output")
		if exists {
			if err := os.WriteFile(dst, []byte("original"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		body := io.MultiReader(strings.NewReader("partial"), failedReader{})
		if _, err := WriteFile(dst, body); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("error = %v", err)
		}
		got, err := os.ReadFile(dst)
		if exists && (err != nil || string(got) != "original") {
			t.Fatalf("destination changed: %q, %v", got, err)
		}
		if !exists && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial output published: %q, %v", got, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() != "output" {
				t.Fatalf("temporary file leaked: %s", entry.Name())
			}
		}
	}
}

func TestLimitReader(t *testing.T) {
	for _, tc := range []struct {
		body    string
		limit   int64
		wantErr error
	}{
		{"", 0, nil}, {"x", 0, ErrTooLarge},
		{"abc", 4, nil}, {"abc", 3, nil}, {"abcd", 3, ErrTooLarge},
	} {
		_, err := io.ReadAll(LimitReader(strings.NewReader(tc.body), tc.limit))
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("body %q, limit %d: %v, want %v", tc.body, tc.limit, err, tc.wantErr)
		}
	}
	dst := filepath.Join(t.TempDir(), "oversized")
	if _, err := WriteFile(dst, LimitReader(strings.NewReader("abcd"), 3)); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized artifact published: %v", err)
	}
}
