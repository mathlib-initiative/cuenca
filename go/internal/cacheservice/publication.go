package cacheservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// authority is the frozen finalization of one attempt (job.json): the
// controller's pins and, frozen at the first pass, the installation of each
// host whose outbox the publication may later release.
type authority struct {
	FixedToolchain bool `json:"fixed_toolchain,omitempty"`

	Version               int                               `json:"version"`
	RequestID             string                            `json:"request_id"`
	Project               string                            `json:"project"`
	Toolchain             string                            `json:"toolchain"`
	CleanProject          bool                              `json:"clean_project,omitempty"`
	Commit                string                            `json:"commit,omitempty"`
	Attempt               string                            `json:"attempt"`
	Machine               string                            `json:"machine"`
	Workers               []string                          `json:"workers"`
	SourceSHA256          string                            `json:"source_sha256"`
	ToolchainSHA256       string                            `json:"toolchain_sha256"`
	CacheKey              string                            `json:"cache_key"`
	OutputsSHA256         string                            `json:"outputs_sha256"`
	ProfileSHA256         string                            `json:"profile_sha256"`
	CleanupReconciliation *controller.CleanupReconciliation `json:"cleanup_reconciliation,omitempty"`
	Hosts                 map[string]string                 `json:"hosts"`
}

// samePins compares everything but the frozen host identities.
func (a authority) samePins(b authority) bool {
	a.Hosts, b.Hosts = nil, nil
	if a.CleanupReconciliation != nil && b.CleanupReconciliation != nil {
		x, y := *a.CleanupReconciliation, *b.CleanupReconciliation
		if !x.VerifiedAt.Equal(y.VerifiedAt) {
			return false
		}
		x.VerifiedAt, y.VerifiedAt = time.Time{}, time.Time{}
		a.CleanupReconciliation, b.CleanupReconciliation = &x, &y
	}
	return reflect.DeepEqual(a, b)
}

// plan is the sealed publication of one attempt. Its digest is the
// acknowledgment's publication_sha256.
type plan struct {
	Version           int          `json:"version"`
	BaselineSHA256    []string     `json:"baseline_sha256"`
	DeltaMapSHA256    string       `json:"delta_map_sha256"`
	AcceptedMapSHA256 string       `json:"accepted_map_sha256"`
	AcceptedMapBytes  int64        `json:"accepted_map_bytes"`
	AcceptedArtifacts int          `json:"accepted_artifacts"`
	Artifacts         []Artifact   `json:"artifacts"`
	Policy            readerPolicy `json:"reader_policy"`
	Platform          string       `json:"platform"`
	RevisionKey       string       `json:"revision_key,omitempty"`
}

type ack struct {
	Status                 string `json:"status"`
	AcceptedMapSHA256      string `json:"accepted_map_sha256"`
	PublicationSHA256      string `json:"publication_sha256"`
	PublishedProfileSHA256 string `json:"published_profile_sha256"`
	// AcceptedArtifacts is the count of distinct artifacts that the accepted
	// map names.
	AcceptedArtifacts *int `json:"accepted_artifacts,omitempty"`
}

// jobResult is what publication reads of a compiler result.
type jobResult struct {
	ToolchainSHA256 string   `json:"toolchain_sha256"`
	AttemptID       string   `json:"attempt_id"`
	State           string   `json:"state"`
	BuildExitCode   *int     `json:"build_exit_code"`
	Failure         string   `json:"failure"`
	HeadRetained    bool     `json:"head_retained"`
	Cleanup         *bool    `json:"cleanup"`
	Handles         []string `json:"handles"`
}

func (s *Service) journal(attempt string) string { return filepath.Join(s.journals, attempt) }

