//go:build !linux

package inputcache

import "os"

func reflink(out, in *os.File) bool { return false }
