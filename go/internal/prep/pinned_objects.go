package prep

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// Git object identities of a pinned source. The verifier hashes every object
// it reads, so object bytes may come from an untrusted sandbox: a commit ID
// fixes its tree, a tree ID fixes its entries, and an entry fixes the blob ID
// or the symlink target of one path. Only SHA-1 repositories are pinned.

// gitEntry is one entry of a Git tree.
type gitEntry struct {
	mode string
	oid  string
}

const (
	gitRegular    = "100644"
	gitExecutable = "100755"
	gitSymlink    = "120000"
	gitTree       = "40000"
	gitSubmodule  = "160000"
	// maxTreeDepth bounds the directory depth of a pinned tree.
	maxTreeDepth = 256
	// maxGitObject bounds one commit, tree or metadata blob object.
	maxGitObject = 16 << 20
)

// gitObjectID is the SHA-1 object ID of body with the given Git type.
func gitObjectID(kind string, body []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", kind, len(body))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// sha1ObjectID accepts a full lowercase 40-hex object ID.
func sha1ObjectID(s string) bool {
	return len(s) == 40 && objectID(s)
}

// verifiedObject returns the body of oid from objects after it checks the
// object's hash against oid for the expected type.
func verifiedObject(objects map[string][]byte, oid, kind string) ([]byte, error) {
	body, ok := objects[oid]
	if !ok {
		return nil, fmt.Errorf("pinned evidence lacks Git %s %s", kind, oid)
	}
	if gitObjectID(kind, body) != oid {
		return nil, fmt.Errorf("pinned evidence has a forged Git %s %s", kind, oid)
	}
	return body, nil
}

// commitTree returns the root tree ID of a raw commit object.
func commitTree(body []byte) (string, error) {
	line, _, ok := bytes.Cut(body, []byte{'\n'})
	tree, found := strings.CutPrefix(string(line), "tree ")
	if !ok || !found || !sha1ObjectID(tree) {
		return "", fmt.Errorf("invalid Git commit object")
	}
	return tree, nil
}

// treeEntries parses a raw tree object. Names are single path components.
func treeEntries(body []byte, visit func(name string, e gitEntry) error) error {
	for len(body) > 0 {
		space := bytes.IndexByte(body, ' ')
		if space < 1 {
			return fmt.Errorf("invalid Git tree object")
		}
		mode := string(body[:space])
		body = body[space+1:]
		nul := bytes.IndexByte(body, 0)
		if nul < 1 || len(body) < nul+1+20 {
			return fmt.Errorf("invalid Git tree object")
		}
		name := string(body[:nul])
		oid := hex.EncodeToString(body[nul+1 : nul+21])
		body = body[nul+21:]
		if name == "." || name == ".." || strings.ContainsRune(name, '/') {
			return fmt.Errorf("invalid Git tree entry name %q", name)
		}
		switch mode {
		case gitRegular, gitExecutable, gitSymlink, gitTree, gitSubmodule:
		default:
			return fmt.Errorf("unsupported Git tree entry mode %s for %q", mode, name)
		}
		if err := visit(name, gitEntry{mode, oid}); err != nil {
			return err
		}
	}
	return nil
}

// pinnedWork bounds the work of reading the trees of one pinned source. A
// tree can name one subtree many times, so a few kilobytes of objects can
// describe exponentially many paths: the evidence size does not bound a
// walk. Every tree visit and every entry counts, over all bases together.
type pinnedWork struct {
	packageDir string
	files      int
	visits     int
	bytes      int64
}

const (
	// maxPinnedVisits bounds tree visits plus tree entries. A recipe lists
	// at most MaxEntries files; directories and excluded names need the rest.
	maxPinnedVisits = 4 * MaxEntries
	// maxPinnedWalkBytes bounds the tree bytes hashed and parsed plus the
	// path bytes built. The evidence and the recipe metadata bound an honest
	// source's trees and paths to 64 MiB each.
	maxPinnedWalkBytes = 4 * maxPinnedEvidence
)

func (w *pinnedWork) add(bytes int) error {
	w.visits++
	w.bytes += int64(bytes)
	if w.visits > maxPinnedVisits || w.bytes > maxPinnedWalkBytes {
		return fmt.Errorf("pinned source trees exceed the work limit")
	}
	return nil
}

// pinnedTree reads the complete tree of commit from hash-checked objects.
// It returns every file and symlink by path relative to the repository root.
//
// Excluded names (.git, .lake, .lake-cuenca-attempt) are Git, Lake and
// build state, which capture and materialization never take from a
// commit. With root set, the commit is the requested project, and a
// top-level .lake is refused: the locked dependencies go below a new .lake,
// so a tracked one would mix the commit's files with them. Anywhere else an
// excluded name is left out with everything below it, so the source is the
// commit without those paths. A submodule is refused: pinned sources contain
// only files of their commit.
//
// work counts every visit, so a tree that names one subtree many times cannot
// make the walk exponential.
func pinnedTree(objects map[string][]byte, commit string, root bool, work *pinnedWork) (map[string]gitEntry, error) {
	body, err := verifiedObject(objects, commit, "commit")
	if err != nil {
		return nil, err
	}
	top, err := commitTree(body)
	if err != nil {
		return nil, err
	}
	leaves := map[string]gitEntry{}
	var walk func(oid, prefix string, depth int) error
	walk = func(oid, prefix string, depth int) error {
		if depth > maxTreeDepth {
			return fmt.Errorf("pinned tree is too deep")
		}
		body, err := verifiedObject(objects, oid, "tree")
		if err != nil {
			return err
		}
		if err := work.add(len(body)); err != nil {
			return err
		}
		return treeEntries(body, func(name string, e gitEntry) error {
			if excluded(name) {
				if root && (prefix == "" || prefix == work.packageDir) && name == ".lake" {
					return fmt.Errorf("pinned sources must not track a top-level .lake")
				}
				return nil
			}
			full := path.Join(prefix, name)
			if err := work.add(len(full)); err != nil {
				return err
			}
			switch e.mode {
			case gitTree:
				return walk(e.oid, full, depth+1)
			case gitSubmodule:
				return fmt.Errorf("pinned sources cannot contain the Git submodule %s", full)
			}
			if e.mode == gitSymlink && toolLink(full) {
				return nil
			}
			if !sourcePath(full) {
				return fmt.Errorf("invalid source path %q", full)
			}
			work.files++
			if work.files > MaxEntries {
				return fmt.Errorf("too many source entries")
			}
			leaves[full] = e
			return nil
		})
	}
	if err := walk(top, "", 0); err != nil {
		return nil, err
	}
	return leaves, nil
}

// gitObjects reads raw objects from one repository through a single
// `git cat-file --batch` process.
type gitObjects struct {
	cmd    interface{ Wait() error }
	kill   func()
	input  io.WriteCloser
	output *bufio.Reader
}

func openGitObjects(ctx context.Context, dir string) (*gitObjects, error) {
	cmd := gitCommand(ctx, dir, "cat-file", "--batch")
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		return nil, err
	}
	return &gitObjects{cmd: cmd, kill: func() { _ = cmd.Process.Kill() }, input: input, output: bufio.NewReader(output)}, nil
}

