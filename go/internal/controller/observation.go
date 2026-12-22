package controller

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// ObservationVersion is the format of the observation views.
const ObservationVersion = 2

// MaxObservedRequests bounds one batch read of the observation API.
const MaxObservedRequests = 100

// ObservedRequests is the answer of a batch read.
type ObservedRequests struct {
	Version  int              `json:"version"`
	Requests []ObservedRecord `json:"requests"`
}

// ObservedRecord is a Record without error text, principal, toolchain, Lake
// arguments, evidence digests, handles or worker addresses. It keeps the
// record's field names. Error texts become the Problem booleans.
type ObservedRecord struct {
	Toolchain       string            `json:"toolchain"`
	Code            string            `json:"code"`
	Request         ObservedRequest   `json:"request"`
	Sequence        uint64            `json:"sequence"`
	Submitted       *time.Time        `json:"submitted"`
	State           string            `json:"state"`
	BlockedReason   string            `json:"blocked_reason"`
	Failure         string            `json:"failure"`
	Reason          string            `json:"reason"`
	Problem         bool              `json:"problem"`
	Retryable       bool              `json:"retryable"`
	CancelRequested bool              `json:"cancel_requested"`
	Ended           *time.Time        `json:"ended"`
	Cache           *ObservedCache    `json:"cache"`
	Preparation     *ObservedPrep     `json:"preparation"`
	Attempts        []ObservedAttempt `json:"attempts"`
}

// ObservedPrep is the last source preparation of a request, without its
// diagnostic text.
type ObservedPrep struct {
	Number  int        `json:"number"`
	Machine string     `json:"machine"`
	Placed  *time.Time `json:"placed"`
	Ended   *time.Time `json:"ended"`
	Outcome string     `json:"outcome"`
	Reason  string     `json:"reason"`
	Reused  bool       `json:"reused"`
}

type ObservedRequest struct {
	RequestID    string   `json:"request_id"`
	Project      string   `json:"project"`
	Commit       string   `json:"commit"`
	Targets      []string `json:"targets"`
	SourceSHA256 string   `json:"source_sha256"`
	// Patch is the patch digest of a patch build, which publishes nothing.
	Patch string `json:"patch"`
	// StandaloneCommit excludes patches and session builds. Only observation
	// responses set it. An absent field is never evidence of eligibility.
	StandaloneCommit bool `json:"standalone_commit,omitempty"`
	// Repository is the project's GitHub repository in the observation
	// answers (Project.Repository). Build records leave it out.
	Repository string `json:"repository,omitempty"`
	PackageDir string `json:"package_dir,omitempty"`
}

type ObservedCache struct {
	State   string `json:"state"`
	Problem bool   `json:"problem"`
}

type ObservedAttempt struct {
	Name                       string           `json:"name"`
	Machine                    string           `json:"machine"`
	Workers                    []string         `json:"workers"`
	WorkerSlots                int              `json:"worker_slots"`
	WorkerSlotsByHost          map[string]int   `json:"worker_slots_by_host"`
	LateWorkers                int              `json:"late_workers"`
	HeadWorkerSlots            *int             `json:"head_worker_slots"`
	Placed                     *time.Time       `json:"placed"`
	Started                    *time.Time       `json:"started"`
	Seen                       *time.Time       `json:"seen"`
	Ended                      *time.Time       `json:"ended"`
	Confirmed                  bool             `json:"confirmed"`
	Outcome                    string           `json:"outcome"`
	Failure                    string           `json:"failure"`
	Reason                     string           `json:"reason"`
	NativeCache                bool             `json:"native_cache"`
	Publish                    bool             `json:"publish"`
	CachePreparationPending    bool             `json:"cache_preparation_pending"`
	CachePreparationProblem    bool             `json:"cache_preparation_problem"`
	CachePublicationDeadline   *time.Time       `json:"cache_publication_deadline"`
	CachePublicationDeferredAt *time.Time       `json:"cache_publication_deferred_at"`
	HeadRecoveryRequired       bool             `json:"head_recovery_required"`
	CleanupDeferredWorkers     []string         `json:"cleanup_deferred_workers"`
	CleanupReconciliation      *ObservedCleanup `json:"cleanup_reconciliation"`
	Result                     *ObservedResult  `json:"result"`
	Hosts                      []ObservedHost   `json:"hosts"`
}

