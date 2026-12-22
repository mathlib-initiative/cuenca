package buildrun

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

type diskFullLog struct{ calls int }

func (w *diskFullLog) Write(p []byte) (int, error) { w.calls++; return 0, syscall.ENOSPC }

func TestLoggingFailurePreservesLakeOutcomeAndOutputMap(t *testing.T) {
	for _, exit := range []int{0, 7} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			cfg := asyncCacheConfig(t, `head -c 262144 /dev/zero; echo stderr-still-recorded >&2; prev=''; for arg in "$@"; do if [ "$prev" = -o ]; then printf '"2026-03-17"\n' > "$arg"; fi; prev="$arg"; done; exit `+fmt.Sprint(exit))
			cfg.Workers, cfg.HeadWorkerSlots = 0, 1
			failed := &diskFullLog{}
			var stderr bytes.Buffer
			cfg.Stdout, cfg.Stderr = failed, &stderr
			result, err := Run(t.Context(), cfg)
			want := "succeeded"
			if exit != 0 {
				want = "failed"
			}
			if result.State != want || result.BuildExitCode == nil || *result.BuildExitCode != exit || !result.Cleanup || !strings.Contains(result.LoggingError, "no space left") {
				t.Fatalf("lost process outcome: %+v %v", result, err)
			}
			if (exit == 0) != (err == nil) || failed.calls != 1 || !strings.Contains(stderr.String(), "stderr-still-recorded") {
				t.Fatal(err, failed.calls, stderr.String())
			}
			data, e := os.ReadFile(filepath.Join(cfg.Directory, "lake-outputs.jsonl"))
			if e != nil || string(data) != "\"2026-03-17\"\n" {
				t.Fatalf("map not saved after noisy output: %q %v", data, e)
			}
			log, e := os.ReadFile(filepath.Join(cfg.Directory, "build.log"))
			if e != nil || len(log) < 262144 || !bytes.Contains(log, []byte("stderr-still-recorded")) {
				t.Fatal("healthy log did not receive all output", len(log), e)
			}
			saved, e := os.ReadFile(filepath.Join(cfg.Directory, "result.json"))
			if e != nil || !bytes.Contains(saved, []byte("logging_error")) {
				t.Fatal("logging failure missing from durable result", e)
			}
		})
	}
}

func TestLoggingFailureRecordedWhenPreparationFails(t *testing.T) {
	cfg := asyncCacheConfig(t, "exit 0")
	cfg.Workers, cfg.HeadWorkerSlots = 0, 1
	cfg.LakeCache.MathlibCacheDirectory = filepath.Join(t.TempDir(), "mathlib")
	file(t, filepath.Join(cfg.Spec.ToolchainRoot, "bin/lake"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo test-version; exit; fi\nhead -c 262144 /dev/zero\nkill -9 $$\n")
	var stderr bytes.Buffer
	cfg.Stdout, cfg.Stderr = &diskFullLog{}, &stderr
	result, err := Run(t.Context(), cfg)
	if err == nil || result.BuildExitCode != nil || !strings.Contains(result.LoggingError, "no space left") || !strings.Contains(result.Error, "Mathlib cache get: signal: killed") {
		t.Fatalf("preparation outcome/log failure lost: %+v %v", result, err)
	}
	if strings.Contains(stderr.String(), "head dependencies prepared") {
		t.Fatalf("failed preparation logged success: %s", stderr.String())
	}
}

func TestDiagnosticFloodPreservesFailureAndBoundsBuildLog(t *testing.T) {
	cfg, _ := setup(t, "echo first-diagnostic; head -c 41943040 /dev/zero; echo final-compiler-panic >&2; exit 7")
	r, err := Run(t.Context(), cfg)
	if err == nil || r.State != "failed" || r.BuildExitCode == nil || *r.BuildExitCode != 7 || !r.Cleanup {
		t.Fatalf("lost compiler result: %+v %v", r, err)
	}
	path := filepath.Join(cfg.Directory, "build.log")
	v, err := diaglog.OpenView(path)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	b, err := io.ReadAll(v)
	if err != nil || !bytes.HasPrefix(b, []byte("cuenca scheduler: lake-default\nfirst-diagnostic\n")) || !bytes.Contains(b, []byte("omitted")) || !bytes.Contains(b, []byte("final-compiler-panic")) {
		t.Fatalf("lost diagnostics: length %d error %v", len(b), err)
	}
	var size int64
	paths, _ := filepath.Glob(path + "*")
	for _, p := range paths {
		st, e := os.Stat(p)
		if e != nil {
			t.Fatal(e)
		}
		size += st.Size()
	}
	if size > 32<<20+4096 {
		t.Fatalf("raw logs exceed bound: %d", size)
	}
}

func TestCancellationDrainsDiagnosticFlood(t *testing.T) {
	cfg, _ := setup(t, "while :; do head -c 65536 /dev/zero; done")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan Result, 1)
	go func() { r, _ := Run(ctx, cfg); done <- r }()
	wait(t, func() bool {
		st, e := os.Stat(filepath.Join(cfg.Directory, "build.log"))
		return e == nil && st.Size() >= 65536
	})
	cancel()
	select {
	case r := <-done:
		if r.State != "cancelled" || !r.Cleanup || r.BuildExitCode != nil {
			t.Fatalf("flood changed cancellation: %+v", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("diagnostic flood prevented cancellation")
	}
}