func readJSON(path string, limit int64, v any) error {
	data, err := readPlain(path, limit)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(v)
	return buf.Bytes()
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// checkJob is the publisher's own check of a finalization: the pinned head,
// enrolled workers, a known project, and an eligible compiler result that
// the retained head holds. A failed build whose Lake ran publishes its
// successful artifacts too.
func (s *Service) checkJob(job controller.CacheFinalization) error {
	for _, name := range []string{job.RequestID, job.Attempt, job.Machine} {
		if !namePattern.MatchString(name) {
			return fmt.Errorf("invalid finalization identity")
		}
	}
	for _, d := range []string{job.SourceSHA256, job.ToolchainSHA256, job.OutputsSHA256, job.ProfileSHA256} {
		if !buildcontext.DigestValid(d) {
			return fmt.Errorf("invalid finalization digest")
		}
	}
	if _, ok := s.config.Projects[job.Project]; !ok {
		return fmt.Errorf("native cache project %q has no publication policy", job.Project)
	}
	if job.Commit != "" && !commitPattern.MatchString(job.Commit) {
		return fmt.Errorf("invalid finalization commit")
	}
	if len(job.Workers) > workspace.MaxWorkers {
		return fmt.Errorf("too many workers in finalization")
	}
	unique := map[string]bool{}
	for _, w := range job.Workers {
		if _, ok := s.config.Hosts[w]; !ok || unique[w] {
			return fmt.Errorf("finalization does not match the enrolled topology")
		}
		unique[w] = true
	}
	entry, supported := s.config.Toolchains[job.Toolchain]
	if !supported || !s.config.IsHead(job.Machine) || job.CacheKey != entry.CacheKey || job.ToolchainSHA256 != entry.SHA256 || job.State != "pending" {
		return fmt.Errorf("finalization does not match the pinned head")
	}
	var result jobResult
	if err := json.Unmarshal(job.Result, &result); err != nil {
		return fmt.Errorf("invalid finalization result")
	}
	code := result.BuildExitCode
	eligible := code != nil && ((result.State == "succeeded" && *code == 0) || (result.State == "failed" && result.Failure == "build" && *code != 0))
	if result.ToolchainSHA256 != job.ToolchainSHA256 || !eligible || !result.HeadRetained || result.AttemptID != job.Attempt || result.Cleanup == nil {
		return fmt.Errorf("finalization lacks an eligible retained compiler result")
	}
	if !*result.Cleanup {
		r := job.CleanupReconciliation
		if r == nil || r.Attempt != job.Attempt || !slices.Equal(r.Workers, job.Workers) || !buildcontext.DigestValid(r.ResultSHA256) ||
			!buildcontext.DigestValid(r.HeadHandle) || len(result.Handles) == 0 || result.Handles[0] != r.HeadHandle || r.VerifiedAt.Year() < 2020 {
			return fmt.Errorf("invalid cleanup reconciliation authority")
		}
	}
	return nil
}

// freeze writes job.json on the first pass and requires the same pins on
// every later one.
func (s *Service) freeze(ctx context.Context, job controller.CacheFinalization) (authority, []byte, error) {
	a := authority{Version: 1, RequestID: job.RequestID, Project: job.Project, Toolchain: job.Toolchain, FixedToolchain: job.FixedToolchain, CleanProject: job.CleanProject,
		Commit: job.Commit, Attempt: job.Attempt, Machine: job.Machine, Workers: append([]string{}, job.Workers...),
		SourceSHA256: job.SourceSHA256, CacheKey: job.CacheKey, ToolchainSHA256: job.ToolchainSHA256, OutputsSHA256: job.OutputsSHA256,
		ProfileSHA256: job.ProfileSHA256, CleanupReconciliation: job.CleanupReconciliation, Hosts: map[string]string{}}
	dir := s.journal(job.Attempt)
	path := filepath.Join(dir, "job.json")
	if exists(path) {
		data, err := readPlain(path, 1<<20)
		if err != nil {
			return authority{}, nil, err
		}
		var frozen authority
		if err := json.Unmarshal(data, &frozen); err != nil || !frozen.samePins(a) {
			return authority{}, nil, fmt.Errorf("the publication journal of %s belongs to another finalization", job.Attempt)
		}
		return frozen, data, nil
	}
	if job.CleanupReconciliation != nil {
		// The original result bytes bind the reconciliation; JSON transport
		// may change their spelling.
		original, err := s.controller.Evidence(ctx, job.RequestID, "result", 1<<20)
		if err != nil {
			return authority{}, nil, err
		}
		var x, y any
		if digest(original) != job.CleanupReconciliation.ResultSHA256 || json.Unmarshal(original, &x) != nil ||
			json.Unmarshal(job.Result, &y) != nil || !reflect.DeepEqual(x, y) {
			return authority{}, nil, fmt.Errorf("cleanup reconciliation result differs")
		}
	}
	for _, name := range append([]string{job.Machine}, job.Workers...) {
		a.Hosts[name] = s.config.Hosts[name].InstanceID
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return authority{}, nil, err
	}
	data := encodeJSON(a)
	if err := writeAtomic(path, data, 0o600); err != nil {
		return authority{}, nil, err
	}
	return a, data, nil
}

// finalize runs one finalization: it freezes the pins, publishes, and
// acknowledges the publication to the controller. Every step can repeat.
func (s *Service) finalize(ctx context.Context, job controller.CacheFinalization) (ack, error) {
	if err := s.checkJob(job); err != nil {
		return ack{}, err
	}
	started := time.Now()
	a, _, err := s.freeze(ctx, job)
	if err != nil {
		return ack{}, err
	}
	dir := s.journal(a.Attempt)
	ackPath := filepath.Join(dir, "ack.json")
	var answer ack
	if exists(ackPath) {
		if err := readJSON(ackPath, 1<<16, &answer); err != nil {
			return ack{}, err
		}
	} else {
		answer, err = s.publish(ctx, a, dir, started)
		if err != nil {
			return ack{}, err
		}
	}
	// The acknowledgment follows the profile advance; the done file follows
	// the controller's answer.
	if err := s.controller.Ack(ctx, a.RequestID, s.controllerAck(a, answer)); err != nil {
		return ack{}, fmt.Errorf("acknowledgment not accepted: %w", err)
	}
	if err := writeAtomic(filepath.Join(dir, "done"), []byte("1\n"), 0o600); err != nil {
		return ack{}, err
	}
	s.log.Info("native cache publication complete", "request", a.RequestID, "attempt", a.Attempt,
		"seconds", fmt.Sprintf("%.3f", time.Since(started).Seconds()))
	return answer, nil
}

func (s *Service) controllerAck(a authority, x ack) controller.CacheAck {
	return controller.CacheAck{Attempt: a.Attempt, SourceSHA256: a.SourceSHA256, CacheKey: a.CacheKey,
		OutputsSHA256: a.OutputsSHA256, ProfileSHA256: a.ProfileSHA256, Status: x.Status, AcceptedMapSHA256: x.AcceptedMapSHA256,
		PublicationSHA256: x.PublicationSHA256, PublishedProfileSHA256: x.PublishedProfileSHA256, AcceptedArtifacts: x.AcceptedArtifacts}
}

// errOtherGeneration: the project's catalog started over after the build
// read its profile. The build's outputs belong to the earlier catalog, so the
// publication can never plan or advance.
var errOtherGeneration = errors.New("the catalog of the project started over after this build")

// Retrying the same publication cannot drop inputs to fit the map budget.
var errMapTooLarge = errors.New("cache map exceeds its size limit")

func checkMapSize(kind string, size int) error {
	if size > lakemap.MaxBytes {
		return fmt.Errorf("%s: %w", kind, errMapTooLarge)
	}
	return nil
}

// failed refuses permanent failures and retries transient ones.
func (s *Service) failed(ctx context.Context, job controller.CacheFinalization, err error) {
	if s.checkJob(job) != nil {
		return
	}
	status := "retryable"
	if errors.Is(err, errOtherGeneration) || errors.Is(err, errMapTooLarge) || errors.Is(err, ErrLedgerConflict) {
		status = "refused"
	}
	_ = s.controller.Ack(ctx, job.RequestID, controller.CacheAck{Attempt: job.Attempt, SourceSHA256: job.SourceSHA256,
		CacheKey: job.CacheKey, OutputsSHA256: job.OutputsSHA256, ProfileSHA256: job.ProfileSHA256,
		Status: status, Error: "native cache finalization failed: " + safeError(err)})
}

// publish plans the publication, uploads the delta, writes the revision map,
// advances the profile and writes ack.json, in this order.
func (s *Service) publish(ctx context.Context, a authority, dir string, started time.Time) (ack, error) {
	seconds := map[string]float64{}
	mark := func(name string, t time.Time) { seconds[name] += time.Since(t).Seconds() }
	t := time.Now()
	p, planBytes, delta, err := s.plan(ctx, a, dir, seconds)
	if err != nil {
		return ack{}, err
	}
	mark("plan", t)

	// Every delta object reaches the ledger before any map or profile.
	stats, err := s.uploader(a.Project, a.CacheKey).ensure(ctx, p.Artifacts, a.Workers, a.Machine)
	for k, v := range stats.Seconds {
		seconds[k] += v
	}
	if err != nil {
		return ack{}, err
	}
	if p.RevisionKey != "" && !exists(filepath.Join(dir, "revision.json")) {
		// A publication of an earlier catalog generation writes no revision map.
		current, err := s.loadInstalled(a.Project, a.CacheKey)
		if err != nil {
			return ack{}, err
		}
		if err := samePolicy(p.Policy, policyOf(current.profile)); errors.Is(err, errOtherGeneration) {
			return ack{}, err
		}
		t = time.Now()
		accepted, err := s.readJournalMap(dir, "accepted.jsonl", p.AcceptedMapSHA256)
		if err != nil {
			return ack{}, err
		}
		repo := s.repository(a.Project)
		sha, err := repo.publishRevision(ctx, s.ledgers[a.Project], p.RevisionKey, accepted)
		if err != nil {
			return ack{}, err
		}
		receipt := encodeJSON(map[string]string{"key": p.RevisionKey, "map_sha256": sha})
		if err := writeAtomic(filepath.Join(dir, "revision.json"), receipt, 0o600); err != nil {
			return ack{}, err
		}
		mark("revision", t)
	}
	t = time.Now()
	profile, err := s.advance(a.Project, p.Policy, delta)
	if err != nil {
		return ack{}, err
	}
	mark("advance", t)
	answer := ack{Status: "published", AcceptedMapSHA256: p.AcceptedMapSHA256, PublicationSHA256: digest(planBytes),
		PublishedProfileSHA256: profile, AcceptedArtifacts: &p.AcceptedArtifacts}
	if err := writeAtomic(filepath.Join(dir, "ack.json"), encodeJSON(answer), 0o600); err != nil {
		return ack{}, err
	}
	s.log.Info("native cache artifacts verified", "request", a.RequestID, "artifacts", stats.Artifacts, "known", stats.Known,
		"located", stats.Located, "uploaded", stats.Uploaded, "readback_reconciled", stats.Reconciled, "from_store", stats.FromStore,
		"phase_seconds", phaseText(seconds), "publication_seconds", fmt.Sprintf("%.3f", time.Since(started).Seconds()))
	return answer, nil
}

func phaseText(seconds map[string]float64) string {
	var buf bytes.Buffer
	for _, k := range sortedKeys(seconds) {
		fmt.Fprintf(&buf, "%s=%.3f ", k, seconds[k])
	}
	return string(bytes.TrimSpace(buf.Bytes()))
}

func (s *Service) readJournalMap(dir, name, sha string) (lakemap.Map, error) {
	data, err := pinned(filepath.Join(dir, name), sha, lakemap.MaxBytes)
	if err != nil {
		return lakemap.Map{}, err
	}
	return lakemap.Parse(data)
}

// plan checks the build's profile against the installed readers and scope. It
// computes the accepted and delta maps from the private maps that the catalog
// selects now, classifies the delta artifacts against the ledger and asks the
// head to describe only the unknown ones. It writes plan.json last. A later
// call returns the plan of an existing plan.json.
func (s *Service) plan(ctx context.Context, a authority, dir string, seconds map[string]float64) (plan, []byte, lakemap.Map, error) {
	planPath := filepath.Join(dir, "plan.json")
	if exists(planPath) {
		data, err := readPlain(planPath, 64<<20)
		if err != nil {
			return plan{}, nil, lakemap.Map{}, err
		}
		var p plan
		if err := json.Unmarshal(data, &p); err != nil || p.Version != 1 {
			return plan{}, nil, lakemap.Map{}, fmt.Errorf("invalid publication plan")
		}
		delta, err := s.readJournalMap(dir, "delta.jsonl", p.DeltaMapSHA256)
		return p, data, delta, err
	}
	profileBytes, err := s.controller.Evidence(ctx, a.RequestID, "profile", maxProfile)
	if err != nil {
		return plan{}, nil, lakemap.Map{}, fmt.Errorf("profile evidence: %w", err)
	}
	outputBytes, err := s.controller.Evidence(ctx, a.RequestID, "outputs", lakemap.MaxBytes)
	if err != nil {
		return plan{}, nil, lakemap.Map{}, fmt.Errorf("outputs evidence: %w", err)
	}
	if digest(profileBytes) != a.ProfileSHA256 || digest(outputBytes) != a.OutputsSHA256 {
		return plan{}, nil, lakemap.Map{}, fmt.Errorf("controller evidence checksum differs")
	}
	var evidence buildcontext.CacheProfile
	if err := json.Unmarshal(profileBytes, &evidence); err != nil || evidence.Validate() != nil {
		return plan{}, nil, lakemap.Map{}, fmt.Errorf("invalid build profile evidence")
	}
	outputs, err := lakemap.Parse(outputBytes)
	if err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	current, err := s.loadInstalled(a.Project, a.CacheKey)
	if err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	// A build of another project, readers or catalog generation cannot advance this profile.
	if err := matchesBuild(&evidence, current.profile, a.CleanProject); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	if evidence.Scope != s.config.Projects[a.Project].Scope {
		return plan{}, nil, lakemap.Map{}, errReaders
	}
	p := plan{Version: 1, BaselineSHA256: []string{}, Policy: policyOf(current.profile), Platform: s.config.Platform}
	// The baseline is the catalog's current selection, of the build's
	// catalog generation (matchesBuild), not the possibly older one that the
	// build read: a head with a stale replica can start from a template and
	// compile nothing. So the accepted map names every module that the
	// catalog names, also for such a build.
	_, privates := splitMappings(current.profile)
	baseline, err := readMaps(current.dir, privates)
	if err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	for _, m := range privates {
		p.BaselineSHA256 = append(p.BaselineSHA256, m.SHA256)
	}
	accepted := lakemap.Merge(baseline, outputs)
	delta := lakemap.Diff(baseline, outputs)
	acceptedBytes, deltaBytes := accepted.Encode(), delta.Encode()
	if err := checkMapSize("accepted map", len(acceptedBytes)); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	allNames, err := accepted.ArtifactNames()
	if err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	p.AcceptedMapSHA256, p.AcceptedMapBytes, p.AcceptedArtifacts = digest(acceptedBytes), int64(len(acceptedBytes)), len(allNames)
	p.DeltaMapSHA256 = digest(deltaBytes)
	t := time.Now()
	if p.Artifacts, err = s.describeDelta(ctx, a.Project, a.Machine, a.CacheKey, delta); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	seconds["describe"] += time.Since(t).Seconds()
	project := s.config.Projects[a.Project]
	if project.RevisionMaps && a.Commit != "" {
		platform := s.config.Platform
		if project.PlatformIndependent {
			platform = ""
		}
		if p.RevisionKey, err = RevisionKey(project.Scope, platform, a.Toolchain, a.Commit, a.FixedToolchain); err != nil {
			return plan{}, nil, lakemap.Map{}, err
		}
	}
	if err := writeAtomic(filepath.Join(dir, "accepted.jsonl"), acceptedBytes, 0o600); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	if err := writeAtomic(filepath.Join(dir, "delta.jsonl"), deltaBytes, 0o600); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	data := encodeJSON(p)
	if err := writeAtomic(planPath, data, 0o600); err != nil {
		return plan{}, nil, lakemap.Map{}, err
	}
	return p, data, delta, nil
}

// describeDelta gives a descriptor for every artifact of the delta. A Lake
// hash that the ledger records is described by the ledger; only the others
// are read and hashed on the attempt's head, in bounded calls.
func (s *Service) describeDelta(ctx context.Context, project, machine, key string, delta lakemap.Map) ([]Artifact, error) {
	names, err := delta.ArtifactNames()
	if err != nil {
		return nil, err
	}
	ledger := s.ledgers[project]
	var out []Artifact
	var unknown []string
	for _, name := range names {
		if e, ok := ledger.Lookup(lakemap.LakeHash(name)); ok {
			out = append(out, Artifact{Name: name, Bytes: e.Bytes, SHA256: e.SHA256})
			continue
		}
		unknown = append(unknown, name)
	}
	for len(unknown) > 0 {
		batch := unknown[:min(len(unknown), 256)]
		described, err := s.hosts.Describe(ctx, machine, key, "", batch)
		if err != nil {
			return nil, fmt.Errorf("describe on the head: %w", err)
		}
		progress := 0
		var rest []string
		for _, name := range batch {
			d, answered := described[name]
			switch {
			case !answered:
				rest = append(rest, name)
			case d == nil:
				// The head's store must hold what its evidence names.
				return nil, fmt.Errorf("artifact %s is not in the head's native store", name)
			default:
				out = append(out, Artifact{Name: name, Bytes: d.Bytes, SHA256: d.SHA256, MD5Base64: d.MD5Base64})
				progress++
			}
		}
		if progress == 0 {
			return nil, fmt.Errorf("the head described no artifact")
		}
		unknown = append(rest, unknown[len(batch):]...)
	}
	return out, nil
}
