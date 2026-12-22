package preparation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// systemd delegates the host unit and puts the supervisor in a separate
// leaf. Bound each preparation within the host's existing aggregate limits.
func preparationGroup(parent string) (*os.File, error) {
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory +pids"), 0); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "prepare-")
	if err != nil {
		return nil, err
	}
	for name, value := range map[string]string{
		"memory.max":       strconv.FormatInt(4<<30, 10),
		"memory.oom.group": "1",
		"pids.max":         "512",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0); err != nil {
			os.Remove(dir)
			return nil, err
		}
	}
	group, err := os.Open(dir)
	if err != nil {
		os.Remove(dir)
	}
	return group, err
}

// Start Bubblewrap inside the group so even its first child has the limits.
func setPreparationGroup(cmd *exec.Cmd, group *os.File) {
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(group.Fd())}
}
