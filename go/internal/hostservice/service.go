// Package hostservice is the HTTP API of one machine: its status, source
// objects, workspaces, workers, attempts and preparations. Deploy it on a private
// build network.
package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostslots"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// InfoVersion is the format of Info and of the host API. A caller refuses a
// host of another version.
const InfoVersion = 4

// MaxStatusTemplates bounds the templates that the status lists, so that the
// answer stays within what a client reads.
const MaxStatusTemplates = 64

type Info struct {
	Version      int                         `json:"version"`
	SourceFormat string                      `json:"source_format"`
	Toolchains   buildcontext.ToolchainTable `json:"toolchains"`
	// CuencaRevision is the build of the cuenca programs on this host
	// (buildinfo.Revision). The participants of a build must agree on it.
	CuencaRevision string `json:"cuenca_revision"`
	// UpdatePin is the ID of the installed update pin (UpdatePin); empty
	// on a host that has none.
	UpdatePin string `json:"update_pin,omitempty"`
	// Invitation is the installed invitation of an owner-managed worker
	// (Service.InvitationFile); absent on other machines.
	Topology   *InstalledTopology   `json:"topology,omitempty"`
	Invitation *InstalledInvitation `json:"invitation,omitempty"`
}

type Prepared struct {
	Record      workspace.Record         `json:"record"`
	Description buildcontext.Description `json:"description"`
}

// Status is what a caller needs to know about this machine before it places
// work here or starts maintenance. It names no path of the host's state.
type Status struct {
	Info Info `json:"info"`
	// Workers lists the workers that have not ended.
	Workers []hostexec.Status `json:"workers"`
	// MaxWorkers and MaxSlots are the host's admission limits; a worker
	// counts with its slots while it is in Workers.
	MaxWorkers int `json:"max_workers"`
	MaxSlots   int `json:"max_slots"`
	// OOMRetries counts exclusive retries across builds since the host state was created.
	OOMRetries  uint64 `json:"oom_retries"`
	MemoryWaits uint64 `json:"memory_waits"`
	// FreeBytes and TotalBytes describe the filesystem of the workspace manager's
	// state, as an unprivileged process sees it.
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
	// MinFreeBytes is the free space below which this machine takes no
	// attempt. Zero checks nothing.
	MinFreeBytes uint64 `json:"min_free_bytes"`
	// Attempts lists the attempts that have not ended, and MaxRunningAttempts is
	// their limit. A host that takes no attempts reports zero.
	Attempts           []attempt.Status `json:"attempts"`
	MaxRunningAttempts int              `json:"max_running_attempts"`
	// HeadWorkerSlots is the configured compiler capacity of each attempt on
	// this head. Nil means the launcher has not advertised its capacity.
	HeadWorkerSlots *int `json:"head_worker_slots,omitempty"`
	// Preparations lists the pinned source preparations that have not
	// ended, and MaxPreparations is their limit. A host that prepares no
	// sources reports zero. Root maintenance counts them as active work.
	Preparations    []preparation.Status `json:"preparations"`
	MaxPreparations int                  `json:"max_preparations"`
	// Templates lists the sealed workspace templates of this machine,
	// newest first. A machine whose workspace manager keeps none reports an
	// empty list.
	Templates []TemplateStatus `json:"templates"`
	// TemplatesOmitted counts the templates beyond MaxStatusTemplates that
	// the status leaves out.
	TemplatesOmitted int `json:"templates_omitted,omitempty"`
	// UnallocatedBytes is the space of the state filesystem's devices that
	// no Btrfs chunk holds yet (btrfs.Unallocated). Metadata grows only into
	// it, so a low value can fail file creation while FreeBytes is high. It
	// is absent when the filesystem is not Btrfs or the value is unknown.
	UnallocatedBytes *uint64 `json:"unallocated_bytes,omitempty"`
	// SealReserveBytes is the unallocated space that the seal of a
	// workspace template needs. Zero checks nothing.
	SealReserveBytes uint64 `json:"seal_reserve_bytes,omitempty"`
	// SystemFreeBytes and SystemTotalBytes describe the filesystem of the
	// service's SystemDirectory. They are absent when it has none.
	SystemFreeBytes  uint64 `json:"system_free_bytes,omitempty"`
	SystemTotalBytes uint64 `json:"system_total_bytes,omitempty"`
	// Disk is the state of the free-space loop of the state filesystem:
	// its target, and for each cleanup task the result of its last passes.
	// It is absent on a machine without the loop.
	Disk *diskspace.Status `json:"disk,omitempty"`
	// Cleanup is the result of the last run of each cleanup task outside
	// the loop: "sources" (source expiry), "workspaces" (expiry of released
	// workspace records; counts "stale" and "unreadable" workspaces),
	// "worker-records", "retired-stores" and "outbox-cleanup/<cache key>"
	// (counts "invalid_receipts").
	Cleanup []diskspace.CleanupStatus `json:"cleanup,omitempty"`
}

// TemplateStatus is one sealed workspace template: the attempt whose head
// was sealed, the key under which a workspace selects it, and the time of
// the seal.
type TemplateStatus struct {
	ID       string                `json:"id"`
	Key      workspace.TemplateKey `json:"key"`
	SealedAt time.Time             `json:"sealed_at"`
}

// workspaceReply clears the local selection digest (RootConfigSHA256) in the
// template key of a reply, because older controllers reject unknown fields.
// It leaves the manager's own key intact.
func workspaceReply(record workspace.Record) workspace.Record {
	if record.TemplateKey != nil {
		key := *record.TemplateKey
		key.RootConfigSHA256 = ""
		record.TemplateKey = &key
	}
	return record
}

func templateStatus(t workspace.Template) TemplateStatus {
	// The status and the seal replies omit the local selection digest
	// (workspaceReply).
	t.Key.RootConfigSHA256 = ""
	return TemplateStatus{ID: t.ID, Key: t.Key, SealedAt: t.SealedAt}
}

