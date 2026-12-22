//go:build !linux

package buildcontext

import (
	"errors"
	"os"
	"os/exec"
)

// runSandboxed waits for the launcher. LakeSandbox.Validate refuses every
// system except Linux, so only tests reach this.
func runSandboxed(cmd *exec.Cmd) error {
	return cmd.Run()
}

// cloneFile reports no reflink support; ingest then copies the bytes.
func cloneFile(out, in *os.File) error {
	return errors.ErrUnsupported
}

// renameNoReplace links the private file under the target name and drops
// the private name; link never replaces a name.
func renameNoReplace(fromDir *os.File, from string, toDir *os.File, to string) error {
	return linkNoReplace(fromDir, from, toDir, to)
}
