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
	"reflect"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// CleanupReconciliation records later cleanup without changing the build result.
type CleanupReconciliation struct {
	Attempt      string    `json:"attempt"`
	ResultSHA256 string    `json:"result_sha256"`
	HeadHandle   string    `json:"head_handle"`
	Workers      []string  `json:"workers"`
	VerifiedAt   time.Time `json:"verified_at"`
}

// CacheFinalization is durable authority for the separate trusted publisher.
// The compiler outcome is immutable while publication can be retried.
type CacheFinalization struct {
	FixedToolchain bool `json:"fixed_toolchain,omitempty"`

	CleanupReconciliation *CleanupReconciliation `json:"cleanup_reconciliation,omitempty"`
	RequestID             string                 `json:"request_id"`
	Project               string                 `json:"project"`
	Toolchain             string                 `json:"toolchain"`
	CleanProject          bool                   `json:"clean_project,omitempty"`
	// Commit is the request's commit, whose pinned source a host verified.
	// It is the revision authority of the publication.
	Commit          string   `json:"commit,omitempty"`
	Attempt         string   `json:"attempt"`
	Machine         string   `json:"machine"`
	Workers         []string `json:"workers"`
	SourceSHA256    string   `json:"source_sha256"`
	CacheKey        string   `json:"cache_key"`
	ToolchainSHA256 string   `json:"toolchain_sha256"`
	OutputsSHA256   string   `json:"outputs_sha256"`
	ProfileSHA256   string   `json:"profile_sha256"`
	// State is pending, published, or refused: the cache service can never
	// publish it, and the attempt is released without publication.
	State  string          `json:"state"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result"`
	Ack    *CacheAck       `json:"ack,omitempty"`
}

type CacheAck struct {
	Attempt                string `json:"attempt"`
	SourceSHA256           string `json:"source_sha256"`
	CacheKey               string `json:"cache_key"`
	OutputsSHA256          string `json:"outputs_sha256"`
	ProfileSHA256          string `json:"profile_sha256"`
	Status                 string `json:"status"`
	AcceptedMapSHA256      string `json:"accepted_map_sha256,omitempty"`
	PublicationSHA256      string `json:"publication_sha256,omitempty"`
	PublishedProfileSHA256 string `json:"published_profile_sha256,omitempty"`
	// AcceptedArtifacts is the count of distinct artifacts that the accepted
	// map of a publication names. Only a published acknowledgment has it.
	AcceptedArtifacts *int   `json:"accepted_artifacts,omitempty"`
	Error             string `json:"error,omitempty"`
}

// cacheMachine is the native cache evidence API of a machine. A machine
// without it cannot prepare a native cache publication.
type cacheMachine interface {
	CacheFile(context.Context, string, string, io.Writer) error
}

// outputsFile is the output map of an attempt in its result files.
const outputsFile = "lake-outputs.jsonl"

func cacheFile(kind string) (string, int64, error) {
	switch kind {
	case "result":
		return "result.json", 1 << 20, nil
	case "outputs":
		return outputsFile, 128 << 20, nil
	case "profile":
		return "lake-cache-profile.json", 1 << 20, nil
	default:
		return "", 0, os.ErrNotExist
	}
}

func cacheDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Controller) prepareCache(ctx context.Context, record *Record, machine Machine, raw json.RawMessage, result buildrun.Result) error {
	a := cacheAttempt(record)
	// Keep the compiler outcome visible if cache evidence needs repair. Do not
	// turn a publication problem into another compiler attempt.
	if !record.Terminal() {
		record.State = StateFinalizing
	}
	a.Result = append(json.RawMessage{}, raw...)
	eligible := result.BuildExitCode != nil && ((result.State == StateSucceeded && *result.BuildExitCode == 0) || (result.State == StateFailed && result.Failure == buildrun.FailureBuild && *result.BuildExitCode != 0))
	if !result.HeadRetained || !eligible {
		return c.cachePreparationError(record, "native attempt lacks a valid compiler outcome, cleanup or retained head")
	}
	if !result.Cleanup {
		if err := c.reconcileNativeCleanup(ctx, record, machine, raw, result); err != nil {
			return c.cachePreparationError(record, "native cleanup reconciliation: "+err.Error())
		}
	}
	provider, ok := machine.(cacheMachine)
	if !ok {
		return c.cachePreparationError(record, "head has no native cache evidence API")
	}
	dir := c.store.ResultPath(record.Request.RequestID, len(record.Attempts))
	hashes := map[string]string{}
	for _, kind := range []string{"outputs", "profile"} {
		file, limit, _ := cacheFile(kind)
		path := filepath.Join(dir, file)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			fetch := func(ctx context.Context, name string, w io.Writer) error {
				return provider.CacheFile(ctx, name, kind, w)
			}
			if err := c.copyStream(ctx, fetch, a.Name, dir, file, limit, ""); err != nil {
				if kind == "outputs" && result.State == StateFailed && errors.Is(err, os.ErrNotExist) {
					// Early Lake failures can have no output map; there is nothing to publish.
					return c.finishCache(record, raw, result)
				}
				return c.cachePreparationError(record, "copy native "+kind+": "+err.Error())
			}
		}
		digest, err := cacheDigest(path)
		if err != nil {
			return c.cachePreparationError(record, "read native "+kind+": "+err.Error())
		}
		hashes[kind] = digest
	}
	// Profile validation binds the evidence to the accepted environment. Paths
	// remain evidence; the controller never opens a path named by a build.
	data, err := os.ReadFile(filepath.Join(dir, "lake-cache-profile.json"))
	if err != nil {
		return c.cachePreparationError(record, "read native profile: "+err.Error())
	}
	var profile buildcontext.CacheProfile
	if err = json.Unmarshal(data, &profile); err != nil {
		return c.cachePreparationError(record, "invalid native cache profile")
	}
	if err = profile.Validate(); err != nil || profile.CacheKey != a.CacheKey {
		return c.cachePreparationError(record, "native cache profile environment differs")
	}
	record.Cache = &CacheFinalization{CleanupReconciliation: a.CleanupReconciliation, RequestID: record.Request.RequestID, Project: record.Request.Project, Toolchain: record.Toolchain, FixedToolchain: record.FixedToolchain, CleanProject: record.Request.CleanProject, Commit: verifiedCommit(*record),
		Attempt: a.Name, Machine: a.Machine, Workers: append([]string{}, a.Workers...), SourceSHA256: record.SourceSHA256,
		CacheKey: a.CacheKey, ToolchainSHA256: a.ToolchainSHA256, OutputsSHA256: hashes["outputs"], ProfileSHA256: hashes["profile"], State: "pending", Result: append(json.RawMessage{}, raw...)}
	a.CachePreparationPending = false
	a.CachePreparationError = ""
	if a.CachePublicationDeadline.IsZero() {
		a.CachePublicationDeadline = c.Now().UTC().Add(time.Duration(c.config.CachePublicationWaitSeconds) * time.Second)
	}
	if !record.Terminal() {
		record.Error = ""
	}
	return c.store.Save(*record)
}

func (c *Controller) cachePreparationError(record *Record, text string) error {
	if a := cacheAttempt(record); a != nil {
		a.CachePreparationError = text
	}
	if !record.Terminal() {
		record.Error = text
	}
	return c.store.Save(*record)
}

func (c *Controller) finishCache(record *Record, raw json.RawMessage, result buildrun.Result) error {
	a := cacheAttempt(record)
	if !record.Terminal() {
		a.Outcome, a.Failure, a.Reason, a.Error, a.Result, a.Ended = result.State, result.Failure, result.Reason, result.Error+a.ResultFilesNote, raw, c.Now().UTC()
	}
	if err := c.queueRelease(*a, !result.Cleanup); err != nil {
		return err
	}
	a.CacheReleaseQueued = true
	a.CachePreparationPending = false
	a.CachePreparationError = ""
	if record.Cache == nil || record.Cache.State == "refused" {
		// Nothing to publish (for example a failed build without an output
		// map, or a publication that the cache service refused): the
		// workers' outbox copies of this attempt are released by the
		// controller, as for every other end without publication.
		if err := c.queueOutboxRelease(*record, *a); err != nil {
			return err
		}
	}
	if record.Terminal() {
		return c.store.Save(*record)
	}
	return c.decide(record)
}

// CachePage is one batch in request sequence order. Next is zero at the
// end of a pass. A retryable job stays pending for the next pass.
type CachePage struct {
	Jobs []CacheFinalization `json:"jobs"`
	Next uint64              `json:"next"`
}

// Keep the normal page small. Allow one large job on its own: the 1 MiB
// attempt result can grow up to sixfold with JSON escaping.
const (
	CachePageBytes = 8 << 20
	CachePageJobs  = 128
)

