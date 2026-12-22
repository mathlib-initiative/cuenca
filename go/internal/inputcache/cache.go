// Package inputcache stores verified inputs shared by workspaces on one worker.
package inputcache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"golang.org/x/sys/unix"
)

// Descriptor binds an input path to the digest and size of its raw bytes.
type Descriptor struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Eligible recognizes compiler inputs whose raw bytes can be copied as-is.
func Eligible(path string) bool {
	for _, suffix := range []string{".olean", ".olean.private", ".olean.server", ".ilean", ".ir", ".irsig", ".ir.sig", ".c", ".bc"} {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

func validDigest(value string) bool {
	if len(value) != 2*sha256.Size {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Validate checks that the descriptor can name a cacheable input.
func (d Descriptor) Validate() error {
	if !Eligible(d.Path) || !validDigest(d.SHA256) || d.Size < 0 || d.Size > artifactio.MaxSize {
		return fmt.Errorf("invalid input cache descriptor")
	}
	return nil
}

// Limits bounds cached inputs. MinFreeBytes is a free-space floor before
// optional writes. The host applies its own admission limits independently.
type Limits struct {
	MaxBytes     int64
	MaxEntries   int
	MinFreeBytes uint64
}

// Store has no process-local inventory. Cooperating processes use the same
// cache and limits. A nil Store disables caching and still verifies Receive.
type Store struct {
	root   string
	limits Limits
	shards int
}

// Restore verifies a cached input and installs a private copy at dst. A
// missing, unavailable, or corrupt cache object is a miss.
func (s *Store) Restore(ctx context.Context, descriptor Descriptor, dst string) (bool, error) {
	return s.restore(ctx, descriptor, nil, dst)
}

// RestoreIn confines staging and publication of a cached input to root.
func (s *Store) RestoreIn(ctx context.Context, descriptor Descriptor, root *os.Root, rel string) (bool, error) {
	if err := validateTarget(root, rel); err != nil {
		return false, err
	}
	return s.restore(ctx, descriptor, root, rel)
}

func (s *Store) restore(ctx context.Context, descriptor Descriptor, root *os.Root, dst string) (bool, error) {
	if err := descriptor.Validate(); err != nil {
		return false, err
	}
	if s == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	path, _ := s.location(descriptor.SHA256)
	source, err := openBlob(filepath.Join(path, descriptor.SHA256))
	if err != nil {
		return false, nil
	}
	defer source.Close()
	if st, err := source.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != descriptor.Size {
		return false, nil
	}
	staged, err := stageDestination(root, dst)
	if err != nil {
		return false, err
	}
	defer staged.cleanup()
	if err = copyBlob(ctx, staged.file, source, descriptor); err != nil {
		return false, ctx.Err()
	}
	if err := staged.install(ctx, dst); err != nil {
		return false, err
	}
	return true, nil
}

// Receive streams a decoded input into a private staging file. It verifies
// the size and digest before it replaces dst. Optional cache writes cannot
// prevent installation of verified bytes.
func (s *Store) Receive(ctx context.Context, descriptor Descriptor, dst string, body io.Reader) (int64, bool, error) {
	return s.receive(ctx, descriptor, nil, dst, body)
}

// ReceiveIn confines staging and publication of a verified input to root.
func (s *Store) ReceiveIn(ctx context.Context, descriptor Descriptor, root *os.Root, rel string, body io.Reader) (int64, bool, error) {
	if err := validateTarget(root, rel); err != nil {
		return 0, false, err
	}
	return s.receive(ctx, descriptor, root, rel, body)
}

func (s *Store) receive(ctx context.Context, descriptor Descriptor, root *os.Root, dst string, body io.Reader) (int64, bool, error) {
	if err := descriptor.Validate(); err != nil {
		return 0, false, err
	}
	staged, err := stageDestination(root, dst)
	if err != nil {
		return 0, false, err
	}
	defer staged.cleanup()
	n, err := verify(ctx, staged.file, body, descriptor)
	if err != nil {
		return n, false, err
	}
	stored := s != nil && s.remember(ctx, descriptor, staged.file)
	return n, stored, staged.install(ctx, dst)
}

// InstallIn stages a trusted transfer under the pinned worker root. No
// persistent store entry can be created without a content identity.
func InstallIn(ctx context.Context, root *os.Root, rel string, body io.Reader) (int64, error) {
	return WriteIn(ctx, root, rel, func(w io.Writer) error {
		_, err := io.Copy(w, contextReader{ctx, body})
		return err
	})
}

// WriteIn stages what write produces under the pinned worker root and then
// replaces rel with it. No link leads the staging or the publication out of
// root. A failed write keeps an existing rel.
func WriteIn(ctx context.Context, root *os.Root, rel string, write func(io.Writer) error) (int64, error) {
	if err := validateTarget(root, rel); err != nil {
		return 0, err
	}
	staged, err := stageDestination(root, rel)
	if err != nil {
		return 0, err
	}
	defer staged.cleanup()
	if err := write(staged.file); err != nil {
		return 0, err
	}
	info, err := staged.file.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), staged.install(ctx, rel)
}

func validateTarget(root *os.Root, rel string) error {
	if root == nil || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || rel == "." {
		return fmt.Errorf("input destination requires a root and a clean relative path")
	}
	return nil
}

type stagedInput struct {
	file *os.File
	root *os.Root
	name string
}

func stageDestination(root *os.Root, dst string) (stagedInput, error) {
	dir := filepath.Dir(dst)
	if root != nil {
		if err := root.MkdirAll(dir, 0700); err != nil {
			return stagedInput{}, err
		}
		name := filepath.Join(dir, ".input-"+rand.Text())
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		return stagedInput{file, root, name}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return stagedInput{}, err
	}
	file, err := os.CreateTemp(dir, ".input-*")
	if err != nil {
		return stagedInput{}, err
	}
	return stagedInput{file: file, name: file.Name()}, nil
}

func (staged stagedInput) cleanup() {
	staged.file.Close()
	if staged.root != nil {
		staged.root.Remove(staged.name)
		return
	}
	os.Remove(staged.name)
}

func (staged stagedInput) install(ctx context.Context, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := staged.file.Close(); err != nil {
		return err
	}
	if staged.root != nil {
		return staged.root.Rename(staged.name, dst)
	}
	return os.Rename(staged.name, dst)
}

func openBlob(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(p)
}

var errInvalidBytes = errors.New("input bytes do not match the declared size and digest")

func verify(ctx context.Context, out io.Writer, in io.Reader, descriptor Descriptor) (int64, error) {
	hash := sha256.New()
	source := contextReader{ctx, in}
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(source, descriptor.Size))
	if err != nil {
		return n, err
	}
	if n != descriptor.Size || hex.EncodeToString(hash.Sum(nil)) != descriptor.SHA256 {
		return n, errInvalidBytes
	}
	var extra [1]byte
	if count, err := io.ReadFull(source, extra[:]); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errInvalidBytes
		}
		return n + int64(count), err
	}
	return n, ctx.Err()
}

// copyBlob installs an independent copy. Verify the private copy itself, so
// a concurrent change to the source cannot publish unverified workspace data.
func copyBlob(ctx context.Context, out, in *os.File, d Descriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reflink(out, in) {
		_, err := verify(ctx, io.Discard, out, d)
		return err
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err := verify(ctx, out, in, d)
	return err
}
