package prep

import (
	"io/fs"
	"syscall"
	"time"
)

// changeTime returns the time of the last change to the file's inode. A
// program that restores old timestamps (tar) can set the modification time,
// but not this time.
func changeTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	return info.ModTime()
}
