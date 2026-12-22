package buildrun

import (
	"archive/tar"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

func cleanEnvironment(base []string) []string {
	var env []string
	// No capability of another build passes through the build's process.
	for _, kv := range execution.WithoutSecrets(base) {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "LAKE_DIST_") && !strings.HasPrefix(key, "LAKE_STUB_") && key != "LAKE_WRAPPED_EXEC" {
			env = append(env, kv)
		}
	}
	return env
}

func archiveArtifacts(ctx context.Context, root, destination string) (err error) {
	f, err := os.OpenFile(destination+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	tw := tar.NewWriter(f)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || entry.Name() == ".lake-cuenca-attempt" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close()
		_, err = io.Copy(tw, contextReader{ctx, source})
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), destination)
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// producedPaths reads the produced log: the outputs that the build's jobs
// wrote on the head (internal/stub/produced.go).
func producedPaths(producedLog string) (map[string]struct{}, error) {
	named := map[string]struct{}{}
	data, err := os.ReadFile(producedLog)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if line != "" {
			named[line] = struct{}{}
		}
	}
	return named, nil
}

// outsideBuilds lists the produced log's paths that lie in none of the build
// directories that the preparation declared.
func outsideBuilds(builds []string, producedLog string) ([]string, error) {
	named, err := producedPaths(producedLog)
	if err != nil {
		return nil, err
	}
	var outside []string
next:
	for path := range named {
		for _, build := range builds {
			if strings.HasPrefix(path, build+string(filepath.Separator)) {
				continue next
			}
		}
		outside = append(outside, path)
	}
	sort.Strings(outside)
	return outside, nil
}

// unrecordedOutputs lists the files under the declared build directories
// that were created or changed since epoch and that the produced log does not
// name. Lake's own records (traces, hashes, setup files) are not compile
// inputs of another job and are left out.
func unrecordedOutputs(builds []string, producedLog string, epoch time.Time) ([]string, error) {
	named, err := producedPaths(producedLog)
	if err != nil {
		return nil, err
	}
	var stray []string
	for _, build := range builds {
		if _, e := os.Lstat(build); os.IsNotExist(e) {
			continue
		}
		if e := strayIn(build, named, epoch, &stray); e != nil {
			return nil, e
		}
	}
	sort.Strings(stray)
	return stray, nil
}

func strayIn(build string, named map[string]struct{}, epoch time.Time, stray *[]string) error {
	return filepath.WalkDir(build, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() || strings.HasPrefix(d.Name(), artifactio.TempPrefix) || strings.HasPrefix(d.Name(), ".tmp") {
			return nil
		}
		for _, suffix := range []string{".trace", ".trace.nobuild", ".hash", ".setup.json", ".irsetup.json"} {
			if strings.HasSuffix(path, suffix) {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		// Use the change time, because an unpacked archive keeps the old
		// modification times of its members.
		if prep.ChangeTime(info).Before(epoch) {
			return nil
		}
		if _, ok := named[path]; !ok {
			*stray = append(*stray, path)
		}
		return nil
	})
}
