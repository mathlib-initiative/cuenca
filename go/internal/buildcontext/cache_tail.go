package buildcontext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// The private generation holds the sealed public prefix plus the private tail
// maps of one profile route. It also keeps verified copies of those tail maps,
// so a later request can import only the entries that its own tail adds or
// changes. Stock lake cache add writes one file per input hash and overwrites
// it, so a delta on top of the old generation gives the same outputs tree as
// a full import, provided that no input hash leaves the tail. Any removal, and
// any map line whose meaning to Lake is not certain, falls back to the full
// import.
const (
	privateIndexName  = "private-index"
	privateIndexStage = ".private-index-stage"
	privateTailFile   = "tail.json"
	privateMapsDir    = "maps"
	privateDeltaFile  = "tail-delta.jsonl"

	tailHit   = "tail-hit"
	tailDelta = "tail-delta"
)

type privateTail struct {
	key     string
	digests []string // tail map digests, in import order
	maps    []string // frozen tail map paths, in import order
	// mode is tailHit, tailDelta, or empty for the ordinary path.
	mode string
	// delta is the map that holds the new or changed entries for tailDelta.
	delta   string
	entries int
	// reason explains why an existing private generation was not used.
	reason string
}

type privateTailRecord struct {
	Version int      `json:"version"`
	SHA256  []string `json:"sha256"`
}

// privateIndexKey adds the private route to the public key. The public key
// already covers the toolchain, environment, system configuration, root TOML,
// and the ordered public maps with their routes.
func privateIndexKey(public string, p *CacheProfile) string {
	data, err := json.Marshal(struct {
		Version                int
		Public, Service, Scope string
	}{1, public, p.Service, p.Scope})
	if err != nil {
		return ""
	}
	return digestBytes(data)
}

// preparePrivateTail decides whether the private generation can replace the
// public prefix and the tail import. It never changes the shared cache.
func preparePrivateTail(p *CacheProfile, public string, prefix int, maps []string, dir string) privateTail {
	t := privateTail{key: privateIndexKey(public, p), maps: maps[prefix:]}
	for _, m := range p.Mappings[prefix:] {
		service, scope := m.route(p)
		if m.Package != "" || service != p.Service || scope != p.Scope {
			// Validate prevents this shape. Keep the tail out of the index.
			t.key = ""
			return t
		}
		t.digests = append(t.digests, m.SHA256)
	}
	if t.key == "" {
		return t
	}
	generation := filepath.Join(p.IndexDirectory(), privateIndexName)
	if _, err := os.Lstat(generation); errors.Is(err, os.ErrNotExist) {
		return t
	}
	if !reusableMappingIndex(generation, t.key) {
		t.reason = "different key or unsealed generation"
		return t
	}
	data, err := readCacheFile(filepath.Join(generation, privateTailFile), 1<<20)
	var record privateTailRecord
	if err == nil {
		err = Decode(bytes.NewReader(data), &record)
	}
	if err != nil || record.Version != 1 {
		t.reason = "unreadable tail record"
		return t
	}
	if slices.Equal(record.SHA256, t.digests) {
		t.mode = tailHit
		return t
	}
	old, err := readTailMaps(filepath.Join(generation, privateMapsDir), record.SHA256)
	if err != nil {
		t.reason = "stored tail maps: " + err.Error()
		return t
	}
	var current [][]byte
	for _, path := range t.maps {
		data, err := readCacheFile(path, 128<<20)
		if err != nil {
			t.reason = "frozen tail map: " + err.Error()
			return t
		}
		current = append(current, data)
	}
	delta, entries, reason := tailMapDelta(old, current)
	if reason != "" {
		t.reason = reason
		return t
	}
	if entries > 0 {
		t.delta = filepath.Join(dir, privateDeltaFile)
		if err := os.WriteFile(t.delta, delta, 0600); err != nil {
			t.reason = "write delta: " + err.Error()
			return t
		}
	}
	t.mode, t.entries = tailDelta, entries
	return t
}

func tailMapName(i int) string { return fmt.Sprintf("%03d.jsonl", i) }

func (index *publicMappingIndex) tailEntries() int {
	if index == nil {
		return 0
	}
	return index.tail.entries
}

// readTailMaps reads the stored copies and checks each against its digest.
func readTailMaps(dir string, digests []string) ([][]byte, error) {
	var maps [][]byte
	for i, digest := range digests {
		if !DigestValid(digest) {
			return nil, fmt.Errorf("invalid digest")
		}
		data, err := readCacheFile(filepath.Join(dir, tailMapName(i)), 128<<20)
		if err != nil {
			return nil, err
		}
		if digestBytes(data) != digest {
			return nil, fmt.Errorf("map %d digest mismatch", i)
		}
		maps = append(maps, data)
	}
	return maps, nil
}

