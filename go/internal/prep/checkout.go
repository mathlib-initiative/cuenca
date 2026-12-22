package prep

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Checkout creates a new private Git checkout of one pinned commit at
// destination. The objects come from the shared mirror in mirrors (see
// ensureMirror), which fetches the commit only when the mirror lacks it.
//
// The checkout is an ordinary repository whose object store borrows the
// mirror's objects through objects/info/alternates. Its shallow file names the
// commit, its origin remote is the normalized repository URL and HEAD is
// detached at the commit. Nothing in the checkout writes to the mirror, so the
// caller may change or delete the checkout freely. No hook, filter process or
// project code runs, and there is no network fallback: if the mirror cannot
// supply the commit, Checkout fails. On failure it removes destination, which
// it created, and nothing else.
//
// The mirror must not be garbage collected, pruned or removed while a
// checkout uses it. Checkout holds the mirror's lease only until it
// returns; the capture store keeps the mirrors of a running capture
// (preparation.Store.Idle).
func Checkout(ctx context.Context, mirrors string, r Repository, destination string) (err error) {
	url, err := repositoryURL(r.URL)
	if err != nil {
		return err
	}
	if !objectID(r.Commit) {
		return fmt.Errorf("checkout requires a full lowercase commit object ID")
	}
	if r.Subdir != "" {
		return fmt.Errorf("checkout takes a whole repository, not a subdirectory")
	}
	for _, dir := range []string{mirrors, destination} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" || strings.ContainsAny(dir, "\x00\r\n") {
			return fmt.Errorf("checkout requires clean absolute mirror and destination directories")
		}
	}
	// The alternates file names the mirror by path, and a failed checkout
	// removes destination. Neither directory may contain the other.
	if within(destination, mirrors) || within(mirrors, destination) {
		return fmt.Errorf("checkout destination and mirror directory overlap")
	}
	// Claim the new destination before any fetch: an existing directory is an
	// error and stays untouched.
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(destination)
		}
	}()
	pin := Repository{URL: url, Commit: r.Commit}
	mirror, release, err := ensureMirror(ctx, mirrors, pin)
	if err != nil {
		return err
	}
	defer release()
	// An empty template copies no sample hooks or other template files.
	args := []string{"init", "--quiet", "--template="}
	if len(r.Commit) == 64 {
		args = append(args, "--object-format=sha256")
	}
	if err := checkoutGit(ctx, destination, "initialize checkout", args...); err != nil {
		return err
	}
	dotGit := filepath.Join(destination, ".git")
	if err := os.MkdirAll(filepath.Join(dotGit, "objects", "info"), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dotGit, "objects", "info", "alternates"), []byte(filepath.Join(mirror, "objects")+"\n"), 0600); err != nil {
		return err
	}
	// The mirror has only this commit's snapshot, so the private repository
	// records the same shallow boundary instead of claiming missing history.
	if err := os.WriteFile(filepath.Join(dotGit, "shallow"), []byte(r.Commit+"\n"), 0600); err != nil {
		return err
	}
	// The recipe records remote.origin.url as its base URL, so origin must be
	// the repository URL and never the mirror path.
	if err := checkoutGit(ctx, destination, "set checkout origin", "remote", "add", "origin", url); err != nil {
		return err
	}
	if err := checkoutGit(ctx, destination, "check out pinned commit", "-c", "gc.auto=0", "checkout", "--quiet", "--detach", r.Commit); err != nil {
		return err
	}
	return ctx.Err()
}

// within reports whether name is dir or inside dir. Both paths are clean and
// absolute.
func within(name, dir string) bool {
	return name == dir || strings.HasPrefix(name, dir+string(filepath.Separator))
}

// checkoutGit runs one Git command with the hardened environment of
// gitCommand. Errors carry Git's diagnostics but not the repository URL.
func checkoutGit(ctx context.Context, dir, step string, args ...string) error {
	cmd := gitCommand(ctx, dir, args...)
	var diagnostics bytes.Buffer
	cmd.Stderr = &limitWriter{w: &diagnostics, remaining: 64 << 10, ctx: ctx}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", step, err, strings.TrimSpace(diagnostics.String()))
	}
	return nil
}

// Recreate the index without checking out files over the verified overlays.
// A private shallow pack keeps Git usable after the mirror lease ends.
func privateGit(ctx context.Context, dir, mirror string, base Repository) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0700); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "--quiet", "--template="},
		{"-c", "fetch.unpackLimit=1", "-c", "gc.auto=0", "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--depth=1", "--no-write-fetch-head", "--", mirror, base.Commit},
		{"remote", "add", "origin", base.URL},
		{"-c", "core.logAllRefUpdates=false", "update-ref", "--no-deref", "HEAD", base.Commit},
		{"read-tree", base.Commit},
	} {
		if err := checkoutGit(ctx, dir, "prepare private Git metadata", args...); err != nil {
			return err
		}
	}
	return nil
}
