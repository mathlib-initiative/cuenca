package hostservice

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestAttemptNativeCacheEvidenceThroughHostAPI(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err = client.AttemptCacheFile(t.Context(), spec.Name, "outputs", &output); code(err) != http.StatusConflict {
		t.Fatal(err)
	}
	write(t, filepath.Join(store.ResultDirectory(spec.Name), "lake-outputs.jsonl"), "\"2026-03-17\"\n", 0600)
	if err = run.End(); err != nil {
		t.Fatal(err)
	}
	if err = client.AttemptCacheFile(t.Context(), spec.Name, "outputs", &output); err != nil || output.String() != "\"2026-03-17\"\n" {
		t.Fatal(output.String(), err)
	}
	if err = client.AttemptCacheFile(t.Context(), spec.Name, "../result.json", &output); err == nil {
		t.Fatal("invalid file kind accepted")
	}
}

func TestAttemptMissingNativeCacheEvidenceIsNotFound(t *testing.T) {
	client, _, store, spec := attemptHost(t)
	if _, err := client.StartAttempt(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	run, err := store.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"outputs", "profile"} {
		if err := client.AttemptCacheFile(t.Context(), spec.Name, kind, io.Discard); code(err) != http.StatusConflict {
			t.Fatalf("running attempt %s: %v", kind, err)
		}
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"outputs", "profile"} {
		if err := client.AttemptCacheFile(t.Context(), spec.Name, kind, io.Discard); code(err) != http.StatusNotFound || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("absent optional %s: %v", kind, err)
		}
	}
	path := filepath.Join(store.ResultDirectory(spec.Name), "lake-cache-profile.json")
	write(t, path, "present profile\n", 0600)
	var output bytes.Buffer
	if err := client.AttemptCacheFile(t.Context(), spec.Name, "profile", &output); err != nil || output.String() != "present profile\n" {
		t.Fatalf("present evidence: %q %v", output.String(), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", path); err != nil {
		t.Fatal(err)
	}
	if err := client.AttemptCacheFile(t.Context(), spec.Name, "profile", io.Discard); code(err) != http.StatusInternalServerError || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid evidence treated as optional absence: %v", err)
	}
}
