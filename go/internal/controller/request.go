// Package controller places build requests on machines and tracks their
// attempts. The build frontend evaluates targets within an attempt.
// See go/docs/CONTROLLER.md.
package controller

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
)

// A request name is also the stem of its attempts' attempt names
// (<name>-a<number>), which a workspace manager never accepts twice.
var requestName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,53}$`)

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Request is what a caller submits. It never changes. It names a project
// and a full commit of the project's configured repository, and the Lake
// targets; the controller prepares the pinned source and chooses the
// toolchain, the environment, the machines and the limits from the policy.
// This is the /v1/repo-builds request body.
type Request struct {
	RequestID string `json:"request_id"`
	Project   string `json:"project"`
	// Commit is the requested commit: 40 lowercase hex digits. It becomes the
	// published revision authority only after a verified preparation.
	Commit  string   `json:"commit"`
	Targets []string `json:"targets"`
	// WarningsAsErrors makes Lake fail on warnings (--wfail).
	WarningsAsErrors bool `json:"warnings_as_errors,omitempty"`
	// CleanProject uses fresh workspaces and excludes project artifact maps.
	CleanProject bool `json:"clean_project,omitempty"`
	// Patch, when set, is the SHA-256 of a patch object (prep.ReadPatch)
	// that the submission carried. The build then runs on Commit with the
	// patch applied, and it publishes no cache.
	Patch string `json:"patch,omitempty"`
	// Session names an open build session of the caller (session.go). The
	// build starts from the session's last state, and it publishes no
	// cache. Supersede cancels the session's build that has not ended;
	// without it such a submission gets ErrSessionBusy.
	Session   string `json:"session,omitempty"`
	Supersede bool   `json:"supersede,omitempty"`
}

// MaxTargets bounds the Lake arguments of a request, --wfail included.
const MaxTargets = 256

// Validate checks the envelope. The targets reach Lake as they are; none
// may be an option.
func (r Request) Validate() error {
	switch {
	case !requestName.MatchString(r.RequestID):
		return fmt.Errorf("request_id must match %s", requestName)
	case !projectName.MatchString(r.Project):
		return fmt.Errorf("project must match %s", projectName)
	case !commitPattern.MatchString(r.Commit):
		return fmt.Errorf("commit must be a full lowercase Git commit SHA")
	case len(r.LakeArguments()) > MaxTargets:
		return fmt.Errorf("too many targets")
	case r.Patch != "" && !buildcontext.DigestValid(r.Patch):
		return fmt.Errorf("patch must be a SHA-256 digest")
	case r.Session != "" && !requestName.MatchString(r.Session):
		return fmt.Errorf("session must match %s", requestName)
	case r.Supersede && r.Session == "":
		return fmt.Errorf("supersede needs a session")
	}
	for _, t := range r.Targets {
		if t == "" || len(t) > 1024 || strings.HasPrefix(t, "-") || strings.IndexFunc(t, func(c rune) bool { return c < 33 || c == 127 }) >= 0 {
			return fmt.Errorf("targets must be Lake target names, not options")
		}
	}
	return nil
}

// Publishes reports whether the request may publish its native cache: a
// request without a patch, whose source is its commit, and outside a
// session, whose builds start from the session's own state.
func (r Request) Publishes() bool { return r.Patch == "" && r.Session == "" }

// publishes is the publication rule: a request's attempts publish the
// native cache when the project has one and the request may publish. It is
// the only place that combines the two facts; placement records the answer
// in Attempt.Publish.
func (p Project) publishes(r Request) bool { return p.NativeCache && r.Publishes() }

// LakeArguments are the arguments of `lake build`.
func (r Request) LakeArguments() []string {
	args := []string{}
	if r.WarningsAsErrors {
		args = append(args, "--wfail")
	}
	return append(args, r.Targets...)
}

// Equal reports whether two requests have the same content.
func (r Request) Equal(other Request) bool {
	if len(r.Targets) == 0 {
		r.Targets = nil
	}
	if len(other.Targets) == 0 {
		other.Targets = nil
	}
	return reflect.DeepEqual(r, other)
}

// The states of a request.
const (
	StateQueued = "queued"
	// StatePreparing: a host prepares the request's pinned source.
	StatePreparing  = "preparing"
	StateRunning    = "running"
	StateFinalizing = "finalizing"
	StateSucceeded  = "succeeded"
	StateFailed     = "failed"
	StateCancelled  = "cancelled"
)

// OutcomeAbandoned is the outcome of an attempt that the controller stopped
// waiting for without a result of its build.
const OutcomeAbandoned = "abandoned"

// Attempt is one build on one head machine.
type Attempt struct {
	// HeadRecoveryRequired keeps unretained outputs after a failed retention write.
	// Only an explicit recovery can release this head. It is not cache authority.
	HeadRecoveryRequired bool `json:"head_recovery_required,omitempty"`
	// HeadRecoveryResolution records the operator's retirement of the head
	// that held such a hold (RetireMachine). HeadRecoveryRequired is then false.
	HeadRecoveryResolution *HeadRecoveryResolution `json:"head_recovery_resolution,omitempty"`
	// ResultFilesNote says which result files the controller did not copy,
	// and why. The error of the attempt ends with it.
	ResultFilesNote string `json:"result_files_note,omitempty"`
	// Preparation remains controller-owned until complete evidence can be published.
	CachePreparationPending    bool                   `json:"cache_preparation_pending,omitempty"`
	CachePreparationError      string                 `json:"cache_preparation_error,omitempty"`
	CachePublicationDeadline   time.Time              `json:"cache_publication_deadline"`
	CachePublicationDeferredAt time.Time              `json:"cache_publication_deferred_at"`
	CacheReleaseQueued         bool                   `json:"cache_release_queued,omitempty"`
	CacheEvidence              *CacheEvidenceSnapshot `json:"cache_evidence,omitempty"`
	CleanupReconciliation      *CleanupReconciliation `json:"cleanup_reconciliation,omitempty"`
	// CleanupDeferredWorkers are the worker hosts that did not confirm their
	// release by the publication deadline. Each has a pending release that
	// holds its capacity until the host confirms it.
	CleanupDeferredWorkers []string `json:"cleanup_deferred_workers,omitempty"`
	// NativeCache: the attempt runs with the project's native cache. It
	// restores from it, and its workers may keep cache outboxes.
	NativeCache bool `json:"native_cache,omitempty"`
	// Publish: the attempt keeps its head and publishes its native cache.
	// The controller decides it at placement (Project.publishes). Every
	// publication duty follows it: the retained
	// head, the evidence, early uploads, finalization, the per-project
	// order of publishing attempts and the unpublished budget.
	Publish bool `json:"publish,omitempty"`
	// TemplateSeal is the outcome of the template seal that the controller
	// asked of the head at the attempt's release (sealsTemplate). Nil: the
	// controller asked for none, or the release has not happened.
	TemplateSeal *TemplateSeal `json:"template_seal,omitempty"`
	// Name is the attempt name: the request's name and the attempt's number.
	Name    string `json:"name"`
	Machine string `json:"machine"`
	// Workers are the machines that give the attempt a worker host. The
	// controller holds one worker's place and the reserved slots on each
	// host through placement, execution and release. WorkerSlots is the
	// shared count when all hosts take the same slots.
	Workers           []string       `json:"workers,omitempty"`
	WorkerSlots       int            `json:"worker_slots,omitempty"`
	WorkerSlotsByHost map[string]int `json:"worker_slots_by_host,omitempty"`
	// MaxLateWorkers and MaxLateSlots are the frozen ceilings of the workers
	// that join the attempt while it runs (attempt.Spec). The last
	// LateWorkers entries of Workers are such workers, in the order of their
	// reservation, with their slots in WorkerSlotsByHost. The controller
	// reserves them in the record before the head hears of them; the head has
	// accepted the first LateAdmitted of them.
	MaxLateWorkers int `json:"max_late_workers,omitempty"`
	MaxLateSlots   int `json:"max_late_slots,omitempty"`
	LateWorkers    int `json:"late_workers,omitempty"`
	LateAdmitted   int `json:"late_admitted,omitempty"`
	// HeadWorkerSlots records the head capacity advertised at placement.
	// Nil means it was unknown; placement then requires a remote worker.
	HeadWorkerSlots *int `json:"head_worker_slots"`
	// CacheKey is what the controller chose for it.
	CacheKey        string `json:"cache_key"`
	ToolchainSHA256 string `json:"toolchain_sha256"`
	WorkerCache     bool   `json:"worker_cache,omitempty"`
	// CriticalPath requests a slot budget, frozen at placement
	// (attempt.Spec.CriticalPath).
	CriticalPath bool `json:"critical_path,omitempty"`
	// RetryMapSHA256 pins the retry map of the request's previous attempt
	// (retrymap) for an infrastructure retry of a publishing request. It is
	// frozen at placement, before the first send, and the file is
	// Store.RetryMapPath. Empty: the attempt has none.
	RetryMapSHA256 string `json:"retry_map_sha256,omitempty"`
	// DeadlineSeconds bounds the build on its machine.
	DeadlineSeconds int `json:"deadline_seconds"`
	// Placed is when the controller chose the machine.
	Placed time.Time `json:"placed"`
	// Started is set just before each send of the start, and is zero before
	// the first send. The machine takes the attempt before the last send
	// ends or not at all, and counts the deadline from the moment it took
	// the attempt.
	Started time.Time `json:"started"`
	// Seen is when the controller first read the attempt's final result.
	// It stores the result in the same step. From then that result decides
	// the request, whatever the machine answers afterwards, and the
	// controller copies the result files for at most resultCopyLimit.
	Seen time.Time `json:"seen"`
	// Overdue is when the controller found the attempt past its bound while
	// its machine said that it runs. The controller then cancels it, and
	// abandons it only finishAfterCancel later.
	Overdue time.Time `json:"overdue,omitzero"`
	// Confirmed is set when the machine has accepted the start, or is seen
	// to hold the attempt. Until then, and for deadlineGrace after the
	// placement, the controller sends the start again; a repeated start
	// changes nothing.
	Confirmed bool      `json:"confirmed,omitempty"`
	Ended     time.Time `json:"ended"`
	// Outcome is empty while the attempt runs. Afterwards it is the
	// build's state ("succeeded", "failed", "cancelled") or
	// OutcomeAbandoned.
	Outcome string `json:"outcome,omitempty"`
	// Failure, Reason and Error are the build's (buildrun.Result), or
	// the controller's for an abandoned attempt.
	Failure string `json:"failure,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
	// Result is the build's result.json, as the machine gave it.
	Result json.RawMessage `json:"result,omitempty"`
}

