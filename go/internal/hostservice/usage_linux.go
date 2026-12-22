package hostservice

import (
	"bufio"
	"io"
	"os"
	"strconv"
	"strings"
)

// readUsage fills the whole-machine load and memory from /proc. A value that
// cannot be read stays nil.
func readUsage(u *HostUsage) {
	u.Load1 = readLoad1("/proc/loadavg")
	u.MemoryTotalBytes, u.MemoryAvailableBytes = readMeminfo("/proc/meminfo")
}

func readLoad1(path string) *float64 {
	b, err := readSmall(path)
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return nil
	}
	load, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || load < 0 {
		return nil
	}
	return &load
}

func readMeminfo(path string) (total, available *uint64) {
	b, err := readSmall(path)
	if err != nil {
		return nil, nil
	}
	scanner := bufio.NewScanner(strings.NewReader(string(b)))
	for scanner.Scan() {
		key, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok || (key != "MemTotal" && key != "MemAvailable") {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			continue
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || kib > 1<<53 {
			continue
		}
		bytes := kib << 10
		if key == "MemTotal" {
			total = &bytes
		} else {
			available = &bytes
		}
	}
	return total, available
}

func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 64<<10))
}
