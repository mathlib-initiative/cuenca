package controller

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// MachineStatus is what the controller reads from a machine before it
// places work there.
type MachineStatus struct {
	InstalledTopology *hostservice.InstalledTopology
	Roster            peer.Roster
	Toolchains        buildcontext.ToolchainTable
	SourceFormat      string
	// Attempts is the count of attempts that have not ended on the machine,
	// the controller's own and any other. MaxRunningAttempts is its limit.
	Attempts           int
	MaxRunningAttempts int
	// HeadWorkerSlots is the configured compiler capacity per head attempt.
	// Nil means unknown and never supplies evidence for head-only placement.
	HeadWorkerSlots *int
	// Workers lists the workers that have not ended on the machine, those
	// of any build. MaxWorkers and MaxSlots are the machine's limits for
	// their count and for the sum of their slots.
	Workers    []WorkerUse
	MaxWorkers int
	MaxSlots   int
	// FreeBytes is the free space of the machine's state filesystem, and
	// MinFreeBytes the free space below which the machine takes no attempt.
	FreeBytes    uint64
	MinFreeBytes uint64
	// UnallocatedBytes is the Btrfs unallocated space of the machine's
	// state filesystem; nil when the machine does not report it.
	UnallocatedBytes *uint64
	// Templates lists the sealed workspace templates of the machine, newest
	// first.
	Templates []MachineTemplate
	// Preparations is the count of source preparations that have not ended
	// there, and MaxPreparations its limit; zero for a machine that
	// prepares no sources.
	Preparations    int
	MaxPreparations int
	// Unfit says why the machine takes no new attempt and no worker of
	// one, whatever its other values; it is empty for a machine that can.
	// The controller still follows and releases the attempts there.
	Unfit string
	// CuencaRevision is the build of the machine's programs. A head takes
	// worker hosts of its own revision only; empty matches empty.
	CuencaRevision string
	// Draining is the controller's own mark (SetDrain), not the machine's.
	Draining bool
	// Head is the mark of the configuration (MachineFile.Head), not the
	// machine's. Only a head prepares sources and runs attempts, whatever
	// capacity the machine reports. Any machine can be a worker host.
	Head bool
}

// MachineTemplate is one sealed workspace template of a machine: the attempt
// whose head was sealed, the scope and project of its key, and the time of
// the seal.
type MachineTemplate struct {
	ID       string    `json:"id"`
	Scope    string    `json:"scope,omitempty"`
	Project  string    `json:"project"`
	SealedAt time.Time `json:"sealed_at"`
}

// TemplateSeal is the outcome of the seal that the controller asked of an
// attempt's head at its release: the template, or the host's reason for none.
type TemplateSeal struct {
	Template *MachineTemplate `json:"template,omitempty"`
	Reason   string           `json:"reason,omitempty"`
}

// WorkerUse is one worker on a machine: the build it serves and the
// compiler slots it holds of the machine's limit.
type WorkerUse struct {
	Attempt string
	Slots   int
}

// AttemptSpec is what a machine needs to run one attempt. It holds no build
// decision: the Lake arguments pass through.
type AttemptSpec struct {
	Frontend frontend.Name
	// Name is the attempt name. The controller gives each attempt a new
	// name, and a machine runs a name at most once.
	Name            string
	SourceFormat    string
	SourceSHA256    string
	CacheKey        string
	ToolchainSHA256 string
	// Project is the request's project. A head with per-project native cache
	// profiles selects the profile by it.
	Project     string
	WorkerCache bool
	// CriticalPath gives the driver the slot budget for the attempt.
	CriticalPath  bool
	LakeArguments []string
	CleanProject  bool
	// Publish: the attempt publishes the native cache (Attempt.Publish).
	// The build keeps its head for it, and the host may seal the head as a
	// trusted template.
	Publish bool
	// Session names the build session of the attempt (Request.Session).
	Session string
	// RetryMapSHA256 names the source object of the attempt's retry map
	// (Attempt.RetryMapSHA256); the controller stores it on the machine
	// before the start.
	RetryMapSHA256 string
	// DeadlineSeconds bounds the attempt on the machine itself, so that the
	// attempt also ends when the controller is down.
	DeadlineSeconds int
	// Workers names the machines that give worker hosts to the attempt.
	// The controller specifies their slots as a shared count or by host.
	Workers           []string
	WorkerSlots       int
	WorkerSlotsByHost map[string]int
	// MaxLateWorkers and MaxLateSlots bound the workers that join the
	// running attempt.
	MaxLateWorkers int
	MaxLateSlots   int
}