// ObservedHost is the job sum of one host of an attempt
// (buildrun.HostStats) under the host's machine name. Name is empty for
// the jobs of workers that named no participant.
type ObservedHost struct {
	Name           string `json:"name"`
	Jobs           int64  `json:"jobs"`
	BytesFromHead  int64  `json:"bytes_from_head"`
	BytesFromPeers int64  `json:"bytes_from_peers"`
	BytesToHead    int64  `json:"bytes_to_head"`
	TransferMS     int64  `json:"transfer_ms"`
	RunMS          int64  `json:"run_ms"`
}

// observedHosts names the participants of a build result's host sums:
// "head" is the attempt's machine and "worker-N" its Nth worker host, in the
// order in which the build took them. An entry with another participant,
// a missing or negative count, or a second entry of a host is left out. A
// list that is not a list of objects, or longer than the attempt's hosts and
// one unattributed entry, gives nil.
func observedHosts(raw json.RawMessage, machine string, workers []string) []ObservedHost {
	if len(raw) == 0 {
		return nil
	}
	var fields struct {
		Hosts []map[string]json.RawMessage `json:"hosts"`
	}
	if json.Unmarshal(raw, &fields) != nil || fields.Hosts == nil || len(fields.Hosts) > len(workers)+2 {
		return nil
	}
	out := []ObservedHost{}
	seen := map[string]bool{}
	for _, entry := range fields.Hosts {
		var participant *string
		if entry == nil || json.Unmarshal(entry["participant"], &participant) != nil || participant == nil {
			continue
		}
		name, ok := "", *participant == ""
		if *participant == workspace.HeadParticipant {
			name, ok = machine, true
		} else if n, found := strings.CutPrefix(*participant, "worker-"); found {
			if i, err := strconv.Atoi(n); err == nil && i >= 1 && i <= len(workers) && workspace.WorkerParticipant(i) == *participant {
				name, ok = workers[i-1], true
			}
		}
		if !ok || seen[name] {
			continue
		}
		host := ObservedHost{Name: name}
		valid := true
		for key, field := range map[string]*int64{"jobs": &host.Jobs, "bytes_from_head": &host.BytesFromHead,
			"bytes_from_peers": &host.BytesFromPeers, "bytes_to_head": &host.BytesToHead,
			"transfer_ms": &host.TransferMS, "run_ms": &host.RunMS} {
			var n *int64
			if json.Unmarshal(entry[key], &n) != nil || n == nil || *n < 0 {
				valid = false
				break
			}
			*field = *n
		}
		if valid {
			seen[name] = true
			out = append(out, host)
		}
	}
	return out
}

type ObservedCleanup struct {
	Attempt    string     `json:"attempt"`
	VerifiedAt *time.Time `json:"verified_at"`
}

// ObservedResult is the part of a build result that the observer shows. A
// field that is absent or malformed is nil (State is then empty).
type ObservedResult struct {
	State      string `json:"state"`
	RemoteJobs *int64 `json:"remote_jobs"`
	Cleanup    *bool  `json:"cleanup"`
	// Template is the attempt whose sealed head workspace this build started
	// from, and TemplateMiss the reason why it started empty
	// (buildrun.Result). Both are empty for a build that asked for none.
	Template     string `json:"template"`
	TemplateMiss string `json:"template_miss"`
}

func observedTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func observedResult(raw json.RawMessage) *ObservedResult {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	out := &ObservedResult{}
	// json.Unmarshal of null into a value leaves it unchanged and succeeds, so
	// each field decodes into a pointer: null and a wrong type stay nil.
	var state *string
	if json.Unmarshal(fields["state"], &state) == nil && state != nil && observedBuildStates[*state] {
		out.State = *state
	}
	var jobs *int64
	if json.Unmarshal(fields["remote_jobs"], &jobs) == nil && jobs != nil && *jobs >= 0 {
		out.RemoteJobs = jobs
	}
	var cleanup *bool
	if json.Unmarshal(fields["cleanup"], &cleanup) == nil {
		out.Cleanup = cleanup
	}
	var template, miss *string
	if json.Unmarshal(fields["template"], &template) == nil && template != nil && attempt.ValidName(*template) {
		out.Template = *template
	}
	if json.Unmarshal(fields["template_miss"], &miss) == nil && miss != nil && slices.Contains(workspace.TemplateMisses, *miss) {
		out.TemplateMiss = *miss
	}
	return out
}

// observedBuildStates are the states of a build result
// (buildrun.Result). Another value is reported as empty.
var observedBuildStates = map[string]bool{"preparing": true, "building": true, "succeeded": true, "failed": true, "cancelled": true}

