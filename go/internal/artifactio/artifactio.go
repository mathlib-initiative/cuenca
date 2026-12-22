// Package artifactio publishes transferred files only after a complete read.
package artifactio

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// MaxSize bounds the decoded size of one transferred artifact.
const MaxSize int64 = 1 << 30

var ErrTooLarge = errors.New("artifact exceeds size limit")

// LimitReader reports ErrTooLarge instead of EOF when the input exceeds max.
// Apply it after decompression so a compressed stream cannot bypass the limit.
func LimitReader(r io.Reader, max int64) io.Reader {
	return &limitedReader{r: r, remaining: max}
}

type limitedReader struct {
	r         io.Reader
	remaining int64
}

func (r *limitedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining <= 0 {
		var probe [1]byte
		n, err := r.r.Read(probe[:])
		if n > 0 {
			return 0, ErrTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.r.Read(p)
	r.remaining -= int64(n)
	return n, err
}

// TempPrefix begins the name of WriteFile's temporary sibling. A writer that
// dies before its rename can leave one behind; such a file is not an output.
const TempPrefix = ".artifact-"

// WriteFile streams to a unique sibling and renames it after read and close
// succeed. A failed transfer leaves the previous destination intact.
func WriteFile(dst string, body io.Reader) (int64, error) {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(dir, TempPrefix+"*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	n, copyErr := io.Copy(f, body)
	if copyErr == nil {
		copyErr = f.Chmod(0o644)
	}
	closeErr := f.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return 0, err
	}
	return n, nil
}

// Compressed bodies have no decoded Content-Length. Require the declared
// raw size before atomic installation, even on the digest-free path.
const RawSizeHeader = "X-Cuenca-Raw-Size"
const AcceptedHeader = "X-Cuenca-Accepted"

func ExactReader(body io.Reader, raw string) (io.Reader, error) {
	size, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || size < 0 || size > MaxSize {
		return nil, errors.New("invalid decoded artifact size")
	}
	return &exactReader{body: LimitReader(body, size), left: size}, nil
}

type exactReader struct {
	body io.Reader
	left int64
}

func (r *exactReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.left -= int64(n)
	if err == io.EOF && r.left != 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// OpenRegular permits relative links within the pinned Lake root. Root
// confines link resolution during concurrent renames. Absolute links are
// rejected even when they point inside the root. O_NONBLOCK prevents a FIFO
// from blocking before the regular-file check. This protects GET path traversal
// only, not access to data copied or linked into the root by an unsandboxed job.
// Upload and execution paths have separate filesystem policies.
func OpenRegular(root *os.Root, rel string) (*os.File, int64, error) {
	if root == nil {
		return nil, 0, errors.New("artifact root unavailable")
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > MaxSize {
		f.Close()
		return nil, 0, errors.New("artifact is not a bounded regular file")
	}
	return f, st.Size(), nil
}
