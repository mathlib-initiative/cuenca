package prep

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"golang.org/x/sys/unix"
)

// mirrorRef is the one ref of a mirror. Each fetch moves it to the fetched
// commit, so the next fetch offers that snapshot to the server and receives
// only the objects that it lacks. The ref is a negotiation hint only: every
// reader names commits, trees and blobs by object ID and never resolves it.
const mirrorRef = "refs/cuenca/latest"

// ensureMirror returns the bare mirror of r.URL in directory, after it fetched
// r.Commit when the mirror lacked that commit. A commit that the mirror has is
// a hit and needs no network; a hit does not move mirrorRef.
//
// The lease <mirror>.lock guards the mirror. A reader holds it shared from
// the check of its commit until it calls release, so the free-space loop
// does not remove the mirror while it reads (MirrorSource). A fetch holds
// it exclusively. Nothing else removes objects: automatic GC is off and the
// ref update cannot drop objects. Each use sets the modification time of
// the mirror directory, which is the time of the mirror for the loop.
func ensureMirror(ctx context.Context, directory string, r Repository) (name string, release func(), err error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", nil, err
	}
	key := sha256.Sum256([]byte(r.URL))
	name = filepath.Join(directory, hex.EncodeToString(key[:]))
	for fetched := false; ; fetched = true {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		lease, err := mirrorLease(ctx, name, false)
		if err != nil {
			return "", nil, err
		}
		if _, err := git(ctx, name, "cat-file", "-e", r.Commit+"^{commit}"); err == nil {
			now := time.Now()
			_ = os.Chtimes(name, now, now)
			return name, func() { closeLease(lease) }, nil
		}
		closeLease(lease)
		if fetched {
			return "", nil, fmt.Errorf("the Git mirror lost the fetched commit %s", r.Commit)
		}
		if err := fetchMirror(ctx, name, r); err != nil {
			return "", nil, err
		}
	}
}

// fetchMirror fetches r.Commit into the mirror name under the exclusive
// lease.
func fetchMirror(ctx context.Context, name string, r Repository) error {
	var public []string
	if ctx.Value(hostedFetch{}) == true {
		var err error
		if public, err = publicFetchOptions(ctx, r.URL); err != nil {
			return err
		}
	}
	lease, err := mirrorLease(ctx, name, true)
	if err != nil {
		return err
	}
	defer closeLease(lease)
	if err := os.MkdirAll(name, 0700); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(name, "HEAD")); os.IsNotExist(err) {
		args := []string{"init", "--bare", "--quiet"}
		if len(r.Commit) == 64 {
			args = append(args, "--object-format=sha256")
		}
		if _, err := git(ctx, name, args...); err != nil {
			return fmt.Errorf("initialize Git mirror: %w", err)
		}
	}
	if _, err := git(ctx, name, "cat-file", "-e", r.Commit+"^{commit}"); err == nil {
		return nil
	}
	// Under the exclusive lease no Git process writes the mirror, so a Git
	// lock file is what a killed fetch left; it would stop every later
	// fetch.
	if err := removeGitLocks(name); err != nil {
		return err
	}
	// Fetch only the frozen commit, by object ID, into the one mirror ref.
	// Disable protocol helpers and automatic GC; active builds may read
	// immutable objects after this mutation lease ends. fetch.unpackLimit=1
	// stores even a small update as one pack, which becomes visible by one
	// rename, so a killed fetch cannot leave a commit without its objects.
	// Git moves the ref only after the pack is stored and connected.
	args := []string{"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always", "-c", "protocol.file.allow=always", "-c", "credential.helper=", "-c", "gc.auto=0", "-c", "fetch.unpackLimit=1"}
	args = append(args, public...)
	args = append(args, "fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--depth=1", "--", r.URL, "+"+r.Commit+":"+mirrorRef)
	cmd := gitCommand(ctx, name, args...)
	var diagnostics bytes.Buffer
	cmd.Stderr = &limitWriter{w: &diagnostics, remaining: 64 << 10, ctx: ctx}
	started := time.Now()
	err = cmd.Run()
	diaglog.AddPhase(ctx, "git_fetch", started)
	if err != nil {
		return fmt.Errorf("fetch pinned Git commit %s: %w: %s", r.Commit, err, strings.TrimSpace(diagnostics.String()))
	}
	// The fetch is a use: the free-space loop keeps the mirror (MirrorSource).
	now := time.Now()
	return os.Chtimes(name, now, now)
}

// removeGitLocks removes the Git lock files of a mirror outside its object
// store.
func removeGitLocks(mirror string) error {
	return filepath.WalkDir(mirror, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path == filepath.Join(mirror, "objects") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".lock") {
			return os.Remove(path)
		}
		return nil
	})
}

// mirrorLease takes the lease of the mirror name, shared or exclusive, and
// waits for it until ctx ends.
func mirrorLease(ctx context.Context, name string, exclusive bool) (*os.File, error) {
	for {
		lease, err := buildcontext.Lock(name+".lock", exclusive, true)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func closeLease(lease *os.File) {
	_ = unix.Flock(int(lease.Fd()), unix.LOCK_UN)
	_ = lease.Close()
}
