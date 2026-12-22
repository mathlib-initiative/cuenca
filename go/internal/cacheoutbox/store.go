package cacheoutbox

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"

	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// Operations of the head store, for the same caller (the role cache). The cache
// service describes and uploads accepted artifacts from the head's shared
// native artifact store, so no service copies the store. During a running
// attempt it reads the attempt's pack hints and describes hinted archives.
const (
	Describe = "describe"
	Hints    = "hints"
)

const (
	// DescribeLimit bounds the names of one describe request; DescribeBytes
	// bounds the bytes hashed by one call. Names beyond it are left out of the
	// answer, and the caller asks again.
	DescribeLimit = 256
	DescribeBytes = 4 << 30
	// hintRead bounds the pack log bytes and hintLimit the hints of one call.
	hintRead  = 1 << 20
	hintLimit = 256
	hintLine  = 160
)

var (
	// storeName is a name in Lake's artifact directory
	// (buildcontext.artifactName): the content hash and an optional extension.
	storeName = regexp.MustCompile(`^[0-9a-f]{16}(\.[A-Za-z0-9_.-]{1,32})?$`)
	packHint  = regexp.MustCompile(`^\{"h":"([a-f0-9]{16})","n":([1-9][0-9]{0,9})(?:,"d":"([a-f0-9]{16})","s":"([a-f0-9]{64})")?\}$`)
)

// AttemptFiles gives the early-upload sources of a running attempt on this
// host: its pack log and the overlay upper directory of its head Lake. An
// attempt that is not running or not known gives an error.
type AttemptFiles interface {
	EarlyFiles(attempt string) (packLog, upper string, err error)
}

// Store serves the shared native artifact store DIR/artifacts of the
// outbox's environment.
type Store struct {
	outbox   *Outbox
	dir      string
	attempts AttemptFiles
}

// NewStore binds the store directory (an absolute clean path) to the outbox's
// upload policy. attempts may be nil; hints and attempt descriptions then fail.
func NewStore(outbox *Outbox, dir string, attempts AttemptFiles) (*Store, error) {
	if outbox == nil {
		return nil, fmt.Errorf("the head store needs the host upload policy")
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, fmt.Errorf("the native artifact store must be an absolute clean path")
	}
	return &Store{outbox: outbox, dir: dir, attempts: attempts}, nil
}

// Descriptor is the exact size and digests of one artifact's bytes.
type Descriptor struct {
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	MD5Base64 string `json:"md5_base64"`
}

// Hint is one line of a pack log: Lake's hash, the archive size, the optional
// input hash of the pack's traces and SHA-256 of the archive
// (stub/packlog.go), and the pack log offset after the line.
type Hint struct {
	Hash   string `json:"h"`
	Bytes  int64  `json:"n"`
	Input  string `json:"d,omitempty"`
	SHA256 string `json:"s,omitempty"`
	Next   int64  `json:"next"`
}

// HintAnswer is the answer of one hints call for one attempt.
type HintAnswer struct {
	// A nil generation means the attempt's frozen profile was unavailable.
	CatalogGeneration *string `json:"catalog_generation,omitempty"`
	Offset            int64   `json:"offset"`
	Size              int64   `json:"size"`
	Hints             []Hint  `json:"hints"`
}