// SealOutcome is the answer of an attempt's release with seal=1: the
// template that the head became, or the reason why there is none.
type SealOutcome struct {
	Template *TemplateStatus `json:"template,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

// sealReason is the bounded text of a seal's failure.
func sealReason(err error) string {
	text := strings.TrimSpace(err.Error())
	if len(text) > 512 {
		text = strings.ToValidUTF8(text[:512], "")
	}
	return text
}

// templates lists the templates of the workspace manager, when it keeps any.
func (s *Service) templates() ([]workspace.Template, error) {
	lister, ok := s.Workspaces.(interface {
		Templates() ([]workspace.Template, error)
	})
	if !ok {
		return nil, nil
	}
	return lister.Templates()
}

// streamLimit bounds one long request: a stream of runtime logs or workspace
// preparation. The server's read and write limits suit short JSON requests.
const streamLimit = 4 * time.Hour

type Service struct {
	// MaintenanceLock is the lock file that the deployment's maintenance mode
	// takes, so that the host admits nothing. A request other than GET or
	// HEAD, and an expiry pass of source objects, hold it shared.
	MaintenanceLock string
	Workspaces      workspace.Manager
	Execution       *hostexec.Manager
	Sources         string
	// State is the directory whose filesystem Status reports.
	State string
	// MinFreeBytes is the free space of State's filesystem below which the
	// service takes no attempt. Zero checks nothing.
	MinFreeBytes uint64
	// Space reads the free and the total bytes of a directory's filesystem;
	// a test replaces it. Nil reads the filesystem.
	Space func(dir string) (free, total uint64, err error)
	// Attempts keeps the attempts that this machine runs as the head. A
	// service without it answers the attempt resources with "not found".
	Attempts *attempt.Store
	// HeadWorkerSlots must match the build launcher's --head-worker-slots.
	// Nil leaves the capacity unknown.
	HeadWorkerSlots *int
	// CacheProfiles is the directory of the installed native cache profiles,
	// one for each project (cacheprofiles.Load). When it is set, an attempt
	// must name a project with a valid profile there. Empty accepts any
	// project (a host without per-project profiles).
	CacheProfiles string
	// Peers names the machines that an attempt here may name as its worker
	// hosts. The build of the attempt knows their addresses.
	Peers map[string]bool
	// PeerNames reads current membership before accepting a new attempt. Deployments
	// replace the peers file atomically; running attempts keep their own snapshot.
	PeerNames func() (map[string]bool, error)
	Info      Info
	// Role gives the role of the caller of a request
	// (servicetls.Receiver.RequestRole). The role selects the routes
	// (allowed).
	Role      func(*http.Request) string
	Publisher *OutboxPublisher
	// SourceRetention is how long a source object stays after its last
	// use: its upload, a question for it, a preparation from it, or the
	// start of an attempt that names it. The source of an attempt that has
	// not ended always stays. The uploader sends the object again when it
	// is gone. Zero keeps every object.
	SourceRetention time.Duration
	// Preparations keeps the pinned source preparations of this host. A
	// service without it answers the preparation resources with "not found".
	// Only the control API roles reach them.
	Preparations *preparation.Store
	// Disk keeps the free space of State's filesystem: below its target it
	// removes the oldest templates and cache files (package diskspace).
	// Maintain runs it; nil removes nothing for space.
	Disk *diskspace.Loop
	// SealReserveBytes is the Btrfs unallocated space that the seal of a
	// workspace template needs (workspace.TemplateLimits). Status reports it.
	SealReserveBytes uint64
	// SystemDirectory is a directory on the filesystem that holds the data
	// image of State's filesystem (cuenca-host uses /var/lib). Status reports
	// its free and total bytes. Empty reports nothing.
	SystemDirectory string
	// StoresOf gives the stores of a cache key on this host. The stores of
	// a key outside Info.Toolchains go (retireStores).
	StoresOf func(key string) Stores
	// UpdatePinFile is the pin file of the software folder, which the
	// service writes when it ends for a new pin (UpdateRestart). Empty
	// answers PUT /v1/update with "not found".
	UpdatePinFile string
	// InvitationFile is the invitation file of an owner-managed worker
	// (InstalledInvitation). Info reports it. Empty reports nothing.
	InvitationFile string
	TopologyFile   string
	TopologyInbox  string
	// Now is the clock for the times of use; a test replaces it.
	Now func() time.Time
	// sources makes each use of a source object and each expiry check of an
	// object one step, so an expiry does not remove an object during its use.
	sources sync.Mutex
	// update guards updatePin, the last pin of other software that came.
	update    sync.Mutex
	updatePin *UpdatePin
	// started is the time of Handler: the start of the service.
	started time.Time
	// cleanup keeps the status of the cleanup tasks outside the loop.
	cleanup diskspace.Tasks
}

// MinSourceRetention is the least retention of source objects. A caller
// uses an object within moments of asking for it; this leaves a wide margin.
const MinSourceRetention = 10 * time.Minute

// DefaultSourceRetention is the retention of source objects in cuenca-host.
const DefaultSourceRetention = 24 * time.Hour

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// useSource reports whether the source object is here, and counts as a use
// of it: the object stays for the retention time from now.
func (s *Service) useSource(digest string) bool {
	if !buildcontext.DigestValid(digest) {
		return false
	}
	s.sources.Lock()
	defer s.sources.Unlock()
	path := filepath.Join(s.Sources, digest)
	if _, err := os.Stat(path); err != nil {
		return false
	}
	// The time of the last use is the file's modification time.
	now := s.now()
	return os.Chtimes(path, now, now) == nil
}

// ExpireSources removes the source objects that were last used longer ago
// than the retention, and what a broken upload left that long ago. It keeps
// the source of every attempt that has not ended. During host maintenance
// it removes nothing. A host that prepares sources then drops the reuse
// entries whose source is gone.
func (s *Service) ExpireSources() diskspace.Run {
	run := diskspace.Run{Start: s.now()}
	if s.SourceRetention <= 0 {
		return run
	}
	keep := map[string]bool{}
	if s.Attempts != nil {
		active, err := s.Attempts.Active()
		if err != nil {
			run.Err = err
			return run
		}
		for _, status := range active {
			record, err := s.Attempts.Load(status.Name)
			if errors.Is(err, attempt.ErrUnknown) {
				continue
			}
			if err != nil {
				// Its source is not known; nothing goes on this pass.
				run.Err = err
				return run
			}
			keep[record.Spec.SourceSHA256] = true
		}
	}
	if s.Preparations != nil {
		// A prepared source stays until the controller releases its
		// preparation, so a placement after the preparation finds it.
		refs, err := s.Preparations.Referenced()
		if err != nil {
			run.Err = err
			return run
		}
		for digest := range refs {
			keep[digest] = true
		}
	}
	if s.MaintenanceLock != "" {
		lock, err := buildcontext.Lock(s.MaintenanceLock, false, true)
		if err != nil {
			run.Skip = "host_maintenance"
			return run
		}
		defer lock.Close()
	}
	entries, err := os.ReadDir(s.Sources)
	if err != nil {
		run.Err = err
		return run
	}
	cutoff := s.now().Add(-s.SourceRetention)
	for _, e := range entries {
		object := buildcontext.DigestValid(e.Name())
		if (!object && !strings.HasPrefix(e.Name(), ".upload-")) || keep[e.Name()] {
			continue
		}
		// One object at a time, so that a use between two of them is seen.
		s.sources.Lock()
		if info, err := os.Lstat(filepath.Join(s.Sources, e.Name())); err == nil && info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(s.Sources, e.Name())); err != nil {
				run.Err = errors.Join(run.Err, err)
			} else if run.RemovedBytes += info.Size(); object {
				run.Removed++
			}
		}
		s.sources.Unlock()
	}
	if s.Preparations != nil {
		run.Err = errors.Join(run.Err, s.Preparations.PruneReuse())
	}
	return run
}

// Maintain runs the free-space loop (Disk) and, each minute until ctx ends,
// the cleanup tasks outside the loop: source expiry, workspace retirement,
// the expiry of worker records and the removal of retired stores. It also
// prunes the workspace templates by their count and age limits. The status
// reports each task (Status.Cleanup).
func (s *Service) Maintain(ctx context.Context) {
	if s.Disk != nil {
		go s.Disk.Run(ctx)
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		s.cleanup.Report("sources", s.ExpireSources())
		s.cleanup.Report("workspaces", s.ExpireWorkspaces(ctx))
		run := diskspace.Run{Start: s.now()}
		run.Removed, run.Err = s.Execution.RemoveEnded()
		s.cleanup.Report("worker-records", run)
		s.cleanup.Report("retired-stores", s.retireStores())
		if err := s.pruneTemplates(ctx); err != nil {
			slog.Warn("prune the workspace templates", "cause", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pruneTemplates keeps the template store of the workspace manager in its
// count and age limits (workspace.PruneTemplates). The manager's template
// lock makes it safe beside a build; the manager logs each template that it
// removes. The free-space loop removes templates for space.
func (s *Service) pruneTemplates(ctx context.Context) error {
	manager, ok := s.Workspaces.(interface {
		PruneTemplates(ctx context.Context, table buildcontext.ToolchainTable, generations workspace.CatalogGenerations) (int, error)
	})
	if !ok {
		return nil
	}
	// A template of another catalog generation than the installed profile (a
	// catalog that started over) is never used again. A profile without a
	// generation prunes nothing.
	var generations workspace.CatalogGenerations
	if s.CacheProfiles != "" {
		generations = func(cacheKey, project string) (string, bool) {
			profile, err := cacheprofiles.Load(filepath.Join(s.CacheProfiles, cacheKey), project)
			if err != nil {
				return "", false
			}
			return profile.CatalogGeneration, profile.CatalogGeneration != ""
		}
	}
	if _, err := manager.PruneTemplates(ctx, s.Info.Toolchains, generations); err != nil {
		return fmt.Errorf("prune the workspace templates: %w", err)
	}
	return nil
}

func (s *Service) Handler() (http.Handler, error) {
	if err := s.Info.Toolchains.Validate(true); err != nil {
		return nil, err
	}
	if s.Publisher != nil && (s.Publisher.handle == nil || s.Publisher.busy == nil) {
		return nil, fmt.Errorf("invalid cache outbox publisher")
	}
	if s.Publisher != nil {
		for _, outbox := range s.Publisher.outboxes {
			outbox.ReportTo(&s.cleanup)
		}
	}
	s.Info.Version, s.Info.CuencaRevision = InfoVersion, buildinfo.Revision()
	s.started = s.now()
	if s.HeadWorkerSlots != nil && *s.HeadWorkerSlots < 0 {
		return nil, fmt.Errorf("head worker slots must be nonnegative when advertised")
	}
	if s.SourceRetention != 0 && s.SourceRetention < MinSourceRetention {
		return nil, fmt.Errorf("the retention of source objects must be zero or at least %s", MinSourceRetention)
	}
	if s.CacheProfiles != "" {
		if err := cacheprofiles.ValidDirectory(s.CacheProfiles); err != nil {
			return nil, err
		}

	}
	if s.Role == nil || s.Workspaces == nil || s.Execution == nil || s.Info.SourceFormat != prep.RecipeFormat {
		return nil, fmt.Errorf("invalid host service configuration")
	}
	observation := s.observationHandler()
	if err := os.MkdirAll(s.Sources, 0700); err != nil {
		return nil, err
	}
	var err error
	s.Sources, err = filepath.Abs(s.Sources)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, r *http.Request) { respond(w, s.info(), nil) })
	mux.HandleFunc("HEAD /v1/sources/{digest}", func(w http.ResponseWriter, r *http.Request) {
		if !s.useSource(r.PathValue("digest")) {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("PUT /v1/sources/{digest}", s.upload)
	mux.HandleFunc("POST /v1/workspaces", s.prepare)
	mux.HandleFunc("GET /v1/workspaces/{handle}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Workspaces.Inspect(r.Context(), r.PathValue("handle"))
		respond(w, workspaceReply(v), err)
	})
	mux.HandleFunc("DELETE /v1/workspaces/{handle}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.release(r.Context(), r.PathValue("handle"))
		respond(w, workspaceReply(v), err)
	})
	mux.HandleFunc("POST /v1/workers", func(w http.ResponseWriter, r *http.Request) {
		var v hostexec.StartRequest
		if err := decode(w, r, &v); err != nil {
			respond(w, nil, err)
			return
		}
		// The answer is a Status, which has no field for the capability.
		status, err := s.Execution.Start(r.Context(), v.Spec, v.BuildToken)
		respond(w, status, err)
	})
	mux.HandleFunc("GET /v1/workers/{handle}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Execution.Inspect(r.PathValue("handle"), false)
		respond(w, v, err)
	})
	mux.HandleFunc("POST /v1/workers/{handle}/renew", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Execution.Inspect(r.PathValue("handle"), true)
		respond(w, v, err)
	})
	mux.HandleFunc("DELETE /v1/workers/{handle}", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Execution.Stop(r.Context(), r.PathValue("handle"))
		respond(w, v, err)
	})
	mux.HandleFunc("GET /v1/workers/{handle}/log", func(w http.ResponseWriter, r *http.Request) {
		f, err := s.Execution.Log(r.PathValue("handle"))
		if err != nil {
			respond(w, nil, err)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprint(f.Size))
		if _, err := io.Copy(w, f); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.status()
		respond(w, v, err)
	})
	if s.Preparations != nil {
		// Only the control API roles reach them (allowed); write methods
		// hold the maintenance lock shared, like attempt starts.
		mux.Handle("/v1/preparations/", preparation.Handler(s.Preparations))
	}
	mux.HandleFunc("PUT /v1/update", s.putUpdate)
	mux.HandleFunc("PUT /v1/topology", s.putTopology)
	mux.HandleFunc("PUT /v1/attempts/{name}", s.startAttempt)
	mux.HandleFunc("GET /v1/attempts/{name}", func(w http.ResponseWriter, r *http.Request) {
		if s.Attempts == nil {
			respond(w, nil, os.ErrNotExist)
			return
		}
		v, err := s.Attempts.Inspect(r.PathValue("name"))
		respondAttempt(w, v, err)
	})
	mux.HandleFunc("PUT /v1/attempts/{name}/workers", s.admitAttempt)
	mux.HandleFunc("POST /v1/attempts/{name}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if s.Attempts == nil {
			respond(w, nil, os.ErrNotExist)
			return
		}
		v, err := s.Attempts.Cancel(r.PathValue("name"))
		respondAttempt(w, v, err)
	})
	mux.HandleFunc("GET /v1/attempts/{name}/log", func(w http.ResponseWriter, r *http.Request) {
		if s.Attempts == nil {
			respond(w, nil, os.ErrNotExist)
			return
		}
		if _, err := s.Attempts.Load(r.PathValue("name")); err != nil {
			respondAttempt(w, nil, err)
			return
		}
		f, err := s.Attempts.OpenLog(r.PathValue("name"))
		if errors.Is(err, os.ErrNotExist) {
			// The build wrote no build log, or the build replaced it
			// with a link or a special file.
			respond(w, nil, os.ErrNotExist)
			return
		}
		if err != nil {
			respondAttempt(w, nil, err)
			return
		}
		defer f.Close()
		view, err := diaglog.OpenView(f.Name())
		if err != nil {
			respondAttempt(w, nil, err)
			return
		}
		defer view.Close()
		size := view.Size
		var reader io.Reader = view
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		q := r.URL.Query()
		switch {
		case q.Has("from"):
			// A follower's range: the stream from a position, at most
			// MaxLogRange bytes of one segment.
			from, err := strconv.ParseInt(q.Get("from"), 10, 64)
			if err != nil || from < 0 {
				http.Error(w, "invalid log position", http.StatusBadRequest)
				return
			}
			offset, start, n := view.Segments().Locate(from, MaxLogRange)
			reader, size = view.Section(offset, n), n
			w.Header().Set(LogStartHeader, strconv.FormatInt(start, 10))
			w.Header().Set(LogTotalHeader, strconv.FormatInt(view.Total, 10))
		case q.Get("view") == "": // All retained diagnostics, including rotated tails.
			w.Header().Set(LogSegmentsHeader, view.Segments().String())
		case q.Get("view") == "bounded":
			if size <= attempt.MaxRuntimeLogBytes {
				w.Header().Set(LogSegmentsHeader, view.Segments().String())
			}
			reader, size, err = view.Bounded(attempt.MaxRuntimeLogBytes)
			if err != nil {
				respondAttempt(w, nil, err)
				return
			}
		default:
			http.Error(w, "unknown build log view", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(size))
		if _, err := io.Copy(w, reader); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("GET /v1/attempts/{name}/runtime-logs", func(w http.ResponseWriter, r *http.Request) {
		if s.Attempts == nil {
			respond(w, nil, os.ErrNotExist)
			return
		}
		// The first error comes before the first byte of the stream.
		if status, err := s.Attempts.Inspect(r.PathValue("name")); err != nil || status.State != attempt.StateEnded {
			if err == nil {
				err = fmt.Errorf("attempt %s: %w", r.PathValue("name"), attempt.ErrRunning)
			}
			respondAttempt(w, nil, err)
			return
		}
		limit := http.NewResponseController(w)
		_ = limit.SetWriteDeadline(time.Now().Add(streamLimit))
		w.Header().Set("Content-Type", "application/x-tar")
		if err := s.Attempts.RuntimeLogs(r.PathValue("name"), w); err != nil {
			// The stream is cut; the caller's reader finds no end of the archive.
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("GET /v1/attempts/{name}/cache/{kind}", func(w http.ResponseWriter, r *http.Request) {
		if s.Attempts == nil {
			respond(w, nil, os.ErrNotExist)
			return
		}
		// The evidence is served only after its artifacts are in the store.
		if err := s.reclaimAttemptCache(r.PathValue("name")); errors.Is(err, errEvidencePending) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		} else if err != nil {
			respondAttempt(w, nil, err)
			return
		}
		f, size, err := s.Attempts.OpenCacheFile(r.PathValue("name"), r.PathValue("kind"))
		if errors.Is(err, os.ErrNotExist) {
			// Lake can end before it exports these optional evidence files.
			// Keep absence distinct from a host fault so preservation can finish.
			respond(w, nil, os.ErrNotExist)
			return
		}
		if err != nil {
			respondAttempt(w, nil, err)
			return
		}
		defer f.Close()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(streamLimit))
		w.Header().Set("Content-Type", "application/octet-stream")
		if _, err = io.CopyN(w, f, size); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("DELETE /v1/attempts/{name}", s.releaseAttempt)
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.deleteSession)
	mux.HandleFunc("POST /v1/attempts/{name}/outbox-release", s.releaseOutbox)
	roleOf := s.Role
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role := roleOf(r)
		if role == servicetls.RoleAdmin && !sameMachine(r) {
			role = ""
		}
		if !allowed(role, r.URL.Path) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		// Observation only reads and takes no lock.
		if observationRoute(r.URL.Path) {
			observation.ServeHTTP(w, r)
			return
		}
		publisherRoute := publisherPath(r.URL.Path)
		if publisherRoute && s.Publisher == nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		readOnly := publisherRoute && readOnlyPublisher(r)
		if s.MaintenanceLock != "" && r.Method != http.MethodGet && r.Method != http.MethodHead && !readOnly {
			lock, err := buildcontext.Lock(s.MaintenanceLock, false, true)
			if err != nil {
				w.Header().Set("Retry-After", "1")
				http.Error(w, "host admission is closed for maintenance", http.StatusServiceUnavailable)
				return
			}
			defer lock.Close()
		}
		if publisherRoute {
			s.Publisher.serve(w, r)
		} else {
			mux.ServeHTTP(w, r)
		}
	}), nil
}

// allowed reports whether a caller role reaches a path:
//
//	observation routes (ObservationPrefix)   observer, admin
//	cache outbox and store routes            cache, admin
//	PUT /v1/update and /v1/topology          controller
//	the routes of a head (headRoute)         controller, head, admin
//	every other route (the control API)      controller, admin
//
// A new route is thus for the controller only. The role admin is the
// machine's own certificate; the handler gives it only to a caller on the
// same machine (sameMachine). An empty role reaches nothing.
func allowed(role, path string) bool {
	switch {
	case path == "/v1/update" || path == "/v1/topology":
		return role == servicetls.RoleController
	case role == servicetls.RoleAdmin:
		return true
	case observationRoute(path):
		return role == servicetls.RoleObserver
	case publisherPath(path):
		return role == servicetls.RoleCache
	case role == servicetls.RoleHead:
		return headRoute(path)
	}
	return role == servicetls.RoleController
}

// headRoute reports whether a head reaches a path of a peer: the routes that
// the head of an attempt calls on its workers (buildrun) to read the peer's
// information, upload sources, prepare workspaces and run workers, and the
// status (GET only), which the activation of an owner-managed worker reads
// from a head (deploy/scripts/owner_workers.py, ACTIVATION_PROBE).
func headRoute(path string) bool {
	under := func(prefix string) bool { return path == prefix || strings.HasPrefix(path, prefix+"/") }
	return path == "/v1/info" || path == "/v1/status" || strings.HasPrefix(path, "/v1/sources/") || under("/v1/workspaces") || under("/v1/workers")
}

// sameMachine reports whether a request comes from this machine: its remote
// address is a loopback address or the local address of its connection.
func sameMachine(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	remote, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	remote = remote.Unmap()
	if remote.IsLoopback() {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	addr, err := netip.ParseAddrPort(local.String())
	return err == nil && addr.Addr().Unmap() == remote
}

func (s *Service) prepare(w http.ResponseWriter, r *http.Request) {
	var spec workspace.Spec
	if err := decode(w, r, &spec); err != nil {
		respond(w, nil, err)
		return
	}
	if err := spec.Validate(); err != nil {
		respond(w, nil, err)
		return
	}
	entry, installed := s.Info.Toolchains.ForCacheKey(spec.CacheKey)
	root, err := spec.Frontend.Root(entry.Directory)
	if err != nil || !installed || spec.ToolchainSHA256 != entry.SHA256 || spec.Source.Format != s.Info.SourceFormat || spec.ToolchainRoot != root || len(spec.Environment) != 0 || spec.Source.Location != "sha256:"+spec.Source.SHA256 {
		respond(w, nil, fmt.Errorf("request differs from the host runtime or source contract"))
		return
	}
	if err := frontend.CheckInstallation(spec.ToolchainRoot); err != nil {
		respond(w, nil, err)
		return
	}
	spec.Source.Location = filepath.Join(s.Sources, spec.Source.SHA256)
	if spec.CachePreparation != nil {
		input := *spec.CachePreparation
		if input.Location != "sha256:"+input.SHA256 {
			respond(w, nil, fmt.Errorf("cache preparation must name an uploaded object"))
			return
		}
		input.Location = filepath.Join(s.Sources, input.SHA256)
		spec.CachePreparation = &input
		if !s.useSource(input.SHA256) {
			respond(w, nil, fmt.Errorf("cache preparation object is missing"))
			return
		}
	}
	// The preparation reads the objects now; they stay for it.
	s.useSource(spec.Source.SHA256)
	// A source checkout or native cache restore can exceed the
	// server's short JSON write timeout. Keep the bounded request read above,
	// then allow preparation to finish and return its record. The operation
	// still ends on client cancellation or the host's long-request limit.
	ctx, cancel := context.WithTimeout(r.Context(), streamLimit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	record, err := s.Workspaces.Prepare(ctx, spec)
	if err != nil {
		respond(w, nil, err)
		return
	}
	description, useLock, err := buildcontext.Acquire(record.DescriptionFile)
	if useLock != nil {
		defer useLock.Close()
	}
	description.RootConfigSHA256 = ""
	respond(w, Prepared{Record: workspaceReply(record), Description: description}, err)
}

func (s *Service) status() (Status, error) {
	v := Status{Info: s.info(), Workers: s.Execution.Active(), HeadWorkerSlots: s.HeadWorkerSlots}
	if v.Workers == nil {
		v.Workers = []hostexec.Status{}
	}
	limits := s.Execution.Limits()
	v.MaxWorkers, v.MaxSlots = limits.Workers, limits.Slots
	v.OOMRetries = hostslots.Retries(limits.HostSlotsDir)
	v.MemoryWaits = hostslots.MemoryWaits(limits.HostSlotsDir)
	v.Attempts = []attempt.Status{}
	if s.Attempts != nil {
		active, err := s.Attempts.Active()
		if err != nil {
			return v, err
		}
		v.Attempts, v.MaxRunningAttempts = active, s.Attempts.MaxRunningAttempts
	}
	v.Preparations = []preparation.Status{}
	if s.Preparations != nil {
		active, err := s.Preparations.Active()
		if err != nil {
			return v, err
		}
		v.Preparations, v.MaxPreparations = active, s.Preparations.MaxActive()
	}
	v.MinFreeBytes = s.MinFreeBytes
	if s.State != "" {
		var err error
		if v.FreeBytes, v.TotalBytes, err = s.space(); err != nil {
			return v, err
		}
		if unallocated, err := btrfs.Unallocated(s.State); err == nil {
			v.UnallocatedBytes = &unallocated
		}
		v.SealReserveBytes = s.SealReserveBytes
		if s.SystemDirectory != "" {
			if free, total, err := s.measure(s.SystemDirectory); err == nil {
				v.SystemFreeBytes, v.SystemTotalBytes = free, total
			}
		}
	}
	if s.Disk != nil {
		disk := s.Disk.Status()
		v.Disk = &disk
	}
	v.Cleanup = s.cleanup.Status()
	v.Templates = []TemplateStatus{}
	templates, err := s.templates()
	if err != nil {
		return v, err
	}
	for _, t := range templates {
		if len(v.Templates) == MaxStatusTemplates {
			v.TemplatesOmitted++
			continue
		}
		v.Templates = append(v.Templates, templateStatus(t))
	}
	return v, nil
}

// space reads the free and the total bytes of State's filesystem, as an
// unprivileged process sees them.
func (s *Service) space() (free, total uint64, err error) {
	return s.measure(s.State)
}

// measure reads the free and the total bytes of a directory's filesystem
// with Space, or else with statfs.
func (s *Service) measure(dir string) (free, total uint64, err error) {
	if s.Space != nil {
		return s.Space(dir)
	}
	return diskspace.Measure(dir)
}

// upload stores a source object after it checks the digest. It links a synced
// temporary file to the digest's name, so concurrent retries are safe and a
// later upload does not replace the bytes.
func (s *Service) upload(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("digest")
	if !buildcontext.DigestValid(digest) {
		respond(w, nil, fmt.Errorf("invalid source digest"))
		return
	}
	f, err := os.CreateTemp(s.Sources, ".upload-*")
	if err != nil {
		respond(w, nil, err)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, hash), http.MaxBytesReader(w, r.Body, 8<<30))
	if err == nil && hex.EncodeToString(hash.Sum(nil)) != digest {
		err = fmt.Errorf("source digest mismatch")
	}
	if err == nil {
		err = f.Chmod(0400)
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		// The upload counts as a use, also of an object that was here.
		s.sources.Lock()
		err = os.Link(f.Name(), filepath.Join(s.Sources, digest))
		if errors.Is(err, os.ErrExist) {
			err = nil
		}
		if now := s.now(); err == nil {
			err = os.Chtimes(filepath.Join(s.Sources, digest), now, now)
		}
		s.sources.Unlock()
	}
	if err != nil {
		respond(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// startAttempt takes an attempt for this machine. The attempt's build runs
// outside this service: the store leaves a start file for the host.
func (s *Service) startAttempt(w http.ResponseWriter, r *http.Request) {
	if s.Attempts == nil {
		respond(w, nil, os.ErrNotExist)
		return
	}
	var spec attempt.Spec
	if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, 512<<10), &spec); err != nil {
		respondAttempt(w, nil, fmt.Errorf("%w: %w", attempt.ErrInvalid, err))
		return
	}
	err := spec.Validate()
	if err == nil && spec.Name != r.PathValue("name") {
		err = fmt.Errorf("%w: the name differs from the resource", attempt.ErrInvalid)
	}
	if err == nil {
		// An attempt that is here already is answered from its record: a
		// second send of its start must not fail because the machine has
		// changed since the first one.
		if _, e := s.Attempts.Load(spec.Name); errors.Is(e, attempt.ErrUnknown) {
			err = s.canRun(spec)
		}
	}
	if err != nil {
		respondAttempt(w, nil, err)
		return
	}
	v, err := s.Attempts.Accept(r.Context(), spec)
	respondAttempt(w, v, err)
}

// errRefused marks what this machine will not run as things are. Another
// machine may be able to.
var errRefused = errors.New("this machine does not run the attempt")

// canRun checks an attempt against the machine, before the store writes
// anything.
func (s *Service) canRun(spec attempt.Spec) error {
	refuse := func(text string) error { return fmt.Errorf("%w: %s", errRefused, text) }
	entry, installed := s.Info.Toolchains.ForCacheKey(spec.CacheKey)
	if !installed || spec.ToolchainSHA256 != entry.SHA256 {
		return refuse("its cache key or toolchain archive is not installed")
	}
	root, err := spec.Frontend.Root(entry.Directory)
	if err != nil {
		return refuse(err.Error())
	}
	if err := frontend.CheckInstallation(root); err != nil {
		return refuse(fmt.Sprintf("%s: %v", spec.CacheKey, err))
	}
	if spec.SourceFormat != s.Info.SourceFormat {
		return refuse("it is for another source format")
	}
	if s.CacheProfiles != "" {
		// The build selects the same profile; an attempt that it could not
		// run fails here, before any preparation.
		if spec.Project == "" {
			return refuse("it names no project, and this machine keeps native caches by project")
		}
		// The head's sandboxed Lake needs the isolated mappings that only the
		// frozen worker-cache preparation gives it.
		if !spec.WorkerCache {
			return refuse("a native cache project on this machine needs worker_cache")
		}
		if _, err := cacheprofiles.Load(filepath.Join(s.CacheProfiles, spec.CacheKey), spec.Project); errors.Is(err, cacheprofiles.ErrUnknownProject) {
			return refuse("no native cache profile of the project " + spec.Project + " is installed here")
		} else if err != nil {
			return err
		}
	}
	// The host's launcher starts no build below its reserve.
	if s.MinFreeBytes > 0 {
		free, _, err := s.space()
		if err != nil {
			return err
		}
		if free < s.MinFreeBytes {
			return refuse("this machine is short of free space")
		}
	}
	// From here the object stays: it is in use now, and the attempt keeps
	// it from its acceptance to its end.
	if !s.useSource(spec.SourceSHA256) {
		return refuse("its source object is not here")
	}
	peers := s.Peers
	if s.PeerNames != nil {
		var err error
		peers, err = s.PeerNames()
		if err != nil {
			return fmt.Errorf("read worker peers: %w", err)
		}
	}
	for _, worker := range spec.Workers {
		if !peers[worker] {
			return refuse("the worker host " + worker + " is not known here")
		}
	}
	return nil
}

// respondAttempt answers for the attempt resources. A refusal that the
// caller can act on has its own status; a fault of this host has 500, and
// says nothing about the attempt.
func respondAttempt(w http.ResponseWriter, v any, err error) {
	code := http.StatusInternalServerError
	switch {
	case err == nil:
		respond(w, v, nil)
		return
	case errors.Is(err, attempt.ErrUnknown):
		// A file that the host misses for another reason is its fault.
		code = http.StatusNotFound
	case errors.Is(err, attempt.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, attempt.ErrFull):
		code = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, errRefused), errors.Is(err, attempt.ErrConflict), errors.Is(err, attempt.ErrUsed),
		errors.Is(err, attempt.ErrRunning), errors.Is(err, attempt.ErrOver):
		code = http.StatusConflict
	}
	http.Error(w, strings.TrimSpace(err.Error()), code)
}

// releaseAttempt frees what the build of this name left on this machine: its
// workers, its workspaces, the logs of its workers, and the record of the
// attempt with its result and log. The machine need not have been the head of
// the build: a worker host of a build whose head was lost is cleaned up the
// same way.
//
// With the query seal=1 the host first seals the head workspace of the
// attempt as a template. The caller asks for it when the attempt's cache
// publication was accepted, which only the caller knows. The host decides
// from its own record whether the build can be a template and in which
// scope (sealScope). A seal that fails is logged, and the release continues.
// The answer of such a release is its SealOutcome; a release that is sent
// again answers the same template.
//
// A head sealed in the scope of a build session stays: it is the session's
// live workspace, which the session's next build takes (workspace takeLive).
// The older templates of the scope go, with their live workspaces.
func (s *Service) releaseAttempt(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !attempt.ValidName(name) {
		respond(w, nil, os.ErrNotExist)
		return
	}
	if s.Attempts != nil {
		status, err := s.Attempts.Inspect(name)
		if err == nil && status.State != attempt.StateEnded {
			err = fmt.Errorf("attempt %s: %w", name, attempt.ErrRunning)
		}
		if err != nil && !errors.Is(err, attempt.ErrUnknown) {
			respondAttempt(w, nil, err)
			return
		}
	}
	var outcome *SealOutcome
	keep := ""
	if r.URL.Query().Get("seal") == "1" {
		if t, err := s.seal(r.Context(), name); err != nil {
			slog.Info("no template sealed", "attempt", name, "cause", err)
			outcome = &SealOutcome{Reason: sealReason(err)}
		} else {
			slog.Info("template sealed", "attempt", name, "scope", t.Key.Scope, "project", t.Key.Project, "sealed_at", t.SealedAt)
			sealed := templateStatus(t)
			outcome = &SealOutcome{Template: &sealed}
			if t.Key.Scope != workspace.TrustedScope {
				keep = workspace.Spec{AttemptID: name, ParticipantID: workspace.HeadParticipant}.Handle()
				if err := s.deleteScope(r.Context(), t.Key.Scope, name); err != nil {
					slog.Warn("remove the older states of a session", "attempt", name, "scope", t.Key.Scope, "cause", err)
				}
			}
		}
	}
	var failed error
	for _, handle := range workspace.AttemptHandles(name) {
		// A worker holds the use lock of its workspace until it has stopped.
		if _, err := s.Execution.Stop(r.Context(), handle); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, fmt.Errorf("stop the worker of %s: %w", handle, err))
			continue
		}
		if handle == keep {
			continue
		}
		if _, err := s.release(r.Context(), handle); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, fmt.Errorf("release %s: %w", handle, err))
		}
	}
	if failed == nil && s.Attempts != nil {
		// The record goes last: while it is there, a caller can ask again.
		failed = s.Attempts.Remove(name)
	}
	if failed != nil {
		respondAttempt(w, nil, failed)
		return
	}
	if outcome != nil {
		respond(w, outcome, nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// release releases a workspace and then deletes the log of its worker, when
// the worker has ended. The record of the worker stays. A build fetches
// the log of a worker before it releases the worker's workspace.
func (s *Service) release(ctx context.Context, handle string) (workspace.Record, error) {
	v, err := s.Workspaces.Release(ctx, handle)
	if err != nil {
		return v, err
	}
	if err := s.Execution.DeleteLog(handle); err != nil {
		return v, fmt.Errorf("delete the log of the worker of %s: %w", handle, err)
	}
	return v, nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	return buildcontext.Decode(http.MaxBytesReader(w, r.Body, 128<<10), v)
}

func respond(w http.ResponseWriter, v any, err error) {
	if err != nil {
		// 409 says that the host will not do this as things are. Most
		// errors of the workspace manager and of the supervisor arrive here without
		// a kind of their own.
		code := http.StatusConflict
		switch {
		case errors.Is(err, os.ErrNotExist):
			code = http.StatusNotFound
		}
		http.Error(w, strings.TrimSpace(err.Error()), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// seal makes a template from the head workspace of an ended attempt, in the
// scope that sealScope gives. An attempt that already has its template gets
// it again: the first release may have sealed, and its answer may be lost.
func (s *Service) seal(ctx context.Context, name string) (workspace.Template, error) {
	sealer, ok := s.Workspaces.(interface {
		Seal(ctx context.Context, handle, scope string) (workspace.Template, error)
	})
	if !ok {
		return workspace.Template{}, fmt.Errorf("this host's workspace manager seals no templates")
	}
	if templates, err := s.templates(); err == nil {
		for _, t := range templates {
			if t.ID == name {
				return t, nil
			}
		}
	}
	scope, err := s.sealScope(name)
	if err != nil {
		return workspace.Template{}, err
	}
	return sealer.Seal(ctx, workspace.Spec{AttemptID: name, ParticipantID: workspace.HeadParticipant}.Handle(), scope)
}

// sealScope decides, from this host's own record of the attempt, whether
// the attempt's head can be a template, and returns the template scope. The
// host owns these facts of a seal; the caller owns only the accepted
// publication or the session, and the workspace manager only the mechanics.
//
//   - Trust: the attempt publishes (attempt.Spec.Publish), so it built a
//     pushed commit that the controller trusts. Its head goes to
//     workspace.TrustedScope, which every build of the project selects
//     from. A session attempt's head goes to the scope of its session,
//     which only the session's builds select from.
//   - The build: a publishing build built from the project's maps (no
//     --no-build, no clean_project), with no Lake option that changes the
//     configuration or Lake's trust in its traces (configStableArguments),
//     and succeeded. It may name targets: its outputs are current by Lake's
//     traces, and the template key names the root configuration
//     (workspace.TemplateKey), so a library that a later configuration
//     drops never comes from the template. A session keeps every build, as
//     a local workspace does: named targets, a clean build, and a build
//     that failed in Lake. Lake decides what the next build compiles. The
//     workspace manager seals only a retained head with a complete key, and
//     a build retains only a head whose Lake ran to its end (buildrun
//     headReusable); a killed or cancelled build is no template.
func (s *Service) sealScope(name string) (string, error) {
	if s.Attempts == nil {
		return "", fmt.Errorf("this host keeps no attempts")
	}
	record, err := s.Attempts.Load(name)
	if err != nil {
		return "", err
	}
	switch {
	case record.Spec.Session != "":
		return record.Spec.Session, nil
	case slices.Contains(record.Spec.LakeArguments, "--no-build"):
		return "", fmt.Errorf("the attempt ran Lake with --no-build")
	case !configStableArguments(record.Spec.LakeArguments):
		return "", fmt.Errorf("the attempt ran Lake with an option that changes its configuration or traces")
	case record.Spec.RetryMapSHA256 != "":
		return "", fmt.Errorf("the attempt had a private retry map")
	case record.Spec.CleanProject:
		return "", fmt.Errorf("the attempt was a clean build")
	case !record.Spec.Publish:
		return "", fmt.Errorf("the attempt does not publish, so its head is not trusted")
	}
	status, err := s.Attempts.Inspect(name)
	if err != nil {
		return "", err
	}
	var result struct {
		State         string `json:"state"`
		BuildExitCode *int   `json:"build_exit_code"`
	}
	if json.Unmarshal(status.Result, &result) != nil || result.State != "succeeded" || result.BuildExitCode == nil || *result.BuildExitCode != 0 {
		return "", fmt.Errorf("the attempt's build did not succeed")
	}
	return workspace.TrustedScope, nil
}

// The controller accepts targets and --wfail. An unknown option may
// change the configuration or how Lake checks traces.
func configStableArguments(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") && arg != "--wfail" {
			return false
		}
	}
	return true
}

// deleteSession removes what a build session keeps on this host: the
// templates of its scope and their live workspaces. The controller asks for
// it when the session ends, after the release of its last attempt.
func (s *Service) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !attempt.ValidName(id) {
		respond(w, nil, os.ErrNotExist)
		return
	}
	if err := s.deleteScope(r.Context(), id, ""); err != nil {
		respond(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteScope removes the templates of a scope except keep, when the
// workspace manager keeps templates.
func (s *Service) deleteScope(ctx context.Context, scope, keep string) error {
	manager, ok := s.Workspaces.(interface {
		DeleteScope(ctx context.Context, scope, keep string) (int, error)
	})
	if !ok {
		return nil
	}
	_, err := manager.DeleteScope(ctx, scope, keep)
	return err
}