func observedFailure(value string) string {
	switch value {
	case "build", "infrastructure", "outputs", FailurePreparation, FailureAuthorization:
		return value
	}
	return ""
}

func observedReason(value string) string {
	switch value {
	case "lost", "executor", "interrupted", "setup", "killed", "deadline", "source", "revoked", "superseded", "session_closed":
		return value
	}
	return ""
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// observeRecord projects a record for the observer.
func observeRecord(record Record) ObservedRecord {
	v := ObservedRecord{Toolchain: record.Toolchain, Code: record.Code, Sequence: record.Sequence, State: record.State, Attempts: []ObservedAttempt{}}
	v.Request = ObservedRequest{RequestID: record.Request.RequestID, Project: record.Request.Project, Commit: record.Request.Commit,
		Targets: nonNil(append([]string{}, record.Request.Targets...)), SourceSHA256: record.SourceSHA256, Patch: record.Request.Patch}
	if n := len(record.Preparations); n > 0 {
		p := record.Preparations[n-1]
		v.Preparation = &ObservedPrep{Number: n, Machine: p.Machine, Placed: observedTime(p.Placed), Ended: observedTime(p.Ended),
			Outcome: p.Outcome, Reason: p.Reason, Reused: p.Reused}
	}
	v.Submitted, v.Ended = observedTime(record.Submitted), observedTime(record.Ended)
	v.BlockedReason, v.Failure, v.Reason = record.BlockedReason, observedFailure(record.Failure), observedReason(record.Reason)
	v.Problem, v.Retryable, v.CancelRequested = record.Error != "", record.Retryable, record.CancelRequested
	if record.Cache != nil {
		v.Cache = &ObservedCache{State: record.Cache.State, Problem: record.Cache.Error != ""}
	}
	for _, a := range record.Attempts {
		o := ObservedAttempt{Name: a.Name, Machine: a.Machine, Outcome: a.Outcome, Failure: observedFailure(a.Failure), Reason: observedReason(a.Reason)}
		o.Workers, o.WorkerSlots, o.WorkerSlotsByHost = nonNil(a.Workers), a.WorkerSlots, map[string]int{}
		o.LateWorkers, o.HeadWorkerSlots = a.LateWorkers, a.HeadWorkerSlots
		o.Placed, o.Started = observedTime(a.Placed), observedTime(a.Started)
		o.Seen, o.Ended = observedTime(a.Seen), observedTime(a.Ended)
		o.Confirmed, o.NativeCache, o.Publish = a.Confirmed, a.NativeCache, a.Publish
		o.CachePreparationPending, o.CachePreparationProblem = a.CachePreparationPending, a.CachePreparationError != ""
		o.CachePublicationDeadline = observedTime(a.CachePublicationDeadline)
		o.CachePublicationDeferredAt = observedTime(a.CachePublicationDeferredAt)
		o.HeadRecoveryRequired = a.HeadRecoveryRequired
		o.CleanupDeferredWorkers = nonNil(a.CleanupDeferredWorkers)
		o.Result = observedResult(a.Result)
		o.Hosts = observedHosts(a.Result, a.Machine, a.Workers)
		maps.Copy(o.WorkerSlotsByHost, a.WorkerSlotsByHost)
		if r := a.CleanupReconciliation; r != nil {
			o.CleanupReconciliation = &ObservedCleanup{Attempt: r.Attempt, VerifiedAt: observedTime(r.VerifiedAt)}
		}
		v.Attempts = append(v.Attempts, o)
	}
	return v
}

// ObserveRequests projects the requests of ids that p may read, in the order
// of ids. Unknown, damaged and out-of-scope requests are left out alike. It
// only reads.
func (c *Controller) ObserveRequests(p Principal, ids []string) ObservedRequests {
	out := ObservedRequests{Version: ObservationVersion, Requests: []ObservedRecord{}}
	if !p.Observer {
		return out
	}
	for _, id := range ids {
		if record, err := c.read(p, id); err == nil {
			out.Requests = append(out.Requests, c.observe(record))
		}
	}
	return out
}

// observe projects a record with its project's repository.
func (c *Controller) observe(record Record) ObservedRecord {
	v := observeRecord(record)
	v.Request.StandaloneCommit = record.Request.Patch == "" && record.Request.Session == ""
	v.Request.PackageDir = c.config.Projects[record.Request.Project].PackageDir
	v.Request.Repository = c.config.Projects[record.Request.Project].Repository
	return v
}

// ObservedLog returns the path of the stored build log of an attempt (1 is
// the first) of a request that p may read. A missing log wraps os.ErrNotExist.
func (c *Controller) ObservedLog(p Principal, name string, number int) (string, error) {
	if !p.Observer {
		return "", ErrForbidden
	}
	record, err := c.read(p, name)
	if err != nil {
		return "", os.ErrNotExist
	}
	if number < 1 || number > len(record.Attempts) {
		return "", os.ErrNotExist
	}
	return filepath.Join(c.store.ResultPath(name, number), "build.log"), nil
}

// ObserveRecent projects the newest requests of p's projects, newest first,
// at most limit. It only reads.
func (c *Controller) ObserveRecent(p Principal, limit int) ObservedRequests {
	out := ObservedRequests{Version: ObservationVersion, Requests: []ObservedRecord{}}
	if !p.Observer {
		return out
	}
	names, err := c.store.Recent()
	if err != nil {
		return out
	}
	for _, name := range names {
		if len(out.Requests) >= limit {
			break
		}
		if record, err := c.read(p, name); err == nil {
			out.Requests = append(out.Requests, c.observe(record))
		}
	}
	return out
}

// ObservedPreparationLog returns the path of the stored diagnostic of a
// request's preparation (1 is the first) that p may read.
func (c *Controller) ObservedPreparationLog(p Principal, name string, number int) (string, error) {
	if !p.Observer {
		return "", ErrForbidden
	}
	record, err := c.read(p, name)
	if err != nil || number < 1 || number > len(record.Preparations) {
		return "", os.ErrNotExist
	}
	return c.store.PreparationLogPath(name, number), nil
}

// The bounds of the text in an ObservedPatch. A file above
// MaxObservedPatchFileBytes, or beyond MaxObservedPatchTextBytes of text in
// the view, has no text.
const (
	MaxObservedPatchFileBytes = 256 << 10
	MaxObservedPatchTextBytes = 1 << 20
)

// ObservedPatch is the patch of a patch build (prep.Patch) for the
// observer: the base commit, the added or replaced files with their text,
// and the deleted files, in path order. It has no digests.
type ObservedPatch struct {
	Version int                 `json:"version"`
	Base    string              `json:"base"`
	Files   []ObservedPatchFile `json:"files"`
	Deleted []string            `json:"deleted"`
}

// ObservedPatchFile is one added or replaced file. Content is "text" when
// Text holds the file, else why it does not: "binary" (not UTF-8, or a
// control character other than tab, line feed, form feed and carriage
// return), "large" (above MaxObservedPatchFileBytes) or "omitted" (the
// view's text bound is spent).
type ObservedPatchFile struct {
	Path    string  `json:"path"`
	Mode    uint32  `json:"mode"`
	Size    int64   `json:"size"`
	Content string  `json:"content"`
	Text    *string `json:"text"`
}

// patchText reports whether b is text that an observer shows as it is.
func patchText(b []byte) bool {
	for _, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\f' && c != '\r' || c == 0x7f {
			return false
		}
	}
	return utf8.Valid(b)
}

