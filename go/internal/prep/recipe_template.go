package prep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// TemplateFiles is the name of the file, at the top of a sealed template's
// materialized tree, that lists the sources of the tree (the recipe files of
// the build that sealed it). A build that starts from the template trusts a
// file that this list and its own recipe list alike, after a check of its
// type, mode and size, and hashes the others (Materialize).
const TemplateFiles = ".cuenca-template-files.json"

// ChangeTime returns the time of the last change to a file's inode.
func ChangeTime(info fs.FileInfo) time.Time { return changeTime(info) }

// VerifiedSources returns the recipe files that the materialized tree at dir
// holds unchanged since before. The workspace manager calls it on the
// snapshot of a head when it seals a template: the manager materialized and
// verified the sources before it published the workspace (before), so a
// listed file of the same type, mode and size whose change time is not later
// is still the verified file. It reads no file content. A file that fails the
// check, a missing file and a file that the recipe does not list are left out:
// a build that starts from the template hashes or removes them.
//
// A rename of a directory changes the change time of the directory and of its
// parent, not of the files in it. So a file counts only when the directories
// from its package root down to it are unchanged since before too.
func VerifiedSources(ctx context.Context, dir string, o *OpenedRecipe, before time.Time) ([]RecipeFile, error) {
	return verifiedSources(ctx, dir, o.recipe, before)
}

func verifiedSources(ctx context.Context, dir string, r Recipe, before time.Time) ([]RecipeFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	want := make(map[string]RecipeFile, len(r.Files))
	for _, f := range r.Files {
		want[f.Path] = f
	}
	packages := []string{"workspace"}
	roots := map[string]bool{r.Bundle.root() + "/.lake/build": true}
	for _, p := range r.Bundle.Packages {
		roots[r.Bundle.packageRoot(p)+"/.lake/build"] = true
	}
	var verified []RecipeFile
	// walk lists the verified files below d; unchanged says whether d and the
	// directories above it, up to its package root, are unchanged.
	var walk func(d string, unchanged bool) error
	walk = func(d string, unchanged bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if info, err := root.Lstat(d); err != nil {
			return err
		} else if changeTime(info).After(before) {
			unchanged = false
		}
		entries, err := fs.ReadDir(root.FS(), d)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if roots[d+"/"+name] || name == ".git" || name == ".lake-cuenca-attempt" {
				continue
			}
			p := d + "/" + name
			f, listed := want[p]
			if entry.IsDir() && !listed {
				if err := walk(p, unchanged); err != nil {
					return err
				}
				continue
			}
			if !listed || !unchanged {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if statMatches(root, p, info, f) && !changeTime(info).After(before) {
				verified = append(verified, f)
			}
		}
		return nil
	}
	for _, p := range packages {
		if _, err := root.Lstat(p); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := walk(p, true); err != nil {
			return nil, err
		}
	}
	return verified, nil
}

// WriteTemplateFiles writes the verified sources files at the top of the
// materialized tree dir, as TemplateFiles.
func WriteTemplateFiles(dir string, files []RecipeFile) error {
	data, err := json.Marshal(files)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, TemplateFiles), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if e := f.Sync(); err == nil {
		err = e
	}
	return errors.Join(err, f.Close())
}

// takeTemplateFiles reads and removes the list of a template's sources at the
// top of an existing tree. A tree without it trusts nothing.
func takeTemplateFiles(root *os.Root) (map[string]RecipeFile, error) {
	data, err := root.ReadFile(TemplateFiles)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := root.Remove(TemplateFiles); err != nil {
		return nil, err
	}
	var files []RecipeFile
	if err := json.Unmarshal(data, &files); err != nil {
		return nil, fmt.Errorf("read the template's sources: %w", err)
	}
	trusted := make(map[string]RecipeFile, len(files))
	for _, f := range files {
		trusted[f.Path] = f
	}
	return trusted, nil
}

// statMatches compares the type, mode, size and link target of a file with
// its recipe entry, without reading the file.
func statMatches(root *os.Root, p string, info fs.FileInfo, f RecipeFile) bool {
	if uint32(info.Mode().Perm()) != f.Mode {
		return false
	}
	if f.Link != "" {
		if info.Mode()&fs.ModeSymlink == 0 {
			return false
		}
		target, err := root.Readlink(p)
		return err == nil && target == f.Link
	}
	return info.Mode().IsRegular() && info.Size() == f.Size
}
