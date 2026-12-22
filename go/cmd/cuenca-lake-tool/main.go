// Command cuenca-lake-tool converts stock Lake invocations into Cuenca jobs.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/stub"
)

func fail(message string) {
	fmt.Fprintln(os.Stderr, "cuenca-lake:", message)
	os.Exit(1)
}

// A failed bridge or a killed stub is not a compiler diagnostic. Record it
// before Lake turns this invocation into a failed build job.
func fault(err error) {
	if e := stub.RecordFault(os.Getenv("LAKE_DIST_FAULT_LOG"), "cuenca-lake-tool", stub.ExitExecutorError); e != nil {
		fmt.Fprintln(os.Stderr, "cuenca-lake: record executor failure:", e)
	}
	fmt.Fprintln(os.Stderr, "cuenca-lake:", err)
	os.Exit(stub.ExitExecutorError)
}

func must(err error) {
	if err != nil {
		fault(err)
	}
}

func main() {
	tool := filepath.Base(os.Args[0])
	args := os.Args[1:]
	root := os.Getenv("LEAN_SYSROOT")
	stubPath := os.Getenv("LAKE_WRAPPED_EXEC")
	if !filepath.IsAbs(root) || !filepath.IsAbs(os.Getenv("TMPDIR")) || !filepath.IsAbs(stubPath) {
		fail("expected an absolute Lean root, attempt scratch directory and stub")
	}
	cmd := filepath.Join(root, "bin", tool)
	self, err := os.Executable()
	must(err)
	if target, e := os.Stat(cmd); e == nil {
		info, e := os.Stat(self)
		must(e)
		if os.SameFile(target, info) {
			fail("tool bridge would invoke itself")
		}
	}
	action := readLakeAction(tool, args)
	if action.local {
		must(syscall.Exec(cmd, append([]string{cmd}, args...), os.Environ()))
		return
	}
	manifest := map[string]any{"schema_version": 2, "job_id": action.id, "cmd": cmd, "args": args,
		"env": action.env, "cwd": nil, "inputs": action.inputs, "outputs": action.outputs,
		"closure": action.closure, "fill_setup": false}
	f, err := os.CreateTemp("", "manifest-*.json")
	must(err)
	must(json.NewEncoder(f).Encode(manifest))
	must(f.Close())
	child := exec.Command(stubPath, f.Name())
	if action.keepSetup {
		child.Env = append(os.Environ(), "LAKE_DIST_DROP_SETUP=")
	}
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	err = child.Run()
	must(os.Remove(f.Name()))
	if e, ok := err.(*exec.ExitError); ok {
		if e.ExitCode() < 0 {
			fault(e)
		}
		os.Exit(e.ExitCode())
	}
	must(err)
	if action.compiled != "" {
		must(os.WriteFile(filepath.Join(os.TempDir(), action.compiled+".compiled"), nil, 0600))
	}
}
