package prep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// LocalBase and LocalPatch collect the local changes of a checkout on the
// caller's machine. They run the caller's Git with the caller's settings
// (ignore files, for example), unlike capture, which runs a hermetic Git.
// Their errors describe the checkout and carry no service text.

// ErrNoChanges is the error of LocalPatch for a checkout without changes
// against its base. A patch object cannot be empty.
var ErrNoChanges = errors.New("the checkout has no changes")

// localGit runs one Git command in dir and returns its standard output. An
// error names the command and the first line that Git wrote to stderr.
func localGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		text, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		return nil, fmt.Errorf("git %s: %s", args[0], text)
	}
	return out, nil
}

// LocalBase returns the top level of the checkout that holds dir, which is
// the project root, and the full commit of base. An empty base is the
// newest commit of HEAD's first-parent history that a remote-tracking
// branch of remote holds; the remote-tracking branches must be current.
func LocalBase(ctx context.Context, dir, base, remote string) (top, commit string, err error) {
	out, err := localGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	top = strings.TrimSpace(string(out))
	if base == "" {
		// The commits of the first-parent history that no remote-tracking
		// branch holds come first in it; the next one is on the remote.
		if out, err = localGit(ctx, top, "rev-list", "--first-parent", "--count", "HEAD", "--not", "--remotes="+remote); err != nil {
			return "", "", err
		}
		local := strings.TrimSpace(string(out))
		if _, err := strconv.Atoi(local); err != nil {
			return "", "", fmt.Errorf("git rev-list: unexpected output")
		}
		base = "HEAD~" + local
	}
	out, err = localGit(ctx, top, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("no base commit: fetch the remote %s, or name the base (%v)", remote, err)
	}
	return top, strings.TrimSpace(string(out)), nil
}

// LocalPatch collects the changes of the checkout at top against base:
// the committed, staged, unstaged and untracked files that Git does not
// ignore. It returns the patch object (WritePatch) and its content.
func LocalPatch(ctx context.Context, top, base string) ([]byte, Patch, error) {
	p := Patch{Version: PatchVersion, Base: base, Files: []PatchFile{}, Deleted: []string{}}
	changed := map[string]bool{}
	out, err := localGit(ctx, top, "diff", "--name-status", "-z", "--no-renames", "--ignore-submodules=none", base, "--")
	if err != nil {
		return nil, p, err
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(fields) == 1 && fields[0] == "" {
		fields = nil
	}
	if len(fields)%2 != 0 {
		return nil, p, fmt.Errorf("git diff: unexpected output")
	}
	for i := 0; i < len(fields); i += 2 {
		status, name := fields[i], fields[i+1]
		switch status {
		case "D":
			p.Deleted = append(p.Deleted, name)
		case "A", "M", "T":
			changed[name] = true
		default:
			return nil, p, fmt.Errorf("%s: change %q cannot be sent (a submodule or an unmerged file)", name, status)
		}
	}
	if out, err = localGit(ctx, top, "ls-files", "--others", "--exclude-standard", "-z"); err != nil {
		return nil, p, err
	}
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name != "" {
			changed[name] = true
		}
	}
	// A file that the index deletes but that is on disk, untracked, is a
	// change, not a deletion.
	deleted := p.Deleted[:0]
	for _, name := range p.Deleted {
		if !changed[name] {
			deleted = append(deleted, name)
		}
	}
	p.Deleted = deleted
	for name := range changed {
		if strings.HasSuffix(name, "/") {
			return nil, p, fmt.Errorf("%s: a nested repository cannot be sent", name)
		}
		if !PatchPath(name) {
			return nil, p, fmt.Errorf("%s: a patch cannot change this file; push a commit with the change and use it as the base", name)
		}
		filename := filepath.Join(top, filepath.FromSlash(name))
		info, err := os.Lstat(filename)
		if err != nil {
			return nil, p, fmt.Errorf("%s: cannot read the file", name)
		}
		if !info.Mode().IsRegular() {
			return nil, p, fmt.Errorf("%s: only regular files can be sent", name)
		}
		f, err := os.Open(filename)
		if err != nil {
			return nil, p, fmt.Errorf("%s: cannot read the file", name)
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return nil, p, fmt.Errorf("%s: cannot read the file", name)
		}
		mode := uint32(0644)
		if info.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		p.Files = append(p.Files, PatchFile{Path: name, Mode: mode, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	}
	for _, name := range p.Deleted {
		if !PatchPath(name) {
			return nil, p, fmt.Errorf("%s: a patch cannot delete this file; push a commit with the change and use it as the base", name)
		}
	}
	sort.Slice(p.Files, func(i, j int) bool { return p.Files[i].Path < p.Files[j].Path })
	sort.Strings(p.Deleted)
	if len(p.Files)+len(p.Deleted) == 0 {
		return nil, p, fmt.Errorf("%w against the base %s", ErrNoChanges, base)
	}
	var object bytes.Buffer
	err = WritePatch(&object, p, func(f PatchFile) (io.ReadCloser, error) {
		return os.Open(filepath.Join(top, filepath.FromSlash(f.Path)))
	})
	if err != nil {
		return nil, p, err
	}
	if object.Len() > MaxPatchBytes {
		return nil, p, fmt.Errorf("the compressed patch has %d bytes; the limit is %d", object.Len(), MaxPatchBytes)
	}
	return object.Bytes(), p, nil
}
