package prep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// MaxPinnedFetches bounds the dependency checkouts that run at once.
const MaxPinnedFetches = 4

// PinnedCapture names the inputs and private directories of one capture.
type PinnedCapture struct {
	Source PinnedSource
	// Mirrors is the persistent Git mirror directory (see Checkout). It is
	// the only network path: a commit that it lacks is fetched by ID. It is
	// the sandbox's own capture mirror and MUST NOT be a directory that a
	// head or worker materializes from (see the mirror boundary in pinned.go).
	Mirrors string
	// Work is a private scratch directory. The capture creates Work/source
	// with the root checkout and its locked dependencies below .lake/packages.
	Work string
	// Output is an existing directory outside Work. The capture creates
	// PinnedArchive and PinnedEvidence there and never replaces a file.
	Output string
	// Log receives one timing line per phase. It may be nil.
	Log io.Writer
}

// CapturePinned checks out the requested commit and its locked dependencies
// into new private checkouts, captures them as a recipe and writes the Git
// evidence of every base. It runs Git and reads files; it runs no Lake
// command and no project code. Before it returns, it verifies its own output
// with VerifyPinnedOutput, so a commit that cannot be a pinned source (Git
// attributes that change checkout bytes, a submodule, an unsupported
// dependency) fails here with the reason.
//
// Such a refusal wraps ErrUnpinned. Before CaptureRecipe runs, the capture
// applies the verifier's tree checks to its own objects and checks the
// symlink targets, so the commit's refusals are known by kind. A later
// CaptureRecipe failure counts as infrastructure. Only an implausible commit
// fails there: one over MaxArchive of file bytes, or one whose configuration
// symlink dangles.
//
// Run it with umask 022: the recipe records the modes of the checkout, and the
// verifier accepts only Git's 0644 and 0755. Cancelling ctx stops every Git
// process; the outputs then do not exist.
func CapturePinned(ctx context.Context, c PinnedCapture) (v VerifiedSource, err error) {
	want, err := c.Source.normalized()
	ctx = context.WithValue(ctx, hostedFetch{}, true)
	if err != nil {
		return v, unpinned(err)
	}
	for _, dir := range []string{c.Mirrors, c.Work, c.Output} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return v, fmt.Errorf("pinned capture needs clean absolute directories")
		}
	}
	if within(c.Output, c.Work) || within(c.Work, c.Output) {
		return v, fmt.Errorf("pinned capture output and work directories overlap")
	}
	archive := filepath.Join(c.Output, PinnedArchive)
	evidence := filepath.Join(c.Output, PinnedEvidence)
	for _, name := range []string{archive, evidence} {
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return v, fmt.Errorf("pinned capture output %s already exists", filepath.Base(name))
		}
	}
	defer func() {
		if err != nil {
			_ = os.Remove(archive)
			_ = os.Remove(evidence)
		}
	}()
	log := &phaseLog{w: c.Log}
	budget := int64(maxPinnedEvidence)
	objects := map[string][]byte{}

	started := time.Now()
	type sourceSpec = source
	source := filepath.Join(c.Work, "source")
	if err := Checkout(ctx, c.Mirrors, Repository{URL: want.Repository, Commit: want.Commit}, source); err != nil {
		return v, err
	}
	log.phase("root_fetch", started)
	started = time.Now()
	if err := collectPinned(ctx, source, want.Commit, objects, &budget); err != nil {
		return v, err
	}
	// The verifier's own walk: it refuses a tracked top-level .lake before
	// the dependencies go below a new one.
	work := pinnedWork{packageDir: want.PackageDir}
	top, err := pinnedTree(objects, want.Commit, true, &work)
	if err != nil {
		return v, unpinned(err)
	}
	toolchain, err := regularBlob(top, path.Join(want.PackageDir, "lean-toolchain"))
	if err != nil {
		return v, unpinned(err)
	}
	body, err := collectBlob(ctx, source, toolchain, objects, &budget)
	if err != nil {
		return v, err
	}
	if err := pinnedToolchainFile(body, want.Toolchain); err != nil {
		return v, unpinned(err)
	}
	manifest, err := regularBlob(top, path.Join(want.PackageDir, "lake-manifest.json"))
	if err != nil {
		return v, unpinned(err)
	}
	if body, err = collectBlob(ctx, source, manifest, objects, &budget); err != nil {
		return v, err
	}
	deps, packages, err := pinnedManifest(body)
	if err != nil {
		return v, unpinned(err)
	}
	log.phase("root_identity", started, "files", len(top))

	started = time.Now()
	if len(deps) > 0 {
		packagesDir := filepath.Join(source, want.PackageDir, ".lake", "packages")
		if err := os.MkdirAll(packagesDir, 0755); err != nil {
			return v, err
		}
		var mu sync.Mutex
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(MaxPinnedFetches)
		for _, d := range deps {
			g.Go(func() error {
				fetched := time.Now()
				directory := filepath.Join(packagesDir, diskName(d.Name))
				if err := Checkout(gctx, c.Mirrors, Repository{URL: d.URL, Commit: d.Commit}, directory); err != nil {
					return fmt.Errorf("dependency %s: %w", d.Name, err)
				}
				log.phase("dependency_fetch", fetched, "package", d.Name)
				fetched = time.Now()
				own := map[string][]byte{}
				remaining := int64(maxPinnedEvidence)
				if err := collectPinned(gctx, directory, d.Commit, own, &remaining); err != nil {
					return fmt.Errorf("dependency %s: %w", d.Name, err)
				}
				mu.Lock()
				defer mu.Unlock()
				for oid, body := range own {
					if _, ok := objects[oid]; !ok {
						if budget -= int64(len(body)); budget < 0 {
							return fmt.Errorf("%w: pinned source identity exceeds its size limit", ErrUnpinned)
						}
						objects[oid] = body
					}
				}
				log.phase("dependency_identity", fetched, "package", d.Name)
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return v, err
		}
	}
	trees := map[string]map[string]gitEntry{pinnedRoot: top}
	layout := Bundle{Native: true, Version: 1, PackageDir: want.PackageDir, Packages: []Package{}}
	if err := pinnedDependencies(layout, objects, deps, packages, trees, &work); err != nil {
		return v, unpinned(err)
	}
	if err := pinnedLinks(source, trees); err != nil {
		return v, err
	}
	log.phase("dependencies", started, "packages", len(deps))

	started = time.Now()
	sources := []sourceSpec{{disk: source, prefix: pinnedRoot}}
	for _, d := range deps {
		p := packages[d.Name]
		layout.Packages = append(layout.Packages, p)
		sources = append(sources, sourceSpec{disk: filepath.Join(source, want.PackageDir, ".lake/packages", diskName(p.Name)), prefix: layout.checkout(p)})
	}
	sort.Slice(layout.Packages, func(i, j int) bool { return layout.Packages[i].Name < layout.Packages[j].Name })
	sort.Slice(sources, func(i, j int) bool { return sources[i].prefix < sources[j].prefix })
	if _, err := captureSources(ctx, source, sources, archive, nil, func(ctx context.Context, _ string, out io.Writer) error {
		return writeCapture(ctx, layout, sources, out)
	}); err != nil {
		return v, err
	}
	data, err := json.Marshal(pinnedEvidence{Version: 1, Objects: objects})
	if err != nil {
		return v, err
	}
	if err := writeNew(evidence, data); err != nil {
		return v, err
	}
	log.phase("capture", started)
	started = time.Now()
	// VerifyPinned marks its refusals itself; checkout bytes that differ
	// from their blobs fail here.
	if v, err = VerifyPinnedOutput(c.Output, want); err != nil {
		return v, err
	}
	log.phase("verify", started, "files", v.Files)
	return v, ctx.Err()
}

// pinnedLinks refuses a committed symlink whose target leaves its package,
// as CaptureRecipe and the recipe check would. source is the root checkout;
// trees holds each base's tree by recipe base prefix.
func pinnedLinks(source string, trees map[string]map[string]gitEntry) error {
	for prefix, tree := range trees {
		dir := filepath.Join(source, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(prefix, pinnedRoot), "/")))
		for rel, e := range tree {
			if e.mode != gitSymlink {
				continue
			}
			target, err := os.Readlink(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				return err
			}
			if !safeLink(rel, target) {
				return fmt.Errorf("%w: the symlink %s leaves its package", ErrUnpinned, path.Join(prefix, rel))
			}
		}
	}
	return nil
}

// writeNew writes data to a new file name, durably and without replacing
// an existing file.
func writeNew(name string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(name), ".pinned-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Link(f.Name(), name)
}

// phaseLog writes "cuenca-capture phase=NAME seconds=S key=value" lines.
type phaseLog struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *phaseLog) phase(name string, started time.Time, fields ...any) {
	if l.w == nil {
		return
	}
	var extra strings.Builder
	for i := 0; i+1 < len(fields); i += 2 {
		fmt.Fprintf(&extra, " %v=%v", fields[i], fields[i+1])
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.w, "cuenca-capture phase=%s seconds=%.3f%s\n", name, time.Since(started).Seconds(), extra.String())
}
