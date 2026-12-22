package buildcontext

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

type failedLog struct {
	calls int
	short bool
}

func (w *failedLog) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) / 2, nil
	}
	return 0, syscall.ENOSPC
}

func TestLogDrainKeepsHealthySinksAndRecordsFailures(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(map[bool]string{false: "ENOSPC", true: "short-write"}[short], func(t *testing.T) {
			var drain LogDrain
			bad := &failedLog{short: short}
			var healthy bytes.Buffer
			writer := io.MultiWriter(drain.Writer("failed", bad), drain.Writer("healthy", &healthy))
			for range 3 {
				if n, e := writer.Write([]byte("retained")); n != 8 || e != nil {
					t.Fatal(n, e)
				}
			}
			want := error(syscall.ENOSPC)
			if short {
				want = io.ErrShortWrite
			}
			if bad.calls != 1 || healthy.String() != "retainedretainedretained" || !errors.Is(drain.Err(), want) {
				t.Fatal(bad.calls, healthy.String(), drain.Err())
			}
		})
	}
}

func TestLogDrainSharedSinkConcurrentWrites(t *testing.T) {
	var drain LogDrain
	var sink bytes.Buffer
	writer := drain.Writer("shared", &sink)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range 100 {
				_, _ = writer.Write([]byte("line\n"))
			}
		})
	}
	wg.Wait()
	if sink.Len() != 1000 || drain.Err() != nil {
		t.Fatal(sink.Len(), drain.Err())
	}
}

func TestCachePreparationPreservesLogFailureInReceipt(t *testing.T) {
	desc, profile, logs, base := prepareFixture(t)
	description, err := Load(desc)
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, filepath.Join(description.ToolchainRoot, "bin/lake"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo fixture-lake; exit 0; fi\nhead -c 262144 /dev/zero\nexit 0\n", 0700)
	failed := &failedLog{}
	receipt, err := PrepareCache(t.Context(), desc, nil, base, profile, logs, failed, io.Discard)
	if err != nil || receipt.ExitCode != 0 || receipt.LoggingError == "" || failed.calls != 1 {
		t.Fatalf("cache outcome or diagnostics lost: %+v %v", receipt, err)
	}
	data, err := os.ReadFile(filepath.Join(logs, "lake-cache-prepare.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved CachePreparation
	if err = json.Unmarshal(data, &saved); err != nil || saved.LoggingError != receipt.LoggingError {
		t.Fatal("durable receipt lost logging failure", err, saved)
	}
}

func TestLogDrainAliasedStdoutStderr(t *testing.T) {
	var drain LogDrain
	var shared bytes.Buffer
	stdout, stderr := drain.Writer("stdout", &shared), drain.Writer("stderr", &shared)
	var writes sync.WaitGroup
	for _, stream := range []io.Writer{stdout, stderr} {
		writes.Go(func() {
			for range 1000 {
				_, _ = stream.Write([]byte("line\n"))
			}
		})
	}
	writes.Wait()
	if shared.Len() != 10000 || drain.Err() != nil {
		t.Fatal(shared.Len(), drain.Err())
	}
}
