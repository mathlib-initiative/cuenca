package stub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// The head audits declared paths. Workers check input identity independently.
func (cfg Config) recordOutputs(outputs []string) error {
	return recordProduced(cfg.ProducedLog, outputs)
}

// recordProduced appends a finished job's outputs to the produced log. The
// record starts with a newline, so a record that an earlier, failed append
// left incomplete cannot swallow this one's first path.
func recordProduced(producedLog string, outputs []string) error {
	if producedLog == "" || len(outputs) == 0 {
		return nil
	}
	f, err := os.OpenFile(producedLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	// Lake's restore journal uses the same lock: its buffered writes must not
	// interleave with compiler output records from another process.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return err
	}
	_, err = f.WriteString("\n" + strings.Join(outputs, "\n") + "\n")
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// RecordFault appends one line for a job that ended with an error of the
// executor and not with a result of the compiler: the manifest's path and the
// exit status. Lake reports such a job as failed, like a compile error. The
// build reads the record to say which of the two a failed build is. The
// stub command also calls it when its own setup fails before Run.
func RecordFault(path, manifest string, code int) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%d %s\n", code, manifest)
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

// removeHeadOutputs deletes a job's outputs on the head after a failure that
// may have left some of them written. Lake keeps a module's old trace when
// its job fails; new outputs beside that trace would pass for up to date in a
// later build whose inputs match the old trace.
func removeHeadOutputs(outputs []string) {
	for _, path := range outputs {
		_ = os.Remove(path)
	}
}

// dropSetup deletes the job's setup files on the head. The caller must
// retain any setup that a later tool invocation will read.
func (j *job) dropSetup() {
	if !j.cfg.DropSetup {
		return
	}
	for _, path := range j.setupFiles {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			j.log.Warn("remove setup file", "path", path, "error", err)
		}
	}
}

// nativePackTraces identifies Lake's head-generated trace inputs. Ordinary
// compiler jobs keep the existing input materialization path.
func nativePackTraces(m *pb.Manifest) []string {
	if !strings.HasSuffix(m.JobId, ":ltar") || m.Cmd != filepath.Join(m.Toolchain, "leantar") || len(m.Outputs) != 1 || !strings.HasSuffix(m.Outputs[0], ".ltar") {
		return nil
	}
	var paths []string
	for _, p := range m.Inputs {
		if strings.HasSuffix(p, ".trace") {
			paths = append(paths, p)
		}
	}
	return paths
}
