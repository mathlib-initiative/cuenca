//go:build !linux

package hostservice

// readUsage leaves load and memory unknown outside Linux.
func readUsage(*HostUsage) {}