func (g *gitObjects) Close() {
	_ = g.input.Close()
	g.kill()
	_ = g.cmd.Wait()
}

// get returns the body of one object of the expected type, at most limit bytes.
func (g *gitObjects) get(oid, kind string, limit int64) ([]byte, error) {
	if _, err := fmt.Fprintln(g.input, oid); err != nil {
		return nil, err
	}
	header, err := g.output.ReadString('\n')
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] != oid || fields[1] != kind {
		return nil, fmt.Errorf("Git object %s is not an available %s", oid, kind)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return nil, fmt.Errorf("invalid Git object header for %s", oid)
	}
	if size > limit {
		return nil, fmt.Errorf("%w: Git %s %s exceeds its size limit", ErrUnpinned, kind, oid)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(g.output, body); err != nil {
		return nil, err
	}
	if b, err := g.output.ReadByte(); err != nil || b != '\n' {
		return nil, fmt.Errorf("invalid Git object terminator")
	}
	return body, nil
}

// collectPinned adds the commit and every tree that pinnedTree walks to
// objects, each object once. budget bounds the total bytes added. Errors
// that the commit's own objects cause wrap ErrUnpinned; a failed or missing
// Git process does not.
func collectPinned(ctx context.Context, dir, commit string, objects map[string][]byte, budget *int64) error {
	g, err := openGitObjects(ctx, dir)
	if err != nil {
		return err
	}
	defer g.Close()
	add := func(oid, kind string) ([]byte, error) {
		body, err := g.get(oid, kind, maxGitObject)
		if err != nil {
			return nil, err
		}
		if *budget -= int64(len(body)); *budget < 0 {
			return nil, fmt.Errorf("%w: pinned source identity exceeds its size limit", ErrUnpinned)
		}
		objects[oid] = body
		return body, nil
	}
	body, err := add(commit, "commit")
	if err != nil {
		return err
	}
	root, err := commitTree(body)
	if err != nil {
		return unpinned(err)
	}
	pending := []string{root}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		oid := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, seen := objects[oid]; seen {
			continue
		}
		body, err := add(oid, "tree")
		if err != nil {
			return err
		}
		err = treeEntries(body, func(name string, e gitEntry) error {
			if excluded(name) {
				return nil
			}
			switch e.mode {
			case gitTree:
				pending = append(pending, e.oid)
			case gitSubmodule:
				return fmt.Errorf("pinned sources cannot contain the Git submodule %s", name)
			}
			return nil
		})
		if err != nil {
			return unpinned(err)
		}
	}
	return nil
}

// collectBlob adds one small blob (lean-toolchain, lake-manifest.json) to objects.
func collectBlob(ctx context.Context, dir, oid string, objects map[string][]byte, budget *int64) ([]byte, error) {
	g, err := openGitObjects(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer g.Close()
	body, err := g.get(oid, "blob", maxMetadata)
	if err != nil {
		return nil, err
	}
	if *budget -= int64(len(body)); *budget < 0 {
		return nil, fmt.Errorf("%w: pinned source identity exceeds its size limit", ErrUnpinned)
	}
	objects[oid] = body
	return body, nil
}

// Agent and issue-tracker link farms can point at the developer's home.
// Exclude only links in these top-level tool directories, never follow them.
func toolLink(rel string) bool {
	top, _, _ := strings.Cut(rel, "/")
	return top == ".agents" || top == ".beads" || top == ".claude"
}