// AttemptStatus is a machine's answer about one attempt.
type AttemptStatus struct {
	// Ended is false while the attempt runs.
	Ended bool
	// Result is the build's result.json. An attempt can end without one
	// (its process was killed); the controller then abandons it.
	Result json.RawMessage
}

// Machine is one build machine as the controller uses it. An implementation
// reaches the machine's host service. Every method can be called again after
// a failure. A method that names an attempt the machine does not know
// returns an error that wraps os.ErrNotExist.
type Machine interface {
	Name() string
	Status(ctx context.Context) (MachineStatus, error)
	// HasSource reports whether the machine holds a source object. A
	// preparation's source stays there until its release.
	HasSource(ctx context.Context, digest string) (bool, error)
	// UploadSource stores the file at path as the source object digest. A
	// preparation with a patch needs the patch object there first.
	UploadSource(ctx context.Context, digest, path string) error
	// Prepare asks the machine to prepare a pinned source; the same spec
	// again answers the current status. It wraps ErrStartRefused when the
	// machine never takes this spec or the name is spent, and ErrBusy when
	// the machine has no place now.
	Prepare(ctx context.Context, spec preparation.Spec) (preparation.Status, error)
	// Preparation reports a preparation; os.ErrNotExist when unknown.
	Preparation(ctx context.Context, name string) (preparation.Status, error)
	CancelPreparation(ctx context.Context, name string) error
	// PreparationLog copies the bounded log of a preparation's sandbox.
	PreparationLog(ctx context.Context, name string, w io.Writer) error
	// ReleasePreparation frees an ended preparation and its source
	// reference; an unknown one is no error.
	ReleasePreparation(ctx context.Context, name string) error
	// Start asks the machine to run the attempt. It is a short call. The
	// machine begins the attempt before the call returns or not at all: it
	// takes no attempt whose caller has stopped waiting for the answer. A
	// second call with the same name and content changes nothing.
	Start(ctx context.Context, spec AttemptSpec) error
	Inspect(ctx context.Context, name string) (AttemptStatus, error)
	// Cancel asks the machine to stop the attempt as a cancellation.
	Cancel(ctx context.Context, name string) error
	// Log copies the attempt's build log. Its segments place the copy in
	// the stream that the build wrote; nil segments describe a copy that
	// is that stream from its start.
	Log(ctx context.Context, name string, w io.Writer) (diaglog.Segments, error)
	// LogRange opens the stream of the attempt's build log from position
	// from: a bounded range that starts at stream position start, of a
	// stream of total bytes so far. start is after from when rotation
	// overwrote the bytes between them.
	LogRange(ctx context.Context, name string, from int64) (body io.ReadCloser, start, total int64, err error)
	// RuntimeLogs copies the runtime logs of an ended attempt (the
	// coordinator's, the workers', the stubs'), as one archive.
	RuntimeLogs(ctx context.Context, name string, w io.Writer) error
	// Release frees what an attempt left on the machine: its workers, its
	// workspaces, and, on the head, its result and log. The attempt must
	// have ended there or be unknown there; a machine that gave the attempt
	// a worker host does not know the attempt and is released the same way.
	Release(ctx context.Context, name string) error
}

func (s *MachineStatus) supports(pin string, entry buildcontext.ToolchainEntry) bool {
	actual, ok := s.Toolchains[pin]
	return ok && actual.CacheKey == entry.CacheKey && actual.SHA256 == entry.SHA256
}
func (c *Controller) hasToolchains(s *MachineStatus) bool {
	if len(s.Toolchains) != len(c.config.Toolchains) {
		return false
	}
	for pin, entry := range c.config.Toolchains {
		if !s.supports(pin, entry) {
			return false
		}
	}
	return true
}