// CacheFinalizations returns pending jobs after the last sequence of the previous page.
func (c *Controller) CacheFinalizations(p Principal, after uint64) (CachePage, error) {
	if !p.CachePublisher {
		return CachePage{}, ErrForbidden
	}
	active, _, err := c.store.PendingCaches()
	if err != nil {
		return CachePage{}, err
	}
	return pendingPage(active, p, after)
}

func pendingPage(active []Record, p Principal, after uint64) (CachePage, error) {
	page := CachePage{Jobs: []CacheFinalization{}}
	var last uint64
	size := 0
	for _, r := range active {
		if r.Sequence <= after || r.Cache == nil || r.Cache.State != "pending" || !p.allows(p.Projects, r.Request.Project) {
			continue
		}
		raw, err := json.Marshal(r.Cache)
		if err != nil {
			return CachePage{}, err
		}
		size += len(raw) + 1
		if len(page.Jobs) == CachePageJobs || len(page.Jobs) > 0 && size > 1<<20 {
			page.Next = last
			break
		}
		page.Jobs = append(page.Jobs, *r.Cache)
		last = r.Sequence
	}
	return page, nil
}

func (c *Controller) CacheEvidence(p Principal, name, kind string, w io.Writer) error {
	if !p.CachePublisher {
		return ErrForbidden
	}
	record, err := c.read(p, name)
	if err != nil {
		return err
	}
	if record.Cache == nil {
		return os.ErrNotExist
	}
	file, _, err := cacheFile(kind)
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(c.store.ResultPath(name, len(record.Attempts)), file))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (c *Controller) AckCache(p Principal, name string, ack CacheAck) (Record, error) {
	if !p.CachePublisher {
		return Record{}, ErrForbidden
	}
	if !requestName.MatchString(name) {
		return Record{}, os.ErrNotExist
	}
	defer c.lock(name)()
	record, err := c.read(p, name)
	if err != nil {
		return record, err
	}
	job := record.Cache
	if job == nil || ack.Attempt != job.Attempt || ack.SourceSHA256 != job.SourceSHA256 || ack.CacheKey != job.CacheKey ||
		ack.OutputsSHA256 != job.OutputsSHA256 || ack.ProfileSHA256 != job.ProfileSHA256 {
		return record, ErrConflict
	}
	if job.State != "pending" {
		if reflect.DeepEqual(job.Ack, &ack) {
			return record, nil
		}
		return record, ErrConflict
	}
	switch ack.Status {
	case "published":
		if !buildcontext.DigestValid(ack.AcceptedMapSHA256) || !buildcontext.DigestValid(ack.PublicationSHA256) || !buildcontext.DigestValid(ack.PublishedProfileSHA256) || ack.AcceptedArtifacts != nil && *ack.AcceptedArtifacts < 0 || ack.Error != "" {
			return record, fmt.Errorf("%w: published cache acknowledgment requires receipt and map/profile digests", ErrRefused)
		}
		job.State = "published"
		job.Error = ""
		job.Ack = &ack
	case "retryable", "refused":
		if len(ack.Error) > 4096 || ack.AcceptedMapSHA256 != "" || ack.PublicationSHA256 != "" || ack.PublishedProfileSHA256 != "" || ack.AcceptedArtifacts != nil {
			return record, fmt.Errorf("%w: invalid %s cache acknowledgment", ErrRefused, ack.Status)
		}
		job.Error = ack.Error
		if ack.Status == "refused" {
			// The publication can never succeed; the attempt is released
			// as for an end without publication (finishCache).
			job.State = "refused"
			job.Ack = &ack
		}
	default:
		return record, fmt.Errorf("%w: cache acknowledgment status must be published, retryable or refused", ErrRefused)
	}
	if err = c.store.Save(record); err == nil {
		c.signal()
	}
	return record, err
}

// verifiedCommit is the request's commit when a host verified its pinned
// source, and empty otherwise. A finalization names a revision only then.
// A patched source is never the commit's source.
func verifiedCommit(record Record) string {
	if record.Request.Patch != "" {
		return ""
	}
	for _, p := range record.Preparations {
		if p.Outcome == PreparationSucceeded && p.SourceSHA256 == record.SourceSHA256 && record.SourceSHA256 != "" {
			return record.Request.Commit
		}
	}
	return ""
}
