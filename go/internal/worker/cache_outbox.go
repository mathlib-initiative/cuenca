package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"golang.org/x/sys/unix"
)

func beneath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func prepareCacheOutbox(cfg *Config) error {
	if cfg.CacheOutboxDir == "" {
		return nil
	}
	path := cfg.CacheOutboxDir
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || cfg.AttemptID == "" || cfg.Toolchain == "" {
		return fmt.Errorf("cache outbox requires an absolute clean path, build, and pinned toolchain")
	}
	for _, root := range []string{cfg.Workspace, cfg.LakeDir, cfg.ToolchainRoot, cfg.Toolchain} {
		if root != "" && (beneath(root, path) || beneath(path, root)) {
			return fmt.Errorf("cache outbox must be separate from workspace and toolchain roots")
		}
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("cache outbox must be a directory, without a symlink")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	for _, root := range []string{cfg.Workspace, cfg.LakeDir, cfg.ToolchainRoot, cfg.Toolchain} {
		if root == "" {
			continue
		}
		actual, err := filepath.EvalSymlinks(root)
		if err != nil {
			return err
		}
		if beneath(actual, resolved) || beneath(resolved, actual) {
			return fmt.Errorf("cache outbox aliases workspace or toolchain roots")
		}
	}
	cfg.CacheOutboxDir = resolved
	return nil
}

// openCacheSource rejects symlinks in every component below the Lake root.
// O_NONBLOCK prevents a malicious FIFO from blocking before regular-file checks.
func openCacheSource(root, path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !beneath(root, path) || root == path {
		return nil, fmt.Errorf("cache archive lies outside the Lake directory")
	}
	rel, _ := filepath.Rel(root, path)
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > artifactio.MaxSize {
		f.Close()
		return nil, fmt.Errorf("cache archive is not a bounded regular file")
	}
	return f, nil
}

func (s *Server) preserveCachePack(ctx context.Context, m *pb.Manifest, command string, outputs []string) (*cacheoutbox.Receipt, error) {
	if s.cfg.CacheOutboxDir == "" || !strings.HasSuffix(m.JobId, ":ltar") {
		return nil, nil
	}
	if command != filepath.Join(s.WorkerRoots().Toolchain, "leantar") || len(outputs) != 1 || len(m.Outputs) != 1 || !strings.HasSuffix(outputs[0], ".ltar") {
		return nil, fmt.Errorf("cache pack must use pinned leantar and one .ltar output")
	}
	f, err := openCacheSource(s.cfg.LakeDir, outputs[0])
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return spoolCacheArchive(ctx, s.cfg.CacheOutboxDir, cacheoutbox.Receipt{
		Schema: cacheoutbox.ReceiptSchema, AttemptID: s.cfg.AttemptID, JobID: m.JobId, SourceOutput: m.Outputs[0],
	}, f, func() error {
		after, err := f.Stat()
		if err != nil {
			return err
		}
		if st.Size() != after.Size() || !st.ModTime().Equal(after.ModTime()) {
			return fmt.Errorf("cache archive changed during preservation")
		}
		return nil
	})
}

type outboxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r outboxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// spoolCacheArchive commits the content before its receipt. A failed copy has
// no receipt; an interruption after content publication leaves an orphan,
// which the next cleanup of the outbox removes. The receipt must pass
// cacheoutbox.ParseReceipt, the rule of its reader, before the archive is
// linked: an empty archive, for example, is refused. The worker holds the
// outbox lock shared from the link to the commit of the receipt
// (cacheoutbox.LockFile).
func spoolCacheArchive(ctx context.Context, directory string, receipt cacheoutbox.Receipt, source io.Reader, validate func() error) (*cacheoutbox.Receipt, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	tmp := cacheoutbox.TemporaryArchive + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer root.Remove(tmp)
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), artifactio.LimitReader(outboxReader{ctx, source}, artifactio.MaxSize))
	if err != nil {
		return nil, err
	}
	if err := validate(); err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	receipt.SHA256, receipt.Size = hex.EncodeToString(hash.Sum(nil)), n
	receipt.Path = receipt.SHA256 + ".ltar"
	data, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if _, err := cacheoutbox.ParseReceipt(receipt.Name(), data); err != nil {
		return nil, fmt.Errorf("cache archive %s of %d bytes: %w", receipt.SHA256, receipt.Size, err)
	}
	// A cleanup step holds the lock for one scan of the outbox. The job
	// waits for it as a build waits for its store, then preserves nothing.
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	wait, cancel := context.WithTimeout(ctx, buildcontext.StoreLockWait)
	defer cancel()
	lock, err := cacheoutbox.Lock(wait, int(dir.Fd()), false)
	if err != nil {
		return nil, fmt.Errorf("cache outbox lock: %w", err)
	}
	defer lock.Close()
	if err := root.Link(tmp, receipt.Path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if err := verifyOutboxObject(root, receipt); err != nil {
			return nil, err
		}
	}
	if err := syncOutbox(root); err != nil {
		return nil, err
	}
	if err := publishOutboxReceipt(root, receipt.Name(), data); err != nil {
		return nil, err
	}
	return &receipt, nil
}

func syncOutbox(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func verifyOutboxObject(root *os.Root, receipt cacheoutbox.Receipt) error {
	f, err := root.OpenFile(receipt.Path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != receipt.Size {
		return fmt.Errorf("existing outbox object is invalid")
	}
	h := sha256.New()
	if _, err := io.Copy(h, artifactio.LimitReader(f, artifactio.MaxSize)); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != receipt.SHA256 {
		return fmt.Errorf("existing outbox object digest mismatch")
	}
	return nil
}

func publishOutboxReceipt(root *os.Root, name string, data []byte) error {
	tmp := cacheoutbox.TemporaryReceipt + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Link(tmp, name); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		existing, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer existing.Close()
		st, err := existing.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(data)) {
			return fmt.Errorf("existing cache outbox receipt is invalid")
		}
		old, err := io.ReadAll(io.LimitReader(existing, int64(len(data))+1))
		if err != nil {
			return err
		}
		if !bytes.Equal(old, data) {
			return fmt.Errorf("cache outbox receipt conflict")
		}
	}
	return syncOutbox(root)
}
