// Package retrymap is the private retry map of one native publishing
// request: the input hash -> pack archive rows that the cache service learned
// from the early uploads of an interrupted attempt. The cache service keeps it
// in memory, the controller fetches it over the export API only for an
// infrastructure retry of the same request, and the retry's head imports it
// with `lake cache add` into its isolated view (buildcontext). It is never a
// publication source: a retry publishes only what its own Lake output map
// names.
//
// The encoding is one JSON object with the binding and the rows in input
// hash order, so equal content has one digest:
//
//	{"version":1,"request_id":..,"attempt":..,"project":..,"cache_key":..,
//	 "toolchain_sha256":..,"source_sha256":..,"catalog_generation":..,
//	 "rows":[["<input hash>","<lake hash>.ltar"],...]}
package retrymap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	Version = 1
	// MaxRows bounds the rows of one map; MaxBytes its encoding.
	MaxRows  = 1 << 18
	MaxBytes = 16 << 20
)

var (
	hexHash    = regexp.MustCompile(`^[a-f0-9]{16}$`)
	archive    = regexp.MustCompile(`^[a-f0-9]{16}\.ltar$`)
	digest     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	generation = regexp.MustCompile(`^(?:[a-f0-9]{32})?$`)
	name       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	cacheKey   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,300}$`)
)

// Binding is what a retry map belongs to. Attempt is the attempt whose early
// uploads gave the rows; the map serves only the next attempt of RequestID.
type Binding struct {
	RequestID         string `json:"request_id"`
	Attempt           string `json:"attempt"`
	Project           string `json:"project"`
	CacheKey          string `json:"cache_key"`
	ToolchainSHA256   string `json:"toolchain_sha256"`
	SourceSHA256      string `json:"source_sha256"`
	CatalogGeneration string `json:"catalog_generation"`
}

// Valid reports whether every field has its form.
func (b Binding) Valid() bool {
	return name.MatchString(b.RequestID) && name.MatchString(b.Attempt) && name.MatchString(b.Project) &&
		cacheKey.MatchString(b.CacheKey) && b.CacheKey != "." && b.CacheKey != ".." &&
		digest.MatchString(b.ToolchainSHA256) && digest.MatchString(b.SourceSHA256) && generation.MatchString(b.CatalogGeneration)
}

// Map is one decoded retry map.
type Map struct {
	Version int `json:"version"`
	Binding
	Rows [][2]string `json:"rows"`
}

// ValidRow reports whether input -> archive is a native pack row: a Lake
// input hash and a Lake archive name.
func ValidRow(input, out string) bool { return hexHash.MatchString(input) && archive.MatchString(out) }

// Encode writes the canonical encoding of rows (input hash -> archive name)
// for b.
func Encode(b Binding, rows map[string]string) ([]byte, error) {
	if !b.Valid() || len(rows) > MaxRows {
		return nil, fmt.Errorf("invalid retry map")
	}
	m := Map{Version: Version, Binding: b, Rows: make([][2]string, 0, len(rows))}
	for input, out := range rows {
		if !ValidRow(input, out) {
			return nil, fmt.Errorf("invalid retry map row")
		}
		m.Rows = append(m.Rows, [2]string{input, out})
	}
	slices.SortFunc(m.Rows, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	data, err := json.Marshal(m)
	if err != nil || len(data) > MaxBytes {
		return nil, fmt.Errorf("retry map exceeds its bound")
	}
	return data, nil
}

// Decode reads and checks one encoded map: its form, its bounds, rows in
// strict input hash order (so no duplicate) and the canonical encoding.
func Decode(data []byte) (Map, error) {
	var m Map
	if len(data) > MaxBytes {
		return m, fmt.Errorf("retry map exceeds its bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil || decoder.More() {
		return Map{}, fmt.Errorf("retry map is not one JSON object")
	}
	if m.Version != Version || !m.Binding.Valid() || m.Rows == nil || len(m.Rows) > MaxRows {
		return Map{}, fmt.Errorf("retry map has an invalid header")
	}
	for i, row := range m.Rows {
		if !ValidRow(row[0], row[1]) || i > 0 && m.Rows[i-1][0] >= row[0] {
			return Map{}, fmt.Errorf("retry map has an invalid row")
		}
	}
	rows := make(map[string]string, len(m.Rows))
	for _, row := range m.Rows {
		rows[row[0]] = row[1]
	}
	if canonical, err := Encode(m.Binding, rows); err != nil || !bytes.Equal(canonical, data) {
		return Map{}, fmt.Errorf("retry map is not canonical")
	}
	return m, nil
}

// LakeMap is the rows in the native Lake map format of `lake cache add`
// (lakemap.Schema, then one [input, output] line each).
func (m Map) LakeMap(schema string) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%q\n", schema)
	for _, row := range m.Rows {
		fmt.Fprintf(&buf, "[%q,%q]\n", row[0], row[1])
	}
	return buf.Bytes()
}
