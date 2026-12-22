package stub

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/protobuf/proto"
)

// headWorkerSetupCopy keeps Lake's compact seed immutable when a job runs on
// the head worker, which shares the head filesystem. Deferred leanir reuses that
// seed after elaboration. Only the private execution copy is expanded, and it is
// removed on every exit.
func (j *job) headWorkerSetupCopy() (func(), error) {
	if !j.m.FillSetup {
		return func() {}, nil
	}
	original, originalFiles := j.m, j.setupFiles
	copyManifest := proto.Clone(original).(*pb.Manifest)
	var copies []string
	cleanup := func() {
		j.m, j.setupFiles = original, originalFiles
		for _, path := range copies {
			_ = os.Remove(path)
		}
	}
	for _, path := range originalFiles {
		in, err := os.Open(path)
		if err != nil {
			cleanup()
			return nil, err
		}
		out, err := os.CreateTemp(filepath.Dir(path), ".dist-exec-*.setup.json")
		if err != nil {
			in.Close()
			cleanup()
			return nil, err
		}
		copies = append(copies, out.Name())
		_, copyErr := io.Copy(out, in)
		in.Close()
		closeErr := out.Close()
		if copyErr != nil || closeErr != nil {
			cleanup()
			return nil, fmt.Errorf("copy setup: %v; close: %v", copyErr, closeErr)
		}
		for i, input := range copyManifest.Inputs {
			if input == path {
				copyManifest.Inputs[i] = out.Name()
			}
		}
		for i, arg := range copyManifest.Args {
			if arg == path {
				copyManifest.Args[i] = out.Name()
			} else if strings.HasPrefix(arg, "--setup=") && strings.TrimPrefix(arg, "--setup=") == path {
				copyManifest.Args[i] = "--setup=" + out.Name()
			}
		}
	}
	j.m, j.setupFiles = copyManifest, copies
	return cleanup, nil
}
