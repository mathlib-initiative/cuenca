package cacheservice

import (
	"bytes"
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
	"syscall"
)

// The ledger of one project scope records the objects that this service
// verified in the bucket: key artifacts/<scope>/<hash>.art -> SHA-256 and
// size. Its first line binds it to one endpoint, bucket and scope; a ledger
// of another destination is refused, never reused. Each later line is one
// object. Appends are batched: one write and one fsync per upload group. A
// crash can leave a torn last line, which opening removes. A known key with
// other bytes is a conflict that stops publication.
const (
	ledgerVersion = 1
	// MaxLedgerEntries and maxLedgerBytes bound one ledger.
	MaxLedgerEntries = 2_000_000
	maxLedgerBytes   = 256 << 20
	maxLedgerLine    = 4096
)

var (
	lakeHashPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)
	shaPattern      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// ErrLedgerConflict: a key is recorded with other bytes.
	ErrLedgerConflict = errors.New("an accepted object key has other bytes")
)

// LedgerHeader binds a ledger to its destination.
type LedgerHeader struct {
	Version  int    `json:"version"`
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	Scope    string `json:"scope"`
}

// Entry is one verified object: its Lake hash, SHA-256 and size.
type Entry struct {
	Hash   string `json:"h"`
	SHA256 string `json:"s"`
	Bytes  int64  `json:"n"`
}

func (e Entry) valid() bool {
	return lakeHashPattern.MatchString(e.Hash) && shaPattern.MatchString(e.SHA256) && e.Bytes > 0 && e.Bytes <= maxArtifactBytes
}

type compact struct {
	sha   [32]byte
	bytes int64
}

// Ledger is one project's ledger, safe for concurrent readers and one writer.
type Ledger struct {
	mu      sync.RWMutex
	path    string
	header  LedgerHeader
	file    *os.File
	size    int64
	entries map[uint64]compact
}

func parseHash(h string) uint64 {
	n, _ := strconv.ParseUint(h, 16, 64)
	return n
}

// OpenLedger opens or creates the ledger at path for header. A ledger of
// another destination is an error.
func OpenLedger(path string, header LedgerHeader) (*Ledger, error) {
	header.Version = ledgerVersion
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	l := &Ledger{path: path, header: header, file: f, entries: map[uint64]compact{}}
	if err := l.load(); err != nil {
		f.Close()
		return nil, err
	}
	return l, nil
}

func encodeLine(v any) []byte {
	data, _ := json.Marshal(v)
	return append(data, '\n')
}

func (l *Ledger) load() error {
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxLedgerBytes {
		return fmt.Errorf("ledger %s is not a bounded regular file", l.path)
	}
	data, err := io.ReadAll(io.LimitReader(l.file, maxLedgerBytes+1))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		// A new ledger: its header is durable before the first entry.
		if _, err := l.file.Write(encodeLine(l.header)); err != nil {
			return err
		}
		if err := l.file.Sync(); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(l.path)); err != nil {
			return err
		}
		l.size = int64(len(encodeLine(l.header)))
		return nil
	}
	// Only the last line can be torn: everything after the last newline
	// is an interrupted append.
	end := bytes.LastIndexByte(data, '\n') + 1
	lines := bytes.Split(data[:end], []byte("\n"))
	if end == 0 || len(lines) < 2 {
		return fmt.Errorf("ledger %s has no header", l.path)
	}
	var header LedgerHeader
	if err := strictJSON(lines[0], &header); err != nil || header != l.header {
		return fmt.Errorf("ledger %s belongs to another endpoint, bucket or scope", l.path)
	}
	for i, line := range lines[1 : len(lines)-1] {
		var e Entry
		if len(line) > maxLedgerLine || strictJSON(line, &e) != nil || !e.valid() {
			return fmt.Errorf("ledger %s line %d is damaged", l.path, i+2)
		}
		if err := l.add(e); err != nil {
			return err
		}
	}
	if end < len(data) {
		if err := l.file.Truncate(int64(end)); err != nil {
			return err
		}
		if err := l.file.Sync(); err != nil {
			return err
		}
	}
	l.size = int64(end)
	_, err = l.file.Seek(l.size, io.SeekStart)
	return err
}