// Handle performs one store operation with the outbox request envelope.
func (s *Store) Handle(ctx context.Context, operation string, body []byte) ([]byte, error) {
	if len(body) > RequestLimit {
		return nil, ErrInvalidRequest
	}
	var r request
	if decodeExact(body, &r, []string{"operation", "cache_key", "items"}) != nil ||
		r.Operation != operation || r.CacheKey != s.outbox.config.CacheKey || r.Items == nil {
		return nil, ErrInvalidRequest
	}
	var answer any
	var err error
	switch operation {
	case Describe:
		answer, err = s.describe(ctx, r.Items)
	case Upload:
		answer, err = s.upload(ctx, r.Items)
	case Hints:
		answer, err = s.hints(r.Items)
	default:
		return nil, ErrInvalidRequest
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(answer)
	if err != nil || len(data) > RequestLimit {
		return nil, fmt.Errorf("store answer exceeds bound")
	}
	return data, nil
}

type describeItem struct {
	Attempt string `json:"attempt,omitempty"`
}

func (s *Store) openArtifacts() (int, error) {
	root, err := openPath(s.dir)
	if err != nil {
		return -1, fmt.Errorf("native artifact store unavailable")
	}
	defer unix.Close(root)
	fd, err := unix.Openat(root, "artifacts", directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	return fd, nil
}

// describe hashes each named artifact of the store. With an attempt, a name
// that the store lacks is read from that running attempt's overlay upper,
// and only bytes whose Lake hash equals the name are described. A missing
// name is null. Links and special files are refused.
func (s *Store) describe(ctx context.Context, items map[string]json.RawMessage) (map[string]*Descriptor, error) {
	if len(items) == 0 || len(items) > DescribeLimit {
		return nil, invalid("describe needs 1-256 items")
	}
	wanted := map[string]string{}
	for name, raw := range items {
		var item describeItem
		if !storeName.MatchString(name) || decodeExact(raw, &item, nil, "attempt") != nil ||
			(item.Attempt != "" && !attemptName.MatchString(item.Attempt)) {
			return nil, invalid("invalid describe item")
		}
		wanted[name] = item.Attempt
	}
	artifacts, err := s.openArtifacts()
	if errors.Is(err, unix.ENOENT) {
		artifacts = -1
	} else if err != nil {
		return nil, fmt.Errorf("native artifact store unavailable")
	}
	if artifacts >= 0 {
		defer unix.Close(artifacts)
	}
	uppers := map[string]int{}
	defer func() {
		for _, fd := range uppers {
			if fd >= 0 {
				unix.Close(fd)
			}
		}
	}()
	answer := map[string]*Descriptor{}
	var total int64
	for name, attempt := range wanted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := artifacts
		verify := false
		var st unix.Stat_t
		if dir < 0 || unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			dir = -1
			if attempt != "" {
				if _, ok := uppers[attempt]; !ok {
					uppers[attempt] = s.openUpper(attempt)
				}
				dir, verify = uppers[attempt], true
			}
		}
		if dir < 0 {
			answer[name] = nil
			continue
		}
		if total >= DescribeBytes {
			// Left out: the caller asks again for the rest.
			continue
		}
		d, err := describeFile(ctx, dir, name, verify)
		if err != nil {
			return nil, err
		}
		if d != nil {
			total += d.Bytes
		}
		answer[name] = d
	}
	return answer, nil
}

func (s *Store) openUpper(attempt string) int {
	if s.attempts == nil {
		return -1
	}
	_, upper, err := s.attempts.EarlyFiles(attempt)
	if err != nil {
		return -1
	}
	fd, err := openPath(upper)
	if err != nil {
		return -1
	}
	return fd
}

