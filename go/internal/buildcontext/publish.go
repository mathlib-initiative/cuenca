package buildcontext

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Publish writes a workspace description after validating its roots and
// toolchain. The manager holds the use lock exclusively while materializing
// and publishing roots.
func Publish(directory string, c Description) (string, error) {
	if c.Version != FlexibleVersion {
		return "", fmt.Errorf("Publish requires a workspace description of version %d", FlexibleVersion)
	}
	base, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	for _, root := range []string{c.Workspace, c.LakeDir} {
		if root == "" || !filepath.IsLocal(root) || filepath.Clean(root) != root {
			return "", fmt.Errorf("invalid root")
		}
		path := filepath.Join(base, root)
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || actual != path {
			return "", fmt.Errorf("missing or redirected root: %s", path)
		}
		marker := filepath.Join(path, ".lake-cuenca-attempt")
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if os.IsExist(err) {
			b, e := os.ReadFile(marker)
			if e != nil || string(b) != c.AttemptID+"\n" {
				return "", fmt.Errorf("root belongs to another build")
			}
		} else if err != nil {
			return "", err
		} else {
			_, err = f.WriteString(c.AttemptID + "\n")
			f.Close()
			if err != nil {
				return "", err
			}
		}
	}
	f, err := os.CreateTemp(base, ".workspace-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if _, err := Load(f.Name()); err != nil {
		return "", err
	}
	filename := filepath.Join(base, Filename)
	if err := os.Rename(f.Name(), filename); err != nil {
		return "", err
	}
	return filename, nil
}
