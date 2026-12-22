// Package lakemap reads, validates, encodes, merges and compares native Lake
// output maps (Lake's `lake cache` mapping format) and names the artifacts
// that a map's outputs refer to. It does no file or network I/O of its own.
//
// The format is one JSON line with the schema string, then one JSON line
// [inputHash, outputs] per row. An output value is null, a boolean, an
// artifact name, an unsigned 64-bit integer (Lake's hash, written as
// <hash>.art), or an array or object of such values. Integers are decoded
// exactly; no value passes through float64.
package lakemap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"
)

// Schema is the first line of every map.
const Schema = "2026-03-17"

const (
	// MaxBytes bounds one encoded map.
	MaxBytes = 128 << 20
	// MaxLine bounds one encoded row.
	MaxLine = 8 << 20
	// maxDepth bounds the nesting of one output value.
	maxDepth = 64
)

var (
	inputHash = regexp.MustCompile(`^[a-f0-9]{16}$`)
	// artifactName is Lake's artifact file name: 16 lowercase hex digits of
	// the content hash and an optional extension (buildcontext.artifactName
	// for the store; the map grammar allows dotted extensions).
	artifactName = regexp.MustCompile(`^[a-f0-9]{16}(?:\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*)?$`)
)

// ErrInvalid marks a map that is not a valid native map.
var ErrInvalid = errors.New("invalid native Lake map")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ValidArtifactName reports whether name is a native artifact name of at most
// 255 bytes.
func ValidArtifactName(name string) bool {
	return len(name) <= 255 && artifactName.MatchString(name)
}

// LakeHash is the content hash part of an artifact name. Every artifact of
// one hash shares the remote object key <hash>.art.
func LakeHash(name string) string { return name[:16] }

// Map holds input hash -> canonical outputs JSON.
type Map struct{ rows map[string]string }

// New returns an empty map.
func New() Map { return Map{rows: map[string]string{}} }

// Len is the number of rows.
func (m Map) Len() int { return len(m.rows) }

// Get returns the canonical outputs of one input hash.
func (m Map) Get(input string) (string, bool) {
	v, ok := m.rows[input]
	return v, ok
}

// Parse reads one complete encoded map.
func Parse(data []byte) (Map, error) {
	if len(data) > MaxBytes {
		return Map{}, invalid("map exceeds %d bytes", MaxBytes)
	}
	return Read(bytes.NewReader(data), MaxBytes)
}

// Read reads one map of at most maxBytes bytes. It refuses a wrong schema, a
// malformed or oversized row, a duplicate input hash, invalid UTF-8 and every
// output value outside the format.
func Read(r io.Reader, maxBytes int64) (Map, error) {
	if maxBytes <= 0 || maxBytes > MaxBytes {
		maxBytes = MaxBytes
	}
	limited := &io.LimitedReader{R: r, N: maxBytes + 1}
	reader := bufio.NewReaderSize(limited, 64<<10)
	m := New()
	first := true
	for {
		line, err := readLine(reader)
		if errors.Is(err, io.EOF) && line == nil {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return Map{}, err
		}
		if limited.N <= 0 {
			return Map{}, invalid("map exceeds %d bytes", maxBytes)
		}
		if first {
			first = false
			var schema string
			if json.Unmarshal(line, &schema) != nil || schema != Schema {
				return Map{}, invalid("unsupported map schema")
			}
			continue
		}
		key, value, perr := parseRow(line)
		if perr != nil {
			return Map{}, perr
		}
		if _, dup := m.rows[key]; dup {
			return Map{}, invalid("duplicate input hash %s", key)
		}
		m.rows[key] = value
	}
	if first {
		return Map{}, invalid("empty map")
	}
	return m, nil
}

// readLine returns one line without its newline. A final line without a
// newline is returned with io.EOF.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > MaxLine+1 {
			return nil, invalid("map row exceeds %d bytes", MaxLine)
		}
		if err == nil {
			return line[:len(line)-1], nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(line) == 0 {
				return nil, io.EOF
			}
			return line, io.EOF
		}
		return nil, err
	}
}

func parseRow(line []byte) (string, string, error) {
	if !utf8.Valid(line) {
		return "", "", invalid("map row is not UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	var row []any
	if err := decoder.Decode(&row); err != nil || decoder.More() {
		return "", "", invalid("malformed map row")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return "", "", invalid("trailing data after map row")
	}
	if len(row) != 2 {
		return "", "", invalid("map row is not [input, outputs]")
	}
	key, ok := row[0].(string)
	if !ok || !inputHash.MatchString(key) {
		return "", "", invalid("invalid input hash")
	}
	if err := checkValue(row[1], 0, nil); err != nil {
		return "", "", err
	}
	value, err := canonical(row[1])
	if err != nil {
		return "", "", err
	}
	return key, value, nil
}

// checkValue validates an output value and, with names, collects its
// artifact names.
func checkValue(value any, depth int, names map[string]bool) error {
	if depth > maxDepth {
		return invalid("output nesting exceeds %d", maxDepth)
	}
	switch v := value.(type) {
	case nil, bool:
		return nil
	case string:
		if !ValidArtifactName(v) {
			return invalid("invalid artifact name")
		}
		if names != nil {
			names[v] = true
		}
		return nil
	case json.Number:
		n, err := strconv.ParseUint(v.String(), 10, 64)
		if err != nil {
			return invalid("output numbers must be unsigned 64-bit integers")
		}
		if names != nil {
			names[fmt.Sprintf("%016x.art", n)] = true
		}
		return nil
	case []any:
		for _, item := range v {
			if err := checkValue(item, depth+1, names); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for _, item := range v {
			if err := checkValue(item, depth+1, names); err != nil {
				return err
			}
		}
		return nil
	default:
		return invalid("unsupported output value")
	}
}

// canonical encodes a decoded value with sorted object keys, no insignificant
// space and no HTML escaping. Integers keep their exact decimal digits.
func canonical(value any) (string, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", invalid("output value cannot be encoded")
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// Encode writes the schema line and every row in input hash order.
func (m Map) Encode() []byte {
	var buf bytes.Buffer
	buf.WriteString(`"` + Schema + `"` + "\n")
	for _, key := range m.keys() {
		buf.WriteString(`["` + key + `",` + m.rows[key] + "]\n")
	}
	return buf.Bytes()
}

func (m Map) keys() []string {
	keys := make([]string, 0, len(m.rows))
	for key := range m.rows {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// ArtifactNames returns the sorted distinct artifact names of every row.
func (m Map) ArtifactNames() ([]string, error) {
	names := map[string]bool{}
	for _, value := range m.rows {
		var decoded any
		decoder := json.NewDecoder(bytes.NewReader([]byte(value)))
		decoder.UseNumber()
		if err := decoder.Decode(&decoded); err != nil {
			return nil, invalid("stored output value is not JSON")
		}
		if err := checkValue(decoded, 0, names); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

// Merge returns base with every row of later added; later wins, as when Lake
// imports maps in order.
func Merge(base, later Map) Map {
	out := Map{rows: make(map[string]string, len(base.rows)+len(later.rows))}
	maps.Copy(out.rows, base.rows)
	maps.Copy(out.rows, later.rows)
	return out
}

// Diff returns the rows of current that base lacks or has with other outputs.
func Diff(base, current Map) Map {
	out := New()
	for key, value := range current.rows {
		if prior, ok := base.rows[key]; !ok || prior != value {
			out.rows[key] = value
		}
	}
	return out
}