// describeFile hashes one regular file. A missing file or, with verify, bytes
// whose Lake hash differs from the name give nil.
func describeFile(ctx context.Context, dir int, name string, verify bool) (*Descriptor, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || (verify && err != nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("native artifact unavailable")
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxArtifactBytes {
		if verify {
			return nil, nil
		}
		return nil, fmt.Errorf("native artifact is not a bounded regular file")
	}
	sha, sum := sha256.New(), md5.New()
	reader := io.TeeReader(contextReader{ctx, io.LimitReader(f, info.Size()+1)}, io.MultiWriter(sha, sum))
	if verify {
		h, err := lakehash.Reader(reader, info.Size())
		if err != nil || lakehash.Hex(h) != name[:16] {
			return nil, nil
		}
	} else if n, err := io.Copy(io.Discard, reader); err != nil || n != info.Size() {
		return nil, fmt.Errorf("native artifact changed while it was read")
	}
	return &Descriptor{Bytes: info.Size(), SHA256: hex.EncodeToString(sha.Sum(nil)), MD5Base64: base64.StdEncoding.EncodeToString(sum.Sum(nil))}, nil
}

// upload sends granted artifacts of the store: the same frozen-copy checks and
// transport as an outbox upload, with the artifact name as the file name.
func (s *Store) upload(ctx context.Context, items map[string]json.RawMessage) (map[string]Acknowledgment, error) {
	if len(items) == 0 || len(items) > UploadLimit {
		return nil, invalid("upload needs 1-128 items")
	}
	grants := make(map[string]Grant, len(items))
	var total int64
	for name, raw := range items {
		if !storeName.MatchString(name) {
			return nil, invalid("invalid store artifact name")
		}
		g, err := s.outbox.checkGrant(name, name[:16], raw)
		if err != nil {
			return nil, err
		}
		grants[name] = g
		if total += g.Artifact.Bytes; total > UploadBytes {
			return nil, invalid("upload bytes exceed bound")
		}
	}
	dir, err := s.openArtifacts()
	if err != nil {
		return nil, fmt.Errorf("native artifact store unavailable")
	}
	defer unix.Close(dir)
	return s.outbox.uploadGrants(ctx, dir, grants, func(name string, _ Grant) string { return name })
}

// hints reads a bounded window of one running attempt's pack log after the
// caller's offset. Malformed lines are skipped; an unfinished last line is
// left for the next call.
func (s *Store) hints(items map[string]json.RawMessage) (map[string]HintAnswer, error) {
	if len(items) != 1 {
		return nil, invalid("hints need one attempt")
	}
	var attempt string
	var item struct {
		Offset int64 `json:"offset"`
	}
	for name, raw := range items {
		attempt = name
		if decodeExact(raw, &item, []string{"offset"}) != nil {
			return nil, invalid("invalid hint request")
		}
	}
	if !attemptName.MatchString(attempt) || item.Offset < 0 {
		return nil, invalid("invalid hint request")
	}
	if s.attempts == nil {
		return nil, fmt.Errorf("no attempt store")
	}
	packLog, _, err := s.attempts.EarlyFiles(attempt)
	if err != nil {
		return nil, fmt.Errorf("attempt is not running here")
	}
	answer := HintAnswer{Offset: item.Offset, Hints: []Hint{}}
	fd, err := unix.Open(packLog, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return map[string]HintAnswer{attempt: answer}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pack log unavailable")
	}
	f := os.NewFile(uintptr(fd), "pack log")
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("pack log is not a regular file")
	}
	answer.Size = info.Size()
	if item.Offset >= info.Size() {
		return map[string]HintAnswer{attempt: answer}, nil
	}
	// Only the profile frozen beside the pack log can identify the
	// catalog that this attempt used. The current host profile can change.
	var profile struct {
		Key        string `json:"cache_key"`
		Generation string `json:"catalog_generation"`
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(packLog), "lake-cache-profile.json")); err == nil &&
		json.Unmarshal(b, &profile) == nil && profile.Key == s.CacheKey() {
		answer.CatalogGeneration = &profile.Generation
	}
	data := make([]byte, min(int64(hintRead), info.Size()-item.Offset))
	n, err := f.ReadAt(data, item.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("pack log unavailable")
	}
	data = data[:n]
	start := 0
	for len(answer.Hints) < hintLimit {
		end := -1
		for i := start; i < len(data); i++ {
			if data[i] == '\n' {
				end = i
				break
			}
		}
		if end < 0 {
			if start == 0 && len(data) == hintRead {
				// A window without a line break is no hint.
				answer.Offset += int64(len(data))
			}
			break
		}
		line := data[start:end]
		start = end + 1
		answer.Offset = item.Offset + int64(start)
		if len(line) == 0 || len(line) > hintLine {
			continue
		}
		match := packHint.FindSubmatch(line)
		if match == nil {
			continue
		}
		size, err := strconv.ParseInt(string(match[2]), 10, 64)
		if err != nil || size <= 0 || size > MaxArtifactBytes {
			continue
		}
		answer.Hints = append(answer.Hints, Hint{Hash: string(match[1]), Bytes: size, Input: string(match[3]), SHA256: string(match[4]), Next: answer.Offset})
	}
	return map[string]HintAnswer{attempt: answer}, nil
}

// uploadGrants uploads checked grants from files of dir, at most
// UploadConcurrency at a time; file names the file of each grant.
func (o *Outbox) uploadGrants(ctx context.Context, dir int, grants map[string]Grant, file func(string, Grant) string) (map[string]Acknowledgment, error) {
	scratch, err := o.openScratch()
	if err != nil {
		return nil, fmt.Errorf("upload scratch unavailable")
	}
	defer unix.Close(scratch)
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(UploadConcurrency)
	var mu sync.Mutex
	answer := make(map[string]Acknowledgment, len(grants))
	for name, g := range grants {
		group.Go(func() error {
			ack, err := o.uploadOne(gctx, dir, file(name, g), scratch, g)
			if err != nil {
				return err
			}
			mu.Lock()
			answer[name] = ack
			mu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return answer, nil
}

func (s *Store) CacheKey() string { return s.outbox.CacheKey() }
