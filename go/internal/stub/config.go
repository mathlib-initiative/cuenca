package stub

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/execution"
)

// ResolveConfig fixes deployment roots and the host environment at startup.
// Calling it again on a resolved config does not read mutable process state.
func ResolveConfig(cfg Config) (Config, error) {
	if cfg.Workspace == "" {
		if cfg.Execution != nil {
			cfg.Workspace = cfg.Execution.Directory()
		} else {
			cfg.Workspace = os.Getenv("LAKE_DIST_HEAD_WORKSPACE")
			if cfg.Workspace == "" {
				var err error
				cfg.Workspace, err = os.Getwd()
				if err != nil {
					return cfg, err
				}
			}
		}
	}
	var err error
	cfg.Workspace, err = filepath.Abs(cfg.Workspace)
	if err != nil {
		return cfg, err
	}
	cfg.Workspace = canonicalize(cfg.Workspace)
	if cfg.LakeDir == "" {
		if cfg.Execution == nil {
			cfg.LakeDir = os.Getenv("LAKE_DIST_HEAD_LAKE_DIR")
		}
		if cfg.LakeDir == "" {
			cfg.LakeDir = filepath.Join(cfg.Workspace, ".lake")
		}
	}
	cfg.LakeDir, err = filepath.Abs(cfg.LakeDir)
	if err != nil {
		return cfg, err
	}
	cfg.LakeDir = canonicalize(cfg.LakeDir)
	if cfg.Execution == nil {
		cfg.Execution, err = execution.NewContext(cfg.Workspace, nil)
		if err != nil {
			return cfg, err
		}
	}
	if cfg.Execution.Directory() != cfg.Workspace {
		return cfg, fmt.Errorf("execution directory must match the head workspace")
	}
	return cfg, nil
}