// publishPrivate seals the view after the complete tail import and before
// lake build can write outputs into it. It stores the tail maps for a later
// delta. The tail maps are frozen copies that were verified against their pins.
func (index *publicMappingIndex) publishPrivate() error {
	t := index.tail
	if t.key == "" {
		return nil
	}
	return publishMappingGeneration(index.shared, index.view, privateIndexName, privateIndexStage, t.key, func(stage string) error {
		dir := filepath.Join(stage, privateMapsDir)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		for i, path := range t.maps {
			data, err := readCacheFile(path, 128<<20)
			if err != nil {
				return err
			}
			if digestBytes(data) != t.digests[i] {
				return fmt.Errorf("frozen tail map %d changed", i)
			}
			name := filepath.Join(dir, tailMapName(i))
			if err := os.WriteFile(name, data, 0600); err != nil {
				return err
			}
			if err := syncIndexPath(name); err != nil {
				return err
			}
		}
		if err := syncIndexPath(dir); err != nil {
			return err
		}
		record, err := json.Marshal(privateTailRecord{Version: 1, SHA256: append([]string{}, t.digests...)})
		if err != nil {
			return err
		}
		name := filepath.Join(stage, privateTailFile)
		if err := os.WriteFile(name, record, 0600); err != nil {
			return err
		}
		return syncIndexPath(name)
	})
}

// tailMapDelta returns a map with the header and the last line for every input
// hash that the new maps add or change, in hash order. A non-empty reason
// means that the delta does not give the same result as a full import.
func tailMapDelta(old, current [][]byte) (delta []byte, entries int, reason string) {
	header := ""
	before, reason := mergeTailMaps(old, &header)
	if reason != "" {
		return nil, 0, "stored tail: " + reason
	}
	after, reason := mergeTailMaps(current, &header)
	if reason != "" {
		return nil, 0, "new tail: " + reason
	}
	for hash := range before {
		if _, ok := after[hash]; !ok {
			return nil, 0, "an input hash left the tail"
		}
	}
	var changed []string
	for hash, entry := range after {
		if previous, ok := before[hash]; !ok || previous.value != entry.value {
			changed = append(changed, hash)
		}
	}
	if len(changed) == 0 {
		return nil, 0, ""
	}
	slices.Sort(changed)
	var b strings.Builder
	b.WriteString(header)
	b.WriteByte('\n')
	for _, hash := range changed {
		b.WriteString(after[hash].line)
		b.WriteByte('\n')
	}
	return []byte(b.String()), len(changed), ""
}

type tailEntry struct{ value, line string }

// mergeTailMaps reads maps in import order; a later line for a hash wins, as
// in stock Lake. Every header must equal the first header seen. The parser is
// deliberately narrower than Lake's: it accepts only compact UTF-8 JSON lines
// of the form ["<16 lowercase hex digits>", <output>, ...]. Lake skips a line
// that it cannot parse, so any other shape stops the delta.
func mergeTailMaps(maps [][]byte, header *string) (map[string]tailEntry, string) {
	merged := map[string]tailEntry{}
	for _, data := range maps {
		if !utf8.Valid(data) || bytes.ContainsRune(data, '\r') {
			return nil, "unsupported encoding"
		}
		lines := strings.Split(string(data), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 || lines[0] == "" {
			return nil, "missing header"
		}
		if *header == "" {
			*header = lines[0]
		} else if lines[0] != *header {
			return nil, "different header"
		}
		for _, line := range lines[1:] {
			hash, value, ok := parseTailLine(line)
			if !ok {
				return nil, "unsupported line"
			}
			merged[hash] = tailEntry{value: value, line: line}
		}
	}
	return merged, ""
}

func parseTailLine(line string) (hash, value string, ok bool) {
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(line)) != nil || compact.String() != line {
		return "", "", false
	}
	var fields []json.RawMessage
	if json.Unmarshal([]byte(line), &fields) != nil || len(fields) < 2 {
		return "", "", false
	}
	raw := string(fields[0])
	if len(raw) != 18 || raw[0] != '"' || raw[17] != '"' {
		return "", "", false
	}
	hash = raw[1:17]
	for _, r := range hash {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return "", "", false
		}
	}
	return hash, string(fields[1]), true
}
