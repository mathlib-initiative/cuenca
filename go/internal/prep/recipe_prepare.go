package prep

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

// OpenedRecipe is a recipe archive whose digest and metadata are verified.
// Nothing is written to a workspace before Materialize.
type OpenedRecipe struct {
	recipe    Recipe
	toolchain buildcontext.Toolchain
	root      string
	spool     *os.File
	archive   *tar.Reader
}

// OpenRecipe copies the recipe archive to a private file in scratch, checks
// its digest and metadata, and checks that the recipe asks for the toolchain
// at toolchainRoot. The caller closes the result. It adds the step
// source_receive to the context's diaglog.PhaseTimes.
func OpenRecipe(ctx context.Context, input io.Reader, digest, toolchainRoot, scratch string) (o *OpenedRecipe, err error) {
	if !buildcontext.DigestValid(digest) {
		return nil, fmt.Errorf("recipe requires a source digest")
	}
	started := time.Now()
	spool, err := os.CreateTemp(scratch, ".recipe-receive-*")
	if err != nil {
		return nil, err
	}
	// The file has no name from here, so Close frees it.
	if err := os.Remove(spool.Name()); err != nil {
		spool.Close()
		return nil, err
	}
	defer func() {
		if err != nil {
			spool.Close()
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(&limitWriter{w: io.MultiWriter(spool, h), remaining: MaxArchive, ctx: ctx}, io.LimitReader(input, MaxArchive+1)); err != nil {
		return nil, err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return nil, fmt.Errorf("recipe digest mismatch")
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	tr := tar.NewReader(spool)
	meta, err := tr.Next()
	if err != nil || meta.Name != recipeFile || meta.Typeflag != tar.TypeReg || meta.Size < 0 || meta.Size > maxRecipeMetadata {
		return nil, fmt.Errorf("missing or oversized recipe metadata")
	}
	var r Recipe
	if err := buildcontext.Decode(tr, &r); err != nil {
		return nil, err
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	tc, err := buildcontext.InspectToolchain(toolchainRoot)
	if err != nil {
		return nil, err
	}
	diaglog.AddPhase(ctx, "source_receive", started)
	return &OpenedRecipe{recipe: r, toolchain: tc, root: toolchainRoot, spool: spool, archive: tr}, nil
}

func (o *OpenedRecipe) Close() error { return o.spool.Close() }

// DependencySourcesSHA256 identifies the dependency packages of the recipe
// (see dependencySources).
func (o *OpenedRecipe) DependencySourcesSHA256() string { return dependencySources(o.recipe) }

// RootConfigSHA256 identifies the Lake configuration of the root package
// (see rootConfiguration).
func (o *OpenedRecipe) RootConfigSHA256() string { return rootConfiguration(o.recipe) }

// MaterializeRecipe verifies the uploaded recipe, reconstructs selected sources
// from pinned Git objects and overlays, and returns a workspace description
// that is not yet published.
// The workspace manager publishes readiness only after this function succeeds.
// It adds its steps to the context's diaglog.PhaseTimes: source_receive,
// git_mirror (one per Git base), git_fetch (one per base that the mirror
// lacked), git_tree, git_copy, overlay and finish.
func MaterializeRecipe(ctx context.Context, input io.Reader, digest, destination, toolchainRoot, mirrors string) (buildcontext.Description, error) {
	o, err := OpenRecipe(ctx, input, digest, toolchainRoot, filepath.Dir(destination))
	if err != nil {
		return buildcontext.Description{}, err
	}
	defer o.Close()
	return o.Materialize(ctx, destination, mirrors)
}

// MaterializePublicRecipe is MaterializeRecipe for a recipe from another
// machine. Its Git origins do not come from this machine's operator, so it
// accepts only the public GitHub origins of a hosted source and never opens a
// local file or another network address.
func MaterializePublicRecipe(ctx context.Context, input io.Reader, digest, destination, toolchainRoot, mirrors string) (buildcontext.Description, error) {
	return MaterializeRecipe(context.WithValue(ctx, hostedFetch{}, true), input, digest, destination, toolchainRoot, mirrors)
}

// Materialize makes destination hold exactly the sources of the recipe. It is
// called once.
//
// A destination that does not exist is created and filled. A destination that
// exists (the copy of an earlier workspace) is brought to the recipe by
// syncTree first, and then only the files that differ are written. Lake's
// directories (.lake) and the attempt markers are not sources: they stay as
// they are, and Lake checks its own state against the sources.
func (o *OpenedRecipe) Materialize(ctx context.Context, destination, mirrors string) (c buildcontext.Description, err error) {
	if !filepath.IsAbs(mirrors) {
		return c, fmt.Errorf("recipe requires an absolute mirror directory")
	}
	r, tr := o.recipe, o.archive
	if r.Bundle.Native {
		ctx = context.WithValue(ctx, hostedFetch{}, true)
	}
	created := false
	if err := os.Mkdir(destination, 0700); err == nil {
		created = true
	} else if !os.IsExist(err) {
		return c, err
	}
	defer func() {
		if err != nil && created {
			_ = os.RemoveAll(destination)
		}
	}()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return c, err
	}
	defer root.Close()
	// kept names the files of an existing tree that already equal the recipe.
	kept := map[string]bool{}
	if !created {
		if kept, err = syncTree(ctx, root, r); err != nil {
			return c, err
		}
	}
	var started time.Time
	byBase := map[string][]RecipeFile{}
	for _, f := range r.Files {
		if f.GitBlob != "" {
			prefix, _, _ := packagePath(f.Path, r.Bundle)
			byBase[prefix] = append(byBase[prefix], f)
		}
	}
	for _, base := range r.Bases {
		if base.URL == "" {
			continue
		}
		started = time.Now()
		mirror, release, err := ensureMirror(ctx, mirrors, base)
		if err != nil {
			return c, err
		}
		diaglog.AddPhase(ctx, "git_mirror", started)
		started = time.Now()
		tree, err := repositoryTree(ctx, mirror, base)
		if err != nil {
			release()
			return c, err
		}
		diaglog.AddPhase(ctx, "git_tree", started)
		files := []RecipeFile{}
		for _, f := range byBase[base.Prefix] {
			rel := strings.TrimPrefix(f.Path, base.Prefix+"/")
			blob := tree[rel]
			if blob.oid != f.GitBlob || (blob.mode != "100644" && blob.mode != "100755") {
				release()
				return c, fmt.Errorf("source %s is absent from the pinned Git tree", f.Path)
			}
			if !kept[f.Path] {
				files = append(files, f)
			}
		}
		started = time.Now()
		err = copyGitFiles(ctx, mirror, root, files)
		if err == nil && r.Bundle.Native {
			err = privateGit(ctx, filepath.Join(destination, base.Prefix), mirror, base)
		}
		release()
		if err != nil {
			return c, err
		}
		diaglog.AddPhase(ctx, "git_copy", started)
	}
	started = time.Now()
	for i, f := range r.Files {
		if f.Link != "" || f.GitBlob != "" {
			continue
		}
		header, err := tr.Next()
		if err != nil || header.Name != "overlay/"+strconv.Itoa(i) || header.Typeflag != tar.TypeReg || header.Size != f.Size {
			return c, fmt.Errorf("missing or invalid overlay for %s", f.Path)
		}
		if kept[f.Path] {
			continue
		}
		if err := writeRecipeFile(ctx, root, f, tr); err != nil {
			return c, err
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		return c, fmt.Errorf("unexpected recipe archive entry")
	}
	tail := make([]byte, 4096)
	for {
		n, err := o.spool.Read(tail)
		for _, b := range tail[:n] {
			if b != 0 {
				return c, fmt.Errorf("trailing recipe data")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return c, err
		}
	}
	diaglog.AddPhase(ctx, "overlay", started)
	started = time.Now()
	// Links appear only after every regular file. Each must resolve inside its
	// own package; directories and missing sources are never supplied by a link.
	for _, f := range r.Files {
		if f.Link == "" || kept[f.Path] {
			continue
		}
		if err := root.MkdirAll(path.Dir(f.Path), 0755); err != nil {
			return c, err
		}
		if err := root.Symlink(f.Link, f.Path); err != nil {
			return c, err
		}
		if st, err := root.Lstat(f.Path); err != nil || uint32(st.Mode().Perm()) != f.Mode {
			return c, fmt.Errorf("source link mode cannot be preserved: %s", f.Path)
		}
	}
	for _, f := range r.Files {
		if f.Link == "" {
			continue
		}
		prefix, rel, _ := packagePath(f.Path, r.Bundle)
		pkg, err := root.OpenRoot(prefix)
		if err != nil {
			return c, err
		}
		_, err = pkg.Stat(rel)
		pkg.Close()
		if err != nil {
			return c, fmt.Errorf("unresolved source link %s: %w", f.Path, err)
		}
	}
	pkgRoot := r.Bundle.root()
	for _, filename := range []string{pkgRoot + "/lake-manifest.json"} {
		if st, err := root.Stat(filename); err != nil || !st.Mode().IsRegular() {
			return c, fmt.Errorf("recipe has no root manifest")
		}
	}
	if _, err := root.Stat(pkgRoot + "/lakefile.lean"); err != nil {
		if _, err := root.Stat(pkgRoot + "/lakefile.toml"); err != nil {
			return c, fmt.Errorf("recipe has no root Lake config")
		}
	}
	entries := []map[string]any{}
	builds := []string{buildcontext.BuildDirectory(pkgRoot)}
	for _, pkg := range r.Bundle.Packages {
		if st, err := root.Stat(path.Join(r.Bundle.packageRoot(pkg), pkg.Config)); err != nil || !st.Mode().IsRegular() {
			return c, fmt.Errorf("recipe has no config for %s", pkg.Name)
		}
		builds = append(builds, buildcontext.BuildDirectory(r.Bundle.packageRoot(pkg)))
		entries = append(entries, map[string]any{"name": pkg.Name, "type": "path", "dir": filepath.Join(destination, r.Bundle.packageRoot(pkg)), "configFile": pkg.Config, "manifestFile": pkg.Manifest, "inherited": false})
	}
	lake := pkgRoot + "/.lake"
	if err := root.MkdirAll(lake+"/packages", 0755); err != nil {
		return c, err
	}
	overrides := ""
	slices.Sort(builds)
	if !r.Bundle.Native {
		overrides = packagesFile
		if err := writeJSON(filepath.Join(destination, packagesFile), map[string]any{"version": "1.2.0", "packages": entries}); err != nil {
			return c, err
		}
	} else {
		for _, dir := range append(slices.Clone(builds), lake+"/config", lake+"/dist") {
			if err := root.MkdirAll(dir, 0755); err != nil {
				return c, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return c, err
	}
	diaglog.AddPhase(ctx, "finish", started)
	return buildcontext.Description{Workspace: "workspace", LakeDir: lake, BuildDirectories: builds, PackagesFile: overrides, ToolchainRoot: o.root, Toolchain: o.toolchain,
		DependencySourcesSHA256: dependencySources(r), RootConfigSHA256: rootConfiguration(r)}, nil
}

const packagesFile = "packages.json"

// Dependency identity includes the package layout, pins and final source bytes.
func dependencySources(r Recipe) string {
	type entry struct {
		Path   string
		Mode   uint32
		SHA256 string
		Link   string
	}
	files := []entry{}
	for _, f := range r.Files {
		if prefix, _, _ := packagePath(f.Path, r.Bundle); prefix == "workspace" {
			continue
		}
		files = append(files, entry{f.Path, f.Mode, f.SHA256, f.Link})
	}
	slices.SortFunc(files, func(a, b entry) int { return strings.Compare(a.Path, b.Path) })
	var pins []Repository
	for _, b := range r.Bases {
		if b.Prefix != pinnedRoot {
			pins = append(pins, b)
		}
	}
	data, err := json.Marshal(struct {
		Layout   string
		Pins     []Repository
		Version  int
		Packages []Package
		Files    []entry
	}{r.Bundle.PackageDir, pins, 2, r.Bundle.Packages, files})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeRecipeFile(ctx context.Context, root *os.Root, f RecipeFile, input io.Reader) (err error) {
	if err := root.MkdirAll(path.Dir(f.Path), 0755); err != nil {
		return err
	}
	file, err := root.OpenFile(f.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	h := sha256.New()
	n, err := io.Copy(&limitWriter{w: io.MultiWriter(file, h), remaining: f.Size, ctx: ctx}, io.LimitReader(input, f.Size))
	if err != nil {
		return err
	}
	if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("source content mismatch: %s", f.Path)
	}
	return file.Chmod(os.FileMode(f.Mode))
}

func copyGitFiles(ctx context.Context, mirror string, root *os.Root, files []RecipeFile) error {
	if len(files) == 0 {
		return nil
	}
	cmd := gitCommand(ctx, mirror, "cat-file", "--batch")
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		input.Close()
		output.Close()
		return err
	}
	defer func() { _ = input.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	reader := bufio.NewReader(output)
	for _, f := range files {
		if _, err := fmt.Fprintln(input, f.GitBlob); err != nil {
			return err
		}
		header, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != f.GitBlob || fields[1] != "blob" {
			return fmt.Errorf("invalid Git blob response")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size != f.Size {
			return fmt.Errorf("pinned Git blob size mismatch: %s", f.Path)
		}
		if err := writeRecipeFile(ctx, root, f, reader); err != nil {
			return err
		}
		if b, err := reader.ReadByte(); err != nil || b != '\n' {
			return fmt.Errorf("invalid Git blob terminator")
		}
	}
	if err := input.Close(); err != nil {
		return err
	}
	return cmd.Wait()
}

func writeJSON(filename string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filename, append(b, '\n'), 0600)
}
