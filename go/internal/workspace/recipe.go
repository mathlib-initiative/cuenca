package workspace

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// SelectMaterializer returns the materializer of a workspace manager. The one
// source format is prep.RecipeFormat; the caller names it so that a manager
// configured for another format fails at its start, not at its first source.
// mirrors is the absolute directory of the manager's Git mirrors. publicOnly
// is for a manager that takes recipes from other machines (PublicGitRecipe).
func SelectMaterializer(format, mirrors string, publicOnly bool) (Materialize, error) {
	if format != prep.RecipeFormat {
		return nil, fmt.Errorf("unsupported source format %q; only %s is supported", format, prep.RecipeFormat)
	}
	if !filepath.IsAbs(mirrors) {
		return nil, fmt.Errorf("the Git mirrors directory must be absolute")
	}
	if publicOnly {
		return PublicGitRecipe(mirrors), nil
	}
	return GitRecipe(mirrors), nil
}

// GitRecipe materializes a recipe from the Git mirrors under mirrors. The
// mirrors belong to no build: Release removes the private workspace, and
// the mirrors stay until the operator removes them. The recipe comes from this
// machine's operator, so its Git origins can be private or local.
func GitRecipe(mirrors string) Materialize { return gitRecipe(mirrors, prep.MaterializeRecipe) }

// PublicGitRecipe is GitRecipe for recipes that another machine sent: only
// public GitHub origins are fetched.
func PublicGitRecipe(mirrors string) Materialize {
	return gitRecipe(mirrors, prep.MaterializePublicRecipe)
}

func gitRecipe(mirrors string, materialize func(ctx context.Context, input io.Reader, digest, destination, toolchainRoot, mirrors string) (buildcontext.Description, error)) Materialize {
	return func(ctx context.Context, r Spec, destination string) (buildcontext.Description, error) {
		if r.Source.Format != prep.RecipeFormat {
			return buildcontext.Description{}, fmt.Errorf("unsupported recipe source format")
		}
		f, err := os.Open(r.Source.Location)
		if err != nil {
			return buildcontext.Description{}, err
		}
		defer f.Close()
		return materialize(ctx, f, r.Source.SHA256, destination, r.ToolchainRoot, mirrors)
	}
}
