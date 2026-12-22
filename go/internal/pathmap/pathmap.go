// Package pathmap rewrites head-side absolute paths into worker-side absolute
// paths.
//
// Head and worker can use different paths for each of the four roots of a
// build: workspace, lake_dir, toolchain and toolchain_root. A worker can use
// an absolute path from the head only after this translation.
//
// The translation is one left-to-right pass over the input string. At each
// position it tries every head root, the longest first. A match writes the
// worker root and skips the head root; other bytes are copied unchanged.
//
// The pass never scans the bytes that it wrote, so a worker root can contain
// a head root (head workspace "/foo", worker workspace "/foo/bar"). The
// longest match wins because roots can nest: lake_dir is typically under
// workspace.
package pathmap

import (
	"fmt"
	"slices"
	"strings"
)

// WorkerRoots are the four roots from the worker's point of view.
type WorkerRoots struct {
	Workspace     string
	LakeDir       string
	Toolchain     string
	ToolchainRoot string
}

// PathTranslator carries the head↔worker root pairs and applies them.
// Construct with New. Methods are safe for concurrent use after construction.
type PathTranslator struct {
	// pairs is sorted by descending head-prefix length.
	pairs [][2]string
}

// New builds a translator. It drops a pair that is not safe as a prefix rule:
//
//   - An empty or relative head root would match at nearly every byte. For
//     example, a manifest whose cmd is a bare "lean" gives a head toolchain of
//     ".", which would rewrite every dot in every path.
//   - The head root "/" would match every absolute path.
//   - An empty worker root would delete the head prefix without an error.
func New(
	headWorkspace, headLakeDir, headToolchain, headToolchainRoot string,
	worker WorkerRoots,
) *PathTranslator {
	pairs := [][2]string{
		{headLakeDir, worker.LakeDir},
		{headWorkspace, worker.Workspace},
		{headToolchainRoot, worker.ToolchainRoot},
		{headToolchain, worker.Toolchain},
	}
	filtered := pairs[:0]
	for _, p := range pairs {
		if usablePair(p[0], p[1]) {
			filtered = append(filtered, p)
		}
	}
	pairs = filtered
	slices.SortStableFunc(pairs, func(a, b [2]string) int {
		return len(b[0]) - len(a[0])
	})
	return &PathTranslator{pairs: pairs}
}

// usablePair reports whether a head→worker root pair is safe to apply
// as a prefix-rewrite rule. See New for the rationale per case.
func usablePair(head, worker string) bool {
	return len(head) > 1 && strings.HasPrefix(head, "/") && worker != ""
}

// TranslateString replaces every head root in s with the worker root, in one
// left-to-right pass with the longest match. It handles:
//
//   - plain absolute paths ("/workspace/Foo.lean")
//   - exact root matches ("/workspace" alone)
//   - every entry of a colon-joined LEAN_PATH value
//   - every path inside JSON content
//   - a worker root that contains a head root (no second replacement)
func (tr *PathTranslator) TranslateString(s string) string {
	translated, _ := tr.TranslateStringLimit(s, 0)
	return translated
}

// TranslateStringLimit bounds the output before appending a replacement.
// A zero limit preserves the unrestricted command/environment interface.
func (tr *PathTranslator) TranslateStringLimit(s string, limit int) (string, error) {
	if limit > 0 && len(s) > limit {
		return "", fmt.Errorf("translated string exceeds limit")
	}
	if s == "" {
		return s, nil
	}
	if len(tr.pairs) == 0 {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		matched := false
		for _, p := range tr.pairs {
			head := p[0]
			end := i + len(head)
			if pathStart(s, i) && strings.HasPrefix(s[i:], head) &&
				(end == len(s) || s[end] == '/' || pathDelimiter(s[end])) {
				if limit > 0 && b.Len()+len(p[1]) > limit {
					return "", fmt.Errorf("translated string exceeds limit")
				}
				b.WriteString(p[1])
				i += len(head)
				matched = true
				break
			}
		}
		if !matched {
			if limit > 0 && b.Len() >= limit {
				return "", fmt.Errorf("translated string exceeds limit")
			}
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String(), nil
}

// A root must start a path token and end at a path component boundary.
// For example, /head must not match /other/head or /head-backup.
func pathStart(s string, i int) bool {
	return i == 0 || pathDelimiter(s[i-1])
}

func pathDelimiter(c byte) bool {
	switch c {
	case ':', '=', ' ', '\t', '\n', '\r', '"', '\'', '[', ']', '{', '}', '(', ')', ',':
		return true
	}
	return false
}

// TranslateArgs returns a new slice with each entry translated.
func (tr *PathTranslator) TranslateArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = tr.TranslateString(a)
	}
	return out
}

// TranslateEnv translates every value of an env map. Keys are untouched.
func (tr *PathTranslator) TranslateEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = tr.TranslateString(v)
	}
	return out
}