// Record is the controller's knowledge of one request.
type Record struct {
	// Frontend is frozen at submission for all attempts, including retries.
	Frontend       frontend.Name `json:"frontend,omitempty"`
	FixedToolchain bool          `json:"fixed_toolchain,omitempty"`

	// BlockedReason describes queued admission, not a compiler failure.
	BlockedReason string             `json:"blocked_reason,omitempty"`
	Cache         *CacheFinalization `json:"cache,omitempty"`
	Request       Request            `json:"request"`
	// Sequence orders requests by arrival.
	Sequence  uint64    `json:"sequence"`
	Submitted time.Time `json:"submitted"`
	State     string    `json:"state"`
	// Failure says why State is "failed": "build", "outputs" or
	// "infrastructure" (buildrun.Failure*). Reason says more about an
	// infrastructure failure. On a request that the controller cancelled,
	// Reason is "superseded" or "session_closed"; an owner's cancel has none.
	Failure string `json:"failure,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
	// Retryable is set on a failed request whose failure says nothing about
	// its sources: the same request under a new name can pass, and a
	// caller that can build by itself may do so.
	Retryable bool `json:"retryable,omitempty"`
	// Principal is the policy principal that bounds the request, Owner the
	// caller that owns it (identity.Caller), and Authority the evidence of
	// that caller for the commit: a GitHub workflow run or user. No token.
	Principal string          `json:"principal"`
	Owner     string          `json:"owner"`
	Authority json.RawMessage `json:"authority,omitempty"`
	// Toolchain identity is frozen after preparation. Priority comes from
	// policy at submission.
	Toolchain       string `json:"toolchain"`
	CacheKey        string `json:"cache_key"`
	ToolchainSHA256 string `json:"toolchain_sha256"`
	Code            string `json:"code,omitempty"`
	Priority        int    `json:"priority"`
	// Preparations are the source preparations of the request, the current
	// one last. SourceSHA256 is the first verified source: every later
	// preparation must give the same digest. Source says where it is now.
	Preparations []Preparation `json:"preparations,omitempty"`
	SourceSHA256 string        `json:"source_sha256,omitempty"`
	Source       *Source       `json:"source,omitempty"`
	// CancelRequested is set by a cancellation and stays.
	CancelRequested bool      `json:"cancel_requested,omitempty"`
	Attempts        []Attempt `json:"attempts,omitempty"`
	Ended           time.Time `json:"ended"`
}

// Terminal reports whether the request has ended.
func (r Record) Terminal() bool {
	return r.State == StateSucceeded || r.State == StateFailed || r.State == StateCancelled
}

// Current returns the attempt that can still end the request, or nil.
func (r *Record) Current() *Attempt {
	if n := len(r.Attempts); n > 0 && r.Attempts[n-1].Outcome == "" {
		return &r.Attempts[n-1]
	}
	return nil
}

// The outcomes of a preparation beyond the host's (preparation.Result).
const (
	PreparationSucceeded = "succeeded"
	PreparationFailed    = "failed"
	PreparationCancelled = "cancelled"
	PreparationAbandoned = "abandoned"
	// FailurePreparation is the request failure of a commit that is not a
	// pinned source (reason "source"), or of preparations that kept failing.
	FailurePreparation = "preparation"
	// FailureAuthorization is the failure of a request whose owner the
	// current policy no longer allows (reason "revoked").
	FailureAuthorization = "authorization"
)

// Preparation is one host preparation of a request's pinned source.
type Preparation struct {
	// Name is <request>-p<number>; Machine prepares it.
	Name    string    `json:"name"`
	Machine string    `json:"machine"`
	Placed  time.Time `json:"placed"`
	// Accepted is set once the host took the preparation.
	Accepted bool `json:"accepted,omitempty"`
	// Cancelled is when the controller asked the host to stop it.
	Cancelled time.Time `json:"cancelled,omitzero"`
	Ended     time.Time `json:"ended,omitzero"`
	// Outcome is empty while it runs; Reason is "source" or "infrastructure"
	// for a failure. Error is the host's bounded diagnostic.
	Outcome      string `json:"outcome,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Error        string `json:"error,omitempty"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	SourceBytes  int64  `json:"source_bytes,omitempty"`
	Reused       bool   `json:"reused,omitempty"`
	// Drained marks a preparation whose source the controller gave up because
	// its machine drains. It does not count against MaxPreparationTries.
	Drained bool `json:"drained,omitempty"`
	// Moved marks a preparation whose source the controller gave up for an
	// idle head (place). It does not count against MaxPreparationTries; a request
	// moves at most once more than it has had attempts.
	Moved bool `json:"moved,omitempty"`
}

// Source is the verified source object of a request on the machine that
// prepared it. The machine holds it until the preparation's release.
type Source struct {
	SHA256      string `json:"sha256"`
	Bytes       int64  `json:"bytes"`
	Machine     string `json:"machine"`
	Preparation string `json:"preparation"`
}

// CurrentPreparation returns the preparation that has not ended, or nil.
func (r *Record) CurrentPreparation() *Preparation {
	if n := len(r.Preparations); n > 0 && r.Preparations[n-1].Outcome == "" {
		return &r.Preparations[n-1]
	}
	return nil
}
