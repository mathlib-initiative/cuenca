package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// CacheEvidenceSnapshot preserves diagnostics, not publication authority. An
// aborted Lake process can leave no exported map even after successful jobs.
type CacheEvidenceSnapshot struct {
	Attempt      string                       `json:"attempt"`
	ResultSHA256 string                       `json:"result_sha256"`
	Files        map[string]CacheEvidenceFile `json:"files"`
	CompletedAt  time.Time                    `json:"completed_at"`
}

type CacheEvidenceFile struct {
	State  string `json:"state"` // preserved or absent
	SHA256 string `json:"sha256,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
}

func (c *Controller) preserveCacheEvidence(ctx context.Context, record *Record, machine Machine, raw json.RawMessage) error {
	a := cacheAttempt(record)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	evidence := a.CacheEvidence
	if evidence == nil {
		evidence = &CacheEvidenceSnapshot{Attempt: a.Name, ResultSHA256: digest, Files: map[string]CacheEvidenceFile{}}
		a.CacheEvidence = evidence
	} else if evidence.Attempt != a.Name || evidence.ResultSHA256 != digest {
		return errors.New("cache evidence identity differs from original result")
	}
	provider, ok := machine.(cacheMachine)
	dir := c.store.ResultPath(record.Request.RequestID, len(record.Attempts))
	for _, kind := range []string{"outputs", "profile"} {
		filename, limit, _ := cacheFile(kind)
		path := filepath.Join(dir, filename)
		if entry, exists := evidence.Files[kind]; exists {
			if entry.State == "absent" {
				continue
			}
			if entry.State != "preserved" {
				return errors.New("invalid saved cache evidence state")
			}
			st, err := os.Stat(path)
			if err != nil {
				return err
			}
			if !st.Mode().IsRegular() || st.Size() != entry.Bytes || st.Size() > limit {
				return errors.New("preserved cache evidence size differs")
			}
			actual, err := cacheDigest(path)
			if err != nil {
				return err
			}
			if actual != entry.SHA256 {
				return errors.New("preserved cache evidence digest differs")
			}
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			if !ok {
				return errors.New("head has no native cache evidence API")
			}
			fetch := func(ctx context.Context, name string, w io.Writer) error {
				return provider.CacheFile(ctx, name, kind, w)
			}
			err = c.copyStream(ctx, fetch, a.Name, dir, filename, limit, "")
			if errors.Is(err, os.ErrNotExist) {
				evidence.Files[kind] = CacheEvidenceFile{State: "absent"}
				if err = c.store.Save(*record); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return fmt.Errorf("copy %s: %w", kind, err)
			}
		} else if err != nil {
			return err
		}
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() > limit {
			return errors.New("cache evidence exceeds bounded regular file contract")
		}
		fileDigest, err := cacheDigest(path)
		if err != nil {
			return err
		}
		evidence.Files[kind] = CacheEvidenceFile{State: "preserved", SHA256: fileDigest, Bytes: st.Size()}
		if err = c.store.Save(*record); err != nil {
			return err
		}
	}
	evidence.CompletedAt = c.Now().UTC()
	return c.store.Save(*record)
}
