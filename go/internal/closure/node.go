// Package closure parses and expands Lake's closure nodes. A node lists a
// module's direct imports with the artifact paths each import contributes; the
// closure of a module is the union of its
// node's artifacts and the closures of the imported modules' nodes.
//
// Lake writes nodes to <root>/.lake/dist/closures/<package>/<Module/Path>.json
// with head-absolute paths, so the node bytes are the same on every host and
// peers share them without translation.
package closure

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// NodeSchema is the only node format that Parse accepts.
const NodeSchema = 1

// Node lists direct workspace imports and their complete artifact sets.
type Node struct {
	Schema  int      `json:"schema"`
	Imports []Import `json:"imports"`
}

// Import carries paths supplied by Lake without visibility or meta rules.
type Import struct {
	Module string     `json:"module"`
	Node   string     `json:"node"`
	Arts   [][]string `json:"arts"`
}

// Parse decodes a node and validates it: unknown fields are rejected,
// the schema must be supported, and every node and artifact path must be
// absolute, lie under headLakeDir and contain no ".." segment.
func Parse(data []byte, headLakeDir string) (*Node, error) {
	var node Node
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&node); err != nil {
		return nil, fmt.Errorf("invalid node JSON: %w", err)
	}
	if node.Schema != NodeSchema {
		return nil, fmt.Errorf("unsupported node schema %d", node.Schema)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("invalid node JSON: trailing data")
	}
	validateArts := func(label string, arts [][]string) error {
		for j, group := range arts {
			for k, p := range group {
				if !ValidPath(p, headLakeDir) {
					return fmt.Errorf("%s group %d path %d: path %q outside lake_dir or contains traversal", label, j, k, p)
				}
			}
		}
		return nil
	}
	for i, imp := range node.Imports {
		if imp.Module == "" {
			return nil, fmt.Errorf("import %d: empty module name", i)
		}
		if !ValidPath(imp.Node, headLakeDir) {
			return nil, fmt.Errorf("import %d: node path %q outside lake_dir or contains traversal", i, imp.Node)
		}
		if err := validateArts(fmt.Sprintf("import %d arts", i), imp.Arts); err != nil {
			return nil, err
		}
	}
	return &node, nil
}

// ValidPath reports whether p is absolute, lies under headLakeDir (at a
// path-segment boundary) and contains no ".." segment.
func ValidPath(p, headLakeDir string) bool {
	if p == "" || headLakeDir == "" || !filepath.IsAbs(p) {
		return false
	}
	root := strings.TrimRight(headLakeDir, "/")
	if root == "" {
		// lake_dir "/" would accept every absolute path.
		return false
	}
	if !strings.HasPrefix(p, root) {
		return false
	}
	if len(p) == len(root) || p[len(root)] != '/' {
		return false
	}
	return filepath.Clean(p) == p
}

// Digest returns the SHA-256 hex digest of node bytes.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// nodeDirMarker is the fixed directory Lake writes nodes under.
const nodeDirMarker = ".lake/dist/closures/"

// IsNodePath reports whether a head-absolute or lake_dir-relative path
// names a closure node file.
func IsNodePath(p string) bool {
	if !strings.HasSuffix(p, ".json") {
		return false
	}
	return strings.Contains("/"+p, "/"+nodeDirMarker)
}
