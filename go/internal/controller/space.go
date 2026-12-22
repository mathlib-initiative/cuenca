package controller

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"golang.org/x/sys/unix"
)

// The free space of the store's filesystem (the control volume). The
// controller runs the free-space loop of package diskspace on it, with the
// target of every Cuenca filesystem (diskspace.Target). Its one source is
// the runtime logs of ended requests: below the target, the loop removes the
// oldest first, also before the end of the request retention. The rest of the
// store is the state of requests and is not removed for space. Submit
// refuses a new request below Config.ReserveBytes, which is below the
// target (the installer checks it), so the loop removes logs before the
// controller refuses work.

// runtimeLogsFile is the name of the runtime logs in the result files of an
// attempt.
const runtimeLogsFile = "runtime-logs.tar"

// runtimeLogs gives the runtime logs of the store's ended requests to the
// free-space loop. One window is the whole store, so the loop removes the
// logs in the order of their copy, the oldest first. A request that has not
// ended keeps its logs: the controller can still copy them. An ended request
// writes no file, so a removal needs no lock; a request that expires during
// a pass gives zero bytes.
type runtimeLogs struct {
	root   string
	window []runtimeLog
}

type runtimeLog struct {
	path  string
	bytes int64
}

func (r *runtimeLogs) Window() diskspace.Window {
	r.window = r.window[:0]
	requests := filepath.Join(r.root, "requests")
	shards, err := os.ReadDir(requests)
	if err != nil {
		return diskspace.Window{Skip: "store_unavailable"}
	}
	var w diskspace.Window
	for _, shard := range shards {
		if !shard.IsDir() || strings.HasPrefix(shard.Name(), ".") {
			continue
		}
		entries, _ := os.ReadDir(filepath.Join(requests, shard.Name()))
		for _, e := range entries {
			if !requestName.MatchString(e.Name()) {
				continue
			}
			attempts, _ := os.ReadDir(filepath.Join(requests, shard.Name(), e.Name(), "attempts"))
			if len(attempts) == 0 {
				continue
			}
			_, err := os.Lstat(filepath.Join(r.root, "active", e.Name()))
			active := err == nil
			for _, a := range attempts {
				path := filepath.Join(requests, shard.Name(), e.Name(), "attempts", a.Name(), runtimeLogsFile)
				var st unix.Stat_t
				if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
					continue
				}
				if active {
					w.Kept++
					continue
				}
				w.Candidates = append(w.Candidates, diskspace.Candidate{Time: time.Unix(0, st.Mtim.Nano()), Ref: len(r.window)})
				r.window = append(r.window, runtimeLog{path, st.Blocks * 512})
			}
		}
	}
	return w
}

func (r *runtimeLogs) Remove(c diskspace.Candidate) (int64, string) {
	f := r.window[c.Ref]
	if err := os.Remove(f.path); err != nil {
		if os.IsNotExist(err) {
			return 0, ""
		}
		return 0, "remove_failed"
	}
	return f.bytes, ""
}

// ControlView is the disk state of the controller's machine.
type ControlView struct {
	// Disk is the free-space loop of the store's filesystem.
	Disk diskspace.Status `json:"disk"`
	// ReserveBytes is the free space of the store's filesystem below which
	// Submit refuses a new request.
	ReserveBytes uint64 `json:"reserve_bytes"`
	// EvidenceBytes is the size of the output maps that the store keeps as
	// cache evidence (lake-outputs.jsonl), measured at each expiry. The store
	// removes them with their requests, not for space.
	EvidenceBytes int64 `json:"evidence_bytes"`
	// SystemFreeBytes and SystemTotalBytes describe the root filesystem.
	SystemFreeBytes  uint64 `json:"system_free_bytes"`
	SystemTotalBytes uint64 `json:"system_total_bytes"`
	// Cache is the last status report of the cache service, which keeps its
	// state on the same filesystem. It is absent before the first report.
	Cache *CacheReport `json:"cache,omitempty"`
}

// CacheReport is the last status report of the cache service
// (POST /v1/cache-status): the service's own JSON document, which the
// controller keeps as it came, and the time when it came.
type CacheReport struct {
	ReportedAt time.Time       `json:"reported_at"`
	Status     json.RawMessage `json:"status"`
}

// MaxCacheReportBytes bounds one status report of the cache service.
// Reports include accepted map sizes for each project and toolchain.
const MaxCacheReportBytes = 1 << 20

// SetCacheStatus keeps a status report of the cache service.
func (c *Controller) SetCacheStatus(p Principal, status json.RawMessage) error {
	if !p.CachePublisher {
		return ErrForbidden
	}
	if len(status) > MaxCacheReportBytes || !json.Valid(status) {
		return fmt.Errorf("%w: the cache status is not a bounded JSON document", ErrRefused)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cacheReport = &CacheReport{ReportedAt: c.Now().UTC(), Status: slices.Clone(status)}
	return nil
}

// measureEvidence measures the cache evidence of the store (expire calls
// it).
func (c *Controller) measureEvidence() error {
	files, err := filepath.Glob(filepath.Join(c.store.root, "requests", "*", "*", "attempts", "*", outputsFile))
	if err != nil {
		return err
	}
	var bytes int64
	for _, path := range files {
		if info, err := os.Lstat(path); err == nil {
			bytes += info.Size()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evidenceBytes = bytes
	return nil
}

// control reads the disk state of the controller's machine.
func (c *Controller) control() ControlView {
	v := ControlView{Disk: c.disk.Status(), ReserveBytes: c.config.ReserveBytes}
	if free, total, err := diskspace.Measure("/"); err == nil {
		v.SystemFreeBytes, v.SystemTotalBytes = free, total
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v.EvidenceBytes, v.Cache = c.evidenceBytes, c.cacheReport
	return v
}
