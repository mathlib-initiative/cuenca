package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// pinned exits 2 for a source refusal and 1 for every other failure, also
// for a failed Git process; build still passes the child's status on.
func TestPinnedExitStatus(t *testing.T) {
	git128 := exec.Command("sh", "-c", "exit 128").Run()
	var exit *exec.ExitError
	if !errors.As(git128, &exit) || exit.ExitCode() != 128 {
		t.Fatalf("child status %v", git128)
	}
	for _, c := range []struct {
		command string
		err     error
		want    int
	}{
		{"pinned", nil, 0},
		{"pinned", fmt.Errorf("dependency dep: %w", fmt.Errorf("%w: submodule", prep.ErrUnpinned)), exitSourceRefused},
		{"pinned", fmt.Errorf("fetch: %w", git128), exitInfrastructure},
		{"pinned", errors.New("not a pinned source"), exitInfrastructure},
		{"build", git128, 128},
	} {
		if got := exitStatus(c.command, c.err); got != c.want {
			t.Errorf("%s %v: status %d, want %d", c.command, c.err, got, c.want)
		}
	}
}

func TestCheckoutRejectsMissingInputsAndExtraArguments(t *testing.T) {
	base := t.TempDir()
	destination := filepath.Join(base, "checkout")
	complete := []string{"checkout", "--mirrors", filepath.Join(base, "mirrors"), "--url", "file:///nonexistent/repository", "--commit", strings.Repeat("a", 40), "--destination", destination}
	for _, args := range [][]string{
		complete[:len(complete)-2],
		append(complete[:len(complete):len(complete)], "extra"),
	} {
		err := run(t.Context(), args)
		if err == nil || !strings.Contains(err.Error(), "checkout requires") {
			t.Fatalf("accepted %q: %v", args, err)
		}
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatal("rejected arguments created a checkout")
	}
}
