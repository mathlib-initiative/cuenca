package prep

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Freeze records the effects of a completed, isolated Lake invocation. The
// repository and Git metadata were mounted read-only. Only the dependency
// checkouts were writable. Never ask Git to interpret a project's changes.
func (o *OpenedRecipe) Freeze(ctx context.Context, destination string, out io.Writer) error {
	r := o.recipe
	if !r.Bundle.Native {
		return fmt.Errorf("expected native source")
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	old := make(map[string]RecipeFile)
	files := make([]RecipeFile, 0, len(r.Files))
	for _, f := range r.Files {
		if strings.HasPrefix(f.Path, r.Bundle.deps()) {
			old[f.Path] = f
		} else {
			files = append(files, f)
		}
	}
	var total int64
	visits := 0
	for _, pkg := range r.Bundle.Packages {
		prefix := r.Bundle.checkout(pkg)
		repo, err := root.OpenRoot(prefix)
		if err != nil {
			return err
		}
		err = fs.WalkDir(repo.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			if rel == ".git" && d.IsDir() {
				return fs.SkipDir
			}
			visits++
			if visits > 2*MaxEntries || len(files) >= MaxEntries || !sourcePath(rel) || strings.Count(rel, "/") >= maxTreeDepth {
				return fmt.Errorf("invalid or excessive dependency paths")
			}
			if excluded(rel) {
				if d.Name() == ".git" {
					return fmt.Errorf("unexpected repository %s", rel)
				}
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return fmt.Errorf("hard-linked dependency file %s", rel)
			}
			f := RecipeFile{Path: path.Join(prefix, rel), Mode: uint32(info.Mode().Perm())}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				f.Link, err = repo.Readlink(rel)
				if err != nil || !safeLink(rel, f.Link) {
					return fmt.Errorf("unsafe dependency link %s", rel)
				}
				if _, err := repo.Stat(rel); err != nil {
					return err
				}
			case info.Mode().IsRegular():
				f.Size = info.Size()
				if f.Size > MaxArchive-total {
					return fmt.Errorf("dependency outputs exceed size limit")
				}
				total += f.Size
				file, err := repo.Open(rel)
				if err != nil {
					return err
				}
				defer file.Close()
				h := sha256.New()
				if _, err := io.CopyN(h, file, f.Size); err != nil {
					return err
				}
				f.SHA256 = hex.EncodeToString(h.Sum(nil))
				if before := old[f.Path]; before.SHA256 == f.SHA256 {
					f.GitBlob = before.GitBlob
				}
			default:
				return fmt.Errorf("special dependency file %s", rel)
			}
			files = append(files, f)
			return nil
		})
		repo.Close()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", pkg.Name, err)
		}
	}
	slices.SortFunc(files, func(a, b RecipeFile) int { return strings.Compare(a.Path, b.Path) })
	r.Files = files
	if err := r.validate(); err != nil {
		return err
	}
	meta, err := json.Marshal(r)
	if err != nil || len(meta) > maxRecipeMetadata {
		return fmt.Errorf("derived metadata exceeds limit")
	}
	tw := tar.NewWriter(&limitWriter{ctx: ctx, w: out, remaining: MaxArchive})
	header := func(name string, size int64) error {
		return tw.WriteHeader(&tar.Header{Name: name, Size: size, Mode: 0600, Typeflag: tar.TypeReg})
	}
	if err := header(recipeFile, int64(len(meta))); err != nil {
		return err
	}
	if _, err := tw.Write(meta); err != nil {
		return err
	}
	for i, f := range files {
		if f.Link != "" || f.GitBlob != "" {
			continue
		}
		if err := header("overlay/"+strconv.Itoa(i), f.Size); err != nil {
			return err
		}
		file, err := root.Open(filepath.FromSlash(f.Path))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.CopyN(io.MultiWriter(tw, h), file, f.Size)
		file.Close()
		if err != nil || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
			return ErrChanged
		}
	}
	return tw.Close()
}

// DependencyDirectory returns the disk name of a verified manifest entry.
func DependencyDirectory(name string) string { return diskName(name) }
