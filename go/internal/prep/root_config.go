package prep

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
)

// A removed library can leave importable .olean files in a template. Keep
// TOML templates across ordinary source edits. A Lean configuration can read
// any source file, and a linked configuration can refer to another file, so
// in those cases require identical sources. Dependencies have their own key.
func rootConfiguration(r Recipe) string {
	root := r.Bundle.root()
	var files []RecipeFile
	var pin Repository
	for _, f := range r.Files {
		if f.Path == root+"/lakefile.lean" || f.Path == root+"/lakefile.toml" && f.Link != "" {
			// A Lean configuration can also inspect the root checkout.
			for _, base := range r.Bases {
				if base.Prefix == pinnedRoot {
					pin = base
					break
				}
			}
			files = nil
			for _, entry := range r.Files {
				if prefix, _, _ := packagePath(entry.Path, r.Bundle); prefix == "workspace" {
					files = append(files, entry)
				}
			}
			break
		}
		if f.Path == root+"/lakefile.toml" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return ""
	}
	for i := range files {
		files[i].GitBlob = "" // A pinned file and an overlay can have the same bytes.
	}
	slices.SortFunc(files, func(a, b RecipeFile) int { return strings.Compare(a.Path, b.Path) })
	data, err := json.Marshal(struct {
		Root  string
		Pin   Repository
		Files []RecipeFile
	}{root, pin, files})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