// add records one entry in memory; a repeated identical entry is harmless.
func (l *Ledger) add(e Entry) error {
	key := parseHash(e.Hash)
	var sum [32]byte
	_, _ = hex.Decode(sum[:], []byte(e.SHA256))
	if prior, ok := l.entries[key]; ok {
		if prior.sha != sum || prior.bytes != e.Bytes {
			return fmt.Errorf("%w: %s", ErrLedgerConflict, e.Hash)
		}
		return nil
	}
	if len(l.entries) >= MaxLedgerEntries {
		return fmt.Errorf("ledger %s reached %d objects", l.path, MaxLedgerEntries)
	}
	l.entries[key] = compact{sha: sum, bytes: e.Bytes}
	return nil
}

// Header is the ledger's destination.
func (l *Ledger) Header() LedgerHeader { return l.header }

// Lookup returns the recorded object of a Lake hash.
func (l *Ledger) Lookup(hash string) (Entry, bool) {
	if !lakeHashPattern.MatchString(hash) {
		return Entry{}, false
	}
	c, ok := l.lookup(parseHash(hash))
	if !ok {
		return Entry{}, false
	}
	return c.entry(hash), true
}

func (c compact) entry(hash string) Entry {
	return Entry{Hash: hash, SHA256: hex.EncodeToString(c.sha[:]), Bytes: c.bytes}
}

// Repository lookups can check membership without formatting the digest.
func (l *Ledger) lookup(key uint64) (compact, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c, ok := l.entries[key]
	return c, ok
}

// Len is the number of recorded objects.
func (l *Ledger) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.entries)
}

// Bytes is the size of the ledger file.
func (l *Ledger) Bytes() int64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.size
}

// Record appends the new entries with one write and one fsync. Known
// identical entries are skipped; a conflict records nothing.
func (l *Ledger) Record(entries []Entry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var buf bytes.Buffer
	fresh := map[uint64]Entry{}
	for _, e := range entries {
		if !e.valid() {
			return fmt.Errorf("invalid ledger entry")
		}
		key := parseHash(e.Hash)
		var sum [32]byte
		_, _ = hex.Decode(sum[:], []byte(e.SHA256))
		if prior, ok := l.entries[key]; ok {
			if prior.sha != sum || prior.bytes != e.Bytes {
				return fmt.Errorf("%w: %s", ErrLedgerConflict, e.Hash)
			}
			continue
		}
		if prior, ok := fresh[key]; ok {
			if prior != e {
				return fmt.Errorf("%w: %s", ErrLedgerConflict, e.Hash)
			}
			continue
		}
		fresh[key] = e
		buf.Write(encodeLine(e))
	}
	if len(fresh) == 0 {
		return nil
	}
	if len(l.entries)+len(fresh) > MaxLedgerEntries || l.size+int64(buf.Len()) > maxLedgerBytes {
		return fmt.Errorf("ledger %s is full; an operator compacts or replaces it", l.path)
	}
	if _, err := l.file.WriteAt(buf.Bytes(), l.size); err != nil {
		// A partial write is a torn tail that the next open removes.
		return fmt.Errorf("ledger append failed: %w", err)
	}
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("ledger sync failed: %w", err)
	}
	l.size += int64(buf.Len())
	for _, e := range fresh {
		_ = l.add(e)
	}
	return nil
}

// Close closes the ledger file.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}

// strictJSON decodes one object with no unknown field and nothing after it.
func strictJSON(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing data")
	}
	return nil
}

// writeAtomic replaces path with data: a private temporary file in the same
// directory, fsynced, renamed, and the directory fsynced.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
