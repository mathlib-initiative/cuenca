package inputcache

import (
	"os"

	"golang.org/x/sys/unix"
)

func reflink(out, in *os.File) bool {
	return unix.IoctlFileClone(int(out.Fd()), int(in.Fd())) == nil
}
