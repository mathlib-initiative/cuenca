package stub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/inputdigest"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
)

var errInputIdentity = errors.New("authoritative input identity unavailable")

// reuseInputs operates only on the current bounded missing page. The worker
// never chooses which bytes belong to a head path.
func (j *job) reuseInputs() error {
	j.inputDescriptors = nil
	if len(j.verifyExisting) == 0 {
		return nil
	}
	start := time.Now()
	defer func() { j.tInputCache += time.Since(start).Seconds() }()
	var eligible []string
	seen := map[string]bool{}
	for _, path := range j.preMissing {
		if j.verifyExisting[path] && inputcache.Eligible(path) && !seen[path] {
			seen[path] = true
			eligible = append(eligible, path)
		}
	}
	// Each verified page must fit Resolve. Never fall back to an unverified transfer.
	if len(eligible) > missing.MaxPaths {
		return errors.Join(errInputIdentity, fmt.Errorf("oversize identity page"))
	}
	if len(eligible) == 0 {
		return nil
	}
	descriptors, err := inputdigest.Resolve(j.ctx, j.headRoots.LakeHome, eligible)
	if err != nil {
		return errors.Join(errInputIdentity, err)
	}

	j.inputDescriptors = make(map[string]inputcache.Descriptor, len(descriptors))
	for _, d := range descriptors {
		j.inputDescriptors[filepath.Join(j.headRoots.LakeHome, d.Path)] = d
	}
	hits := map[string]bool{}
	var hitCount int
	var hitBytes int64
	for offset := 0; offset < len(descriptors); {
		end, size := offset, 0
		for end < len(descriptors) && end-offset < inputcache.MaxLookupInputs {
			n := len(descriptors[end].Path)*6 + 160 // JSON escaping worst case
			if n > inputcache.MaxLookupBytes-64 {
				return fmt.Errorf("input cache path exceeds lookup bounds")
			}
			if size+n > inputcache.MaxLookupBytes-64 {
				break
			}
			size += n
			end++
		}
		batch := descriptors[offset:end]
		data, err := json.Marshal(inputcache.LookupRequest{Inputs: batch, VerifyWorkspace: true})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(j.ctx, http.MethodPost, strings.TrimRight(j.assign.BlobAddress, "/")+"/input-cache", bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set(attemptid.Header, j.cfg.AttemptID)
		req.Header.Set("Content-Type", "application/json")
		resp, err := j.blobClient.Do(req)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, inputcache.MaxLookupBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode != http.StatusOK || len(body) > inputcache.MaxLookupBytes {
			return fmt.Errorf("input cache lookup status %d or oversized reply", resp.StatusCode)
		}
		var reply inputcache.LookupResponse
		if err := json.Unmarshal(body, &reply); err != nil {
			return err
		}
		if reply.Version != inputcache.Version || len(reply.Hits) > len(batch) {
			return fmt.Errorf("invalid input cache capability/reply")
		}
		allowed := make(map[string]int64, len(batch))
		for _, d := range batch {
			allowed[d.Path] = d.Size
		}
		var total int64
		for _, path := range reply.Hits {
			size, ok := allowed[path]
			if !ok || hits[path] {
				return fmt.Errorf("input cache returned unrequested or duplicate path")
			}
			hits[path] = true
			total += size
		}
		if total != reply.Bytes || reply.WorkspaceHits < 0 || reply.WorkspaceHits > len(reply.Hits) || reply.WorkspaceBytes < 0 || reply.WorkspaceBytes > total {
			return fmt.Errorf("input cache hit byte count differs")
		}
		hitCount += len(reply.Hits) - reply.WorkspaceHits
		hitBytes += total - reply.WorkspaceBytes
		offset = end
	}
	remaining := j.preMissing[:0]
	for _, path := range j.preMissing {
		rel, err := relUnderLakeDir(path, j.headRoots.LakeHome)
		if err != nil || !hits[rel] {
			remaining = append(remaining, path)
		}
	}
	j.preMissing = remaining
	j.inputCacheHits += hitCount
	j.inputCacheBytes += hitBytes
	return nil
}
