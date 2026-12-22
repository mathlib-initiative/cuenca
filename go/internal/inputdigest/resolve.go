// Package inputdigest identifies inputs selected by the head for a worker.
package inputdigest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

const resolveConcurrency = 8

// Resolve returns descriptors in the order of paths. Each path must be a
// cache-eligible file under lakeRoot. The descriptor path is relative to
// lakeRoot, regardless of whether the input path was absolute or relative.
//
// Each request reads the current bytes. No timestamp cache crosses processes.
func Resolve(ctx context.Context, lakeRoot string, paths []string) ([]inputcache.Descriptor, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > missing.MaxPaths {
		return nil, fmt.Errorf("too many inputs to resolve: %d", len(paths))
	}
	if !filepath.IsAbs(lakeRoot) || filepath.Clean(lakeRoot) != lakeRoot {
		return nil, errors.New("input digest requires an absolute, clean Lake root")
	}
	root, err := os.OpenRoot(lakeRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	result := make([]inputcache.Descriptor, len(paths))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(resolveConcurrency)
	for i, path := range paths {
		group.Go(func() error {
			relative, err := relativeInput(lakeRoot, path)
			if err != nil {
				return err
			}
			result[i], err = resolveFile(ctx, root, relative)
			if err != nil {
				return fmt.Errorf("identify input %q: %w", relative, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return result, nil
}

func relativeInput(root, path string) (string, error) {
	if filepath.Clean(path) != path {
		return "", fmt.Errorf("invalid input path %q", path)
	}
	relative := path
	if filepath.IsAbs(path) {
		var err error
		relative, err = filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
	}
	if !filepath.IsLocal(relative) || relative == "." || strings.ContainsAny(relative, "\x00\r\n") || !inputcache.Eligible(relative) {
		return "", fmt.Errorf("input path %q is outside Lake's root or ineligible", path)
	}
	return relative, nil
}

// Matches checks existing workspace bytes directly without a metadata memo.
// A miss, including an unreadable path, goes through verified installation.
func Matches(ctx context.Context, root *os.Root, d inputcache.Descriptor) bool {
	if root == nil || d.Validate() != nil || !filepath.IsLocal(d.Path) {
		return false
	}
	got, err := resolveFile(ctx, root, d.Path)
	return err == nil && got == d
}

func resolveFile(ctx context.Context, root *os.Root, path string) (inputcache.Descriptor, error) {
	if err := ctx.Err(); err != nil {
		return inputcache.Descriptor{}, err
	}

	file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return inputcache.Descriptor{}, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return inputcache.Descriptor{}, err
	}
	if !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > artifactio.MaxSize {
		return inputcache.Descriptor{}, errors.New("input is not a bounded regular file")
	}
	descriptor := inputcache.Descriptor{Path: path, Size: before.Size()}
	hash := sha256.New()
	n, err := io.Copy(hash, artifactio.LimitReader(contextReader{ctx, file}, artifactio.MaxSize))
	if err != nil {
		return inputcache.Descriptor{}, err
	}
	if n != before.Size() {
		return inputcache.Descriptor{}, errors.New("input size changed while hashing")
	}
	descriptor.SHA256 = hex.EncodeToString(hash.Sum(nil))
	after, err := file.Stat()
	if err != nil {
		return inputcache.Descriptor{}, err
	}
	current, err := root.Stat(path)
	if err != nil {
		return inputcache.Descriptor{}, err
	}
	if !sameVersion(before, after) || !sameVersion(after, current) {
		return inputcache.Descriptor{}, errors.New("input changed while resolving its digest")
	}
	return descriptor, nil
}

// These checks can catch a concurrent replacement during a read. They
// never authorize reuse. The caller owns immutability once inputs are ready.
func sameVersion(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
