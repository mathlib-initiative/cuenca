// Package setupjson translates Lake's per-module .setup.json and
// .irsetup.json files for the receiving worker's filesystem.
//
// Lake writes these files on the head with absolute head paths inside, such
// as the `importArts` values under $LAKE_DIR. Lean reads the paths literally,
// so on a worker with another $LAKE_DIR it would not find the .olean files.
//
// This package rewrites decoded JSON strings without depending on the schema.
// Other tokens and whitespace remain byte-identical.
package setupjson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

// IsSetupJSON reports whether the head-side path has the name of a Lake setup
// file. Such a file needs path translation on a worker.
func IsSetupJSON(headPath string) bool {
	return strings.HasSuffix(headPath, ".setup.json") || strings.HasSuffix(headPath, ".irsetup.json")
}

// WorkerLocalPaths returns the paths whose files are rewritten for one
// worker's directory layout. The coordinator receives this list and needs no
// Lake file rules.
func WorkerLocalPaths(paths []string) []string {
	var local []string
	for _, path := range paths {
		if IsSetupJSON(path) {
			local = append(local, path)
		}
	}
	return local
}

// Translate replaces every head root ($LAKE_DIR, $WORKSPACE, $TOOLCHAIN and
// $TOOLCHAIN_ROOT) in the JSON strings of content with the worker's root and
// returns the result. It does not change content, and returns it as is when
// no string changes.
func Translate(content []byte, tr *pathmap.PathTranslator) ([]byte, error) {
	if !json.Valid(content) {
		return nil, fmt.Errorf("invalid setup JSON")
	}
	var out bytes.Buffer
	last := 0
	for i := 0; i < len(content); i++ {
		if content[i] != '"' {
			continue
		}
		start := i
		for i++; content[i] != '"'; i++ {
			if content[i] == '\\' {
				i++
			}
		}
		var value string
		if err := json.Unmarshal(content[start:i+1], &value); err != nil {
			return nil, err
		}
		translated := tr.TranslateString(value)
		if translated != value {
			encoded, _ := json.Marshal(translated)
			out.Write(content[last:start])
			out.Write(encoded)
			last = i + 1
		}
	}
	if last == 0 {
		return content, nil
	}
	out.Write(content[last:])
	return out.Bytes(), nil
}
