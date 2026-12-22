package worker

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"

	"golang.org/x/sync/errgroup"
)

// inputCacheRestoreConcurrency bounds the restores of one lookup request. It
// equals the stub's per-job transfer limit, which uploads use already.
const inputCacheRestoreConcurrency = 8

func (s *Server) openInputCache(description buildcontext.Description) error {
	c := s.cfg
	if c.InputCacheDir == "" {
		if c.InputCacheMaxBytes != 0 || c.InputCacheMaxEntries != 0 || c.InputCacheMinFreeBytes != 0 {
			return fmt.Errorf("input cache limits require a cache directory")
		}
		return nil
	}
	if c.InputCacheMaxBytes <= 0 || c.InputCacheMaxEntries <= 0 || c.InputCacheMinFreeBytes < 0 {
		return fmt.Errorf("invalid input cache limits")
	}
	if c.Executor.Mode != "offline" || c.HeadWorker || description.CacheKey == "" {
		return fmt.Errorf("persistent worker inputs require an offline remote worker with a pinned environment")
	}
	if !filepath.IsAbs(c.InputCacheDir) || filepath.Clean(c.InputCacheDir) != c.InputCacheDir {
		return fmt.Errorf("input cache requires an absolute clean path")
	}
	for _, root := range []string{c.Workspace, c.LakeDir, c.ToolchainRoot, c.CacheOutboxDir, c.Executor.RootFS} {
		if root != "" && (beneath(root, c.InputCacheDir) || beneath(c.InputCacheDir, root)) {
			return fmt.Errorf("input cache overlaps workspace, toolchain or outbox")
		}
	}
	if err := os.MkdirAll(c.InputCacheDir, 0700); err != nil {
		s.log.Warn("input cache disabled", "error", err)
		return nil
	}
	actual, err := filepath.EvalSymlinks(c.InputCacheDir)
	if err != nil || actual != c.InputCacheDir {
		return fmt.Errorf("input cache path must not contain symlinks")
	}
	store, err := inputcache.Open(c.InputCacheDir, inputcache.Limits{MaxBytes: c.InputCacheMaxBytes, MaxEntries: c.InputCacheMaxEntries, MinFreeBytes: uint64(c.InputCacheMinFreeBytes)})
	if err != nil {
		s.log.Warn("input cache disabled", "error", err)
		return nil
	}
	s.inputCache = store
	return nil
}

// The head supplies identities only for this job's missing inputs. Nothing in
// this endpoint selects a build target or changes Lake's validity decision.
func (s *Server) handleInputCache(w http.ResponseWriter, r *http.Request) {
	if err := s.checkAttempt(r.Header.Get(attemptid.Header)); err != nil {
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if s.cfg.HeadWorker {
		http.NotFound(w, r)
		return
	}
	var request inputcache.LookupRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, inputcache.MaxLookupBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid input cache request", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF || len(request.Inputs) > inputcache.MaxLookupInputs {
		http.Error(w, "input cache request exceeds bounds", http.StatusBadRequest)
		return
	}
	if s.inputCache == nil && !request.VerifyWorkspace {
		http.NotFound(w, r)
		return
	}
	seen := map[string]bool{}
	for _, d := range request.Inputs {
		if err := d.Validate(); err != nil || seen[d.Path] {
			http.Error(w, "invalid or duplicate input identity", http.StatusBadRequest)
			return
		}
		if _, err := resolveUnderLakeDir(s.cfg.LakeDir, d.Path); err != nil {
			http.Error(w, "invalid input path", http.StatusBadRequest)
			return
		}
		seen[d.Path] = true
	}
	// Each restore copies and re-hashes one object. Paths are distinct, so
	// restores are independent; the reply keeps the request order. A lookup
	// restores only: it joins a transfer of the same input in progress, and a
	// miss reserves nothing for a later upload.
	started := time.Now()
	hit := make([]bool, len(request.Inputs))
	workspace := make([]bool, len(request.Inputs))
	var group errgroup.Group
	group.SetLimit(inputCacheRestoreConcurrency)
	for i, d := range request.Inputs {
		group.Go(func() error {
			_, origin, err := s.installOrVerify(r.Context(), d, nil, request.VerifyWorkspace)
			workspace[i] = origin == originWorkspace
			hit[i] = err == nil
			return nil
		})
	}
	_ = group.Wait()
	if r.Context().Err() != nil {
		return
	}
	response := inputcache.LookupResponse{Version: inputcache.Version, Hits: []string{}}
	for i, d := range request.Inputs {
		if hit[i] {
			response.Hits = append(response.Hits, d.Path)
			response.Bytes += d.Size
			if workspace[i] {
				response.WorkspaceHits++
				response.WorkspaceBytes += d.Size
			}
		}
	}
	s.inputCacheHits.Add(int64(len(response.Hits) - response.WorkspaceHits))
	s.inputCacheHitBytes.Add(response.Bytes - response.WorkspaceBytes)
	s.log.Info("input cache lookup", "requested", len(request.Inputs), "hits", len(response.Hits)-response.WorkspaceHits, "workspace_hits", response.WorkspaceHits, "bytes", response.Bytes-response.WorkspaceBytes, "restore_s", time.Since(started).Seconds())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}
