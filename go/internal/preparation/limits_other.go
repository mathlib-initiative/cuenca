//go:build !linux

package preparation

import (
	"errors"
	"os"
	"os/exec"
)

func preparationGroup(string) (*os.File, error) {
	return nil, errors.New("offline preparation requires Linux cgroup v2")
}

func setPreparationGroup(*exec.Cmd, *os.File) {}