// ObservePatch reads the stored patch of a patch build that p may read. A
// request without a patch, or whose patch is gone, wraps os.ErrNotExist. It
// only reads.
func (c *Controller) ObservePatch(p Principal, name string) (ObservedPatch, error) {
	if !p.Observer {
		return ObservedPatch{}, ErrForbidden
	}
	record, err := c.read(p, name)
	if err != nil || record.Request.Patch == "" {
		return ObservedPatch{}, os.ErrNotExist
	}
	f, err := os.Open(c.store.PatchPath(name))
	if err != nil {
		return ObservedPatch{}, err
	}
	defer f.Close()
	files := []ObservedPatchFile{}
	budget := MaxObservedPatchTextBytes
	patch, err := prep.ReadPatch(f, func(pf prep.PatchFile, body io.Reader) error {
		file := ObservedPatchFile{Path: pf.Path, Mode: pf.Mode, Size: pf.Size, Content: "large"}
		if pf.Size <= MaxObservedPatchFileBytes {
			b, err := io.ReadAll(body)
			if err != nil {
				return err
			}
			switch {
			case !patchText(b):
				file.Content = "binary"
			case len(b) > budget:
				file.Content = "omitted"
			default:
				text := string(b)
				file.Content, file.Text = "text", &text
				budget -= len(b)
			}
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		return ObservedPatch{}, err
	}
	return ObservedPatch{Version: ObservationVersion, Base: patch.Base, Files: files, Deleted: nonNil(patch.Deleted)}, nil
}
