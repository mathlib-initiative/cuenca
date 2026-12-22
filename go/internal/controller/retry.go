package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
)

// Retry maps. When a trusted native publishing request gets another attempt
// after an infrastructure failure (decide, retryable), placement asks the
// cache service for the rows that it learned from the early uploads of the
// previous attempt (RetryMaps), checks them, keeps them in the request's
// store and pins their digest in the new attempt before its first send. send
// stores the file on the head as a source object, as a patch is stored, and
// the spec names only the digest. The head imports the rows into its build's
// isolated view (buildcontext); anything missing or wrong is a cache miss.
// A clean build, a patch build and a session build never get one.

// retryMapFor pins the retry map of next, the attempt that placement is
// about to add to record, or returns "".
func (c *Controller) retryMapFor(ctx context.Context, record Record, next Attempt) string {
	maps, ok := c.exports.(RetryMaps)
	n := len(record.Attempts)
	if !ok || n == 0 || !next.Publish || !next.NativeCache || !next.WorkerCache || record.Request.CleanProject || !record.Request.Publishes() {
		return ""
	}
	prev := record.Attempts[n-1]
	if !retryable(prev) || !prev.Publish || prev.CacheKey != next.CacheKey || prev.ToolchainSHA256 != next.ToolchainSHA256 {
		return ""
	}
	b := retrymap.Binding{RequestID: record.Request.RequestID, Attempt: prev.Name, Project: record.Request.Project,
		CacheKey: next.CacheKey, ToolchainSHA256: next.ToolchainSHA256, SourceSHA256: record.SourceSHA256}
	if !b.Valid() {
		return ""
	}
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	data, err := maps.RetryMap(limit, b)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("retry map unavailable", "attempt", next.Name, "error", err)
		}
		return ""
	}
	m, err := retrymap.Decode(data)
	got := m.Binding
	got.CatalogGeneration = ""
	if err != nil || got != b || len(m.Rows) == 0 {
		c.log.Warn("retry map refused", "attempt", next.Name)
		return ""
	}
	path := c.store.RetryMapPath(record.Request.RequestID, n+1)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		c.log.Warn("store a retry map", "attempt", next.Name, "error", err)
		return ""
	}
	if err := writeFile(path, data); err != nil {
		c.log.Warn("store a retry map", "attempt", next.Name, "error", err)
		return ""
	}
	sum := sha256.Sum256(data)
	c.log.Info("retry map pinned", "attempt", next.Name, "from", prev.Name, "rows", len(m.Rows))
	return hex.EncodeToString(sum[:])
}

// stageRetryMap stores the current attempt's pinned retry map on its
// machine. A failure only costs the attempt its retry map.
func (c *Controller) stageRetryMap(ctx context.Context, machine Machine, record Record) {
	a := record.Attempts[len(record.Attempts)-1]
	if a.RetryMapSHA256 == "" || machine == nil {
		return
	}
	limit, stop := context.WithTimeout(ctx, callLimit)
	defer stop()
	held, err := machine.HasSource(limit, a.RetryMapSHA256)
	if err == nil && !held {
		err = machine.UploadSource(limit, a.RetryMapSHA256, c.store.RetryMapPath(record.Request.RequestID, len(record.Attempts)))
	}
	if err != nil {
		c.log.Warn("stage the retry map", "attempt", a.Name, "machine", a.Machine, "error", err)
	}
}
