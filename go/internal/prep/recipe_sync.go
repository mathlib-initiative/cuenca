package prep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// syncTree brings the tree of an earlier workspace to the recipe r, and
// returns the listed files that it found equal. Materialize writes the
// others.
//
// In each package directory, a listed file whose type, mode, size and SHA-256
// or link target are equal stays, with its times. Every other file is
// deleted, and so is a directory that holds nothing afterwards. At the top
// level only the root package stays. Nothing in the old tree is trusted: the
// content of each kept file is read and hashed.
//
// Lake's directories (.lake) and the attempt markers are not sources. They
// stay as they are; Lake checks its own state against the sources.
//
// A tree that comes from a sealed template lists its sources (TemplateFiles).
// The template was checked against that list when it was sealed and is read
// only, so a file that both lists name alike is kept after a check of its type,
// mode and size, without reading it. Every other file is hashed as above.
func syncTree(ctx context.Context, root *os.Root, r Recipe) (map[string]bool, error) {
	want := make(map[string]RecipeFile, len(r.Files))
	for _, f := range r.Files {
		want[f.Path] = f
	}
	trusted, err := takeTemplateFiles(root)
	if err != nil {
		return nil, err
	}
	top, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range top {
		// The record of the maps that the tree's last build imported stays
		// for the next build (buildcontext.TemplateMaps). It is not a source,
		// and a wrong record only costs imports or compilation.
		if entry.Name() == buildcontext.TemplateMaps && entry.IsDir() {
			continue
		}
		if entry.Name() != "workspace" {
			if err := root.RemoveAll(entry.Name()); err != nil {
				return nil, err
			}
		}
	}
	kept := map[string]bool{}
	preserve := map[string]bool{"workspace/.lake-cuenca-attempt": true}
	for _, pkg := range append([]Package{{}}, r.Bundle.Packages...) {
		dir := r.Bundle.root()
		if pkg.Name != "" {
			dir = r.Bundle.packageRoot(pkg)
		}
		preserve[dir+"/.lake/build"] = true
		preserve[dir+"/.lake/.lake-cuenca-attempt"] = true
		if !r.Bundle.Native {
			preserve[dir+"/.lake/config"] = true
		}
	}
	if info, err := root.Lstat("workspace"); os.IsNotExist(err) {
		return kept, nil
	} else if err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	if err := syncDirectory(ctx, root, "workspace", want, trusted, kept, preserve); err != nil {
		return nil, err
	}
	return kept, nil
}

func syncDirectory(ctx context.Context, root *os.Root, dir string, want, trusted map[string]RecipeFile, kept map[string]bool, roots map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if roots[dir+"/"+name] && (entry.IsDir() || name == ".lake-cuenca-attempt" && entry.Type().IsRegular()) {
			continue
		}
		p := dir + "/" + name
		f, listed := want[p]
		if entry.IsDir() {
			if name == ".git" {
				if err := root.RemoveAll(p); err != nil {
					return err
				}
				continue
			}
			if listed {
				// A file belongs here.
				if err := root.RemoveAll(p); err != nil {
					return err
				}
				continue
			}
			if err := syncDirectory(ctx, root, p, want, trusted, kept, roots); err != nil {
				return err
			}
			if left, err := fs.ReadDir(root.FS(), p); err != nil {
				return err
			} else if len(left) == 0 {
				if err := root.Remove(p); err != nil {
					return err
				}
			}
			continue
		}
		if listed {
			if t, ok := trusted[p]; ok && t == f {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if statMatches(root, p, info, f) {
					kept[p] = true
					continue
				}
			}
			same, err := equalsRecipe(root, p, entry, f)
			if err != nil {
				return err
			}
			if same {
				kept[p] = true
				continue
			}
		}
		if err := root.Remove(p); err != nil {
			return err
		}
	}
	return nil
}

// equalsRecipe reports whether the file at p is what the recipe lists as f.
func equalsRecipe(root *os.Root, p string, entry fs.DirEntry, f RecipeFile) (bool, error) {
	info, err := entry.Info()
	if err != nil {
		return false, err
	}
	if uint32(info.Mode().Perm()) != f.Mode {
		return false, nil
	}
	if f.Link != "" {
		if info.Mode()&fs.ModeSymlink == 0 {
			return false, nil
		}
		target, err := root.Readlink(p)
		return err == nil && target == f.Link, err
	}
	if !info.Mode().IsRegular() || info.Size() != f.Size {
		return false, nil
	}
	file, err := root.Open(p)
	if err != nil {
		return false, err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(file, f.Size+1)); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == f.SHA256, nil
}
