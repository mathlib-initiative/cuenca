package workspace

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

func TestSelectMaterializerAcceptsOnlyGitRecipes(t *testing.T) {
	mirrors := filepath.Join(t.TempDir(), "git-mirrors")
	for name, tc := range map[string]struct{ format, mirrors, refused string }{
		"no format":              {"", mirrors, "unsupported source format"},
		"an unknown format name": {"unknown-v1", mirrors, "unsupported source format"},
		"an unknown format":      {"git-recipe-v1", mirrors, "unsupported source format"},
		"relative mirrors":       {prep.RecipeFormat, "git-mirrors", "must be absolute"},
		"no mirrors":             {prep.RecipeFormat, "", "must be absolute"},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := SelectMaterializer(tc.format, tc.mirrors, true)
			if m != nil || err == nil || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("materializer %v, error %v; want a refusal with %q", m != nil, err, tc.refused)
			}
		})
	}
	m, err := SelectMaterializer(prep.RecipeFormat, mirrors, true)
	if err != nil || m == nil {
		t.Fatalf("git recipes refused: %v", err)
	}
	// The materializer refuses a source of another format before it reads anything.
	_, err = m(t.Context(), Spec{Source: Source{Format: "unknown-v1", Location: filepath.Join(t.TempDir(), "absent")}}, filepath.Join(t.TempDir(), "work"))
	if err == nil || !strings.Contains(err.Error(), "unsupported recipe source format") {
		t.Fatalf("a source of another format: %v", err)
	}
}
