package stub

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestProducedLogSerializesWithExternalRestore(t *testing.T) {
	if path := os.Getenv("CUENCA_TEST_RESTORE_LOCK"); path != "" {
		if err := os.WriteFile(path+".ready", nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := recordProduced(path, []string{"/head/compiled.olean"}); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "produced.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProducedLogSerializesWithExternalRestore$")
	cmd.Env = append(os.Environ(), "CUENCA_TEST_RESTORE_LOCK="+path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		if _, err := os.Stat(path + ".ready"); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("writer exited before it tried the lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case err := <-done:
		t.Fatalf("compiler writer bypassed the restore lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := f.WriteString("\n/head/restored.olean\n"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "\n/head/restored.olean\n\n/head/compiled.olean\n" {
		t.Fatalf("interleaved restore/compiler records: %q, %v", data, err)
	}
}
