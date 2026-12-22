// Package workspace prepares and releases the private workspace of one
// build participant. Build targets, job scheduling and build results belong
// to the caller. A handle survives process restarts, and Prepare refuses a
// released handle.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"golang.org/x/sys/unix"
)

// Version is the format version of the workspace spec.
const Version = 1

// RecordVersion is the format version of the workspace record (record.json).
const RecordVersion = 2

type Source struct {
	Format   string `json:"format"`
	Location string `json:"location"`
	SHA256   string `json:"sha256"`
}

type Spec struct {
	Frontend        frontend.Name     `json:"frontend,omitempty"`
	Version         int               `json:"version"`
	AttemptID       string            `json:"attempt_id"`
	ParticipantID   string            `json:"participant_id"`
	Source          Source            `json:"source"`
	ToolchainSHA256 string            `json:"toolchain_sha256"`
	CacheKey        string            `json:"cache_key"`
	ToolchainRoot   string            `json:"toolchain_root"`
	Environment     map[string]string `json:"environment,omitempty"`
	// CachePreparation pins native Lake mappings for a seedless worker.
	// The object contains no compiled outputs or upload credentials.
	CachePreparation *Source `json:"cache_preparation,omitempty"`
	// TemplateProject asks for a head workspace that starts from a template
	// of this project (template.go) and that can be sealed as one. Empty
	// asks for an empty start: workers, and builds without a project.
	TemplateProject string `json:"template_project,omitempty"`
	// TemplateScopes lists the template scopes that the workspace may start
	// from, most preferred first. Empty selects from TrustedScope only. A
	// scope other than TrustedScope names its owner.
	TemplateScopes []string `json:"template_scopes,omitempty"`
	// CatalogGeneration is the generation of the project's native cache
	// catalog (buildcontext.CacheProfile). The workspace starts only from a
	// template of the same generation, and a seal records it.
	CatalogGeneration string `json:"catalog_generation,omitempty"`
}

// templateScopes is the selection order of the spec's template scopes.
func (r Spec) templateScopes() []string {
	if len(r.TemplateScopes) == 0 {
		return []string{TrustedScope}
	}
	return r.TemplateScopes
}

type Record struct {
	Version         int    `json:"version"`
	Handle          string `json:"handle"`
	State           string `json:"state"` // preparing, ready, releasing, released
	Spec            Spec   `json:"spec"`
	DescriptionFile string `json:"description_file,omitempty"`
	// Retained marks a head workspace that its build kept on purpose
	// (buildrun). A workspace that is only "ready" (after a crashed build
	// or a failed archive) can hold outputs that do not belong to their
	// traces. Retained is a fact of the build's end. It says nothing of
	// trust in the build's source: the caller of Seal decides that with
	// the scope.
	Retained bool `json:"retained,omitempty"`
	// CachePreparation records completed native cache warmup, including
	// cache misses that the execution transport will fill on demand.
	CachePreparation *buildcontext.CachePreparation `json:"cache_preparation,omitempty"`
	// Template is the ID of the template that the data started from.
	// TemplateMiss is the reason why a workspace that asked for a template
	// (Spec.TemplateProject) started empty: one of the TemplateMiss
	// constants. Both are empty for a workspace that asked for none.
	Template     string `json:"template,omitempty"`
	TemplateMiss string `json:"template_miss,omitempty"`
	// TemplateStart says how the data started from Template: one of the
	// TemplateStart constants.
	TemplateStart string `json:"template_start,omitempty"`
	// TemplateKey is the key under which Seal stores this workspace, in the
	// scope that Seal's caller gives; its own scope is empty. It is set when
	// the spec asks for templates and the materializer gave the dependency
	// identity.
	TemplateKey *TemplateKey `json:"template_key,omitempty"`
}

type Manager interface {
	Prepare(context.Context, Spec) (Record, error)
	Inspect(context.Context, string) (Record, error)
	Release(context.Context, string) (Record, error)
}

// Materialize creates destination and returns the layout paths relative to
// it. It must verify the source digest before it returns and keep all
// writable files below destination. The toolchain is installed separately and
// stays unchanged.
type Materialize func(context.Context, Spec, string) (buildcontext.Description, error)

type Local struct {
	root           string
	materialize    Materialize
	templateLimits TemplateLimits
}

func (p *Local) StateDirectory() string { return p.root }

func NewLocal(root string, materialize Materialize) (*Local, error) {
	if root == "" {
		return nil, fmt.Errorf("workspace manager state directory is required")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return &Local{root: root, materialize: materialize, templateLimits: DefaultTemplateLimits()}, nil
}

func (r Spec) Validate() error {
	if err := r.Frontend.Validate(); err != nil {
		return err
	}
	if r.CachePreparation != nil {
		cache := r.CachePreparation
		if cache.Format != CachePreparationFormat || !buildcontext.DigestValid(cache.SHA256) || cache.Location == "" || r.ParticipantID == HeadParticipant {
			return fmt.Errorf("native cache preparation needs a pinned bundle and a seedless worker")
		}
	}
	if r.TemplateProject != "" && (r.ParticipantID != HeadParticipant || attemptid.Validate(r.TemplateProject) != nil) {
		return fmt.Errorf("only a head workspace takes a template project")
	}
	if !buildcontext.CatalogGenerationValid(r.CatalogGeneration) {
		return fmt.Errorf("invalid catalog generation")
	}
	if len(r.TemplateScopes) > MaxTemplateScopes {
		return fmt.Errorf("a workspace names at most %d template scopes", MaxTemplateScopes)
	}
	for _, scope := range r.TemplateScopes {
		if r.TemplateProject == "" || scope != TrustedScope && attemptid.Validate(scope) != nil {
			return fmt.Errorf("template scopes need a template project and valid names")
		}
	}
	if r.Version != Version || r.AttemptID == "" || r.ParticipantID == "" || attemptid.Validate(r.AttemptID) != nil || attemptid.Validate(r.ParticipantID) != nil {
		return fmt.Errorf("invalid workspace spec identity/version")
	}
	if !buildcontext.DigestValid(r.Source.SHA256) || r.Source.Format == "" || r.Source.Location == "" || !buildcontext.CacheKeyValid(r.CacheKey) || !buildcontext.DigestValid(r.ToolchainSHA256) || !filepath.IsAbs(r.ToolchainRoot) {
		return fmt.Errorf("source, cache identity and absolute toolchain root are required")
	}
	return buildcontext.ValidateEnvironment(r.Environment)
}

// The participants of a build. Every workspace of a build belongs to one
// of them, so the attempt name gives every handle that the build can hold.
const (
	HeadParticipant = "head"
	// MaxWorkers bounds the workers of one build.
	MaxWorkers = 64
)

// WorkerParticipant names the worker number i, from 1.
func WorkerParticipant(i int) string { return fmt.Sprintf("worker-%d", i) }

// AttemptHandles lists every handle that the build of this name can hold.
func AttemptHandles(build string) []string {
	handles := []string{Spec{AttemptID: build, ParticipantID: HeadParticipant}.Handle()}
	for i := 1; i <= MaxWorkers; i++ {
		handles = append(handles, Spec{AttemptID: build, ParticipantID: WorkerParticipant(i)}.Handle())
	}
	return handles
}

// Handle derives the workspace handle from the build and the participant.
// It is the same on every retry, also after a lost response.
func (r Spec) Handle() string {
	h := sha256.Sum256([]byte(r.AttemptID + "\x00" + r.ParticipantID))
	return hex.EncodeToString(h[:])
}

// MaxTemplateScopes bounds the template scopes that one workspace names.
const MaxTemplateScopes = 8

func (r Spec) Equal(other Spec) bool {
	if len(r.Environment) == 0 {
		r.Environment = nil
	}
	if len(other.Environment) == 0 {
		other.Environment = nil
	}
	if len(r.TemplateScopes) == 0 {
		r.TemplateScopes = nil
	}
	if len(other.TemplateScopes) == 0 {
		other.TemplateScopes = nil
	}
	return reflect.DeepEqual(r, other)
}

func (p *Local) directory(handle string) (string, error) {
	if !buildcontext.DigestValid(handle) {
		return "", fmt.Errorf("invalid workspace handle")
	}
	retired := filepath.Join(p.root, "released", handle)
	if info, err := os.Lstat(filepath.Dir(retired)); err == nil && !info.IsDir() {
		return "", fmt.Errorf("invalid released workspace inventory")
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if info, err := os.Lstat(retired); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("invalid released workspace directory")
		}
		if _, err := os.Lstat(filepath.Join(p.root, handle)); !os.IsNotExist(err) {
			return "", fmt.Errorf("workspace exists in active and released inventories")
		}
		return retired, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(p.root, handle), nil
}

// Prepare adds its steps to the context's diaglog.PhaseTimes: lock,
// workspace_data, materialize (which contains the materializer's own steps),
// declared_builds, publish and worker_inputs.
//
// A spec with a template project starts from the newest template under its
// key when there is one: the data is a snapshot of the template, and the
// materializer brings its sources to the spec's source. Every failure on
// that path falls back to an empty start, and the record names the reason.
func (p *Local) Prepare(ctx context.Context, spec Spec) (Record, error) {
	var record Record
	started := time.Now()
	if len(spec.Environment) == 0 {
		spec.Environment = nil
	}
	if err := spec.Validate(); err != nil {
		return record, err
	}
	if p.materialize == nil {
		return record, fmt.Errorf("no source materializer configured")
	}
	dir, err := p.directory(spec.Handle())
	if err != nil {
		return record, err
	}
	if filepath.Dir(dir) != p.root {
		return record, errReleased
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return record, err
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return record, fmt.Errorf("invalid handle directory")
	}
	useLock, err := lockUse(dir, true)
	if err != nil {
		// Execution holds the use lock shared, so the exclusive lock fails.
		// A retry of the same request on a ready workspace holds the use
		// lock shared for a moment and returns the record; the running
		// process keeps its hold.
		record, readErr := read(dir)
		if readErr == nil && record.State == "ready" && record.Spec.Equal(spec) {
			_, active, e := buildcontext.Acquire(record.DescriptionFile)
			if active != nil {
				active.Close()
			}
			return record, e
		}
		return record, err
	}
	defer finishMutation(useLock)
	record, err = read(dir)
	if err == nil {
		if !record.Spec.Equal(spec) {
			return record, fmt.Errorf("workspace handle already names different inputs")
		}
		if record.State == "released" || record.State == "releasing" {
			return record, errReleased
		}
		if record.State == "ready" {
			_, err = buildcontext.Load(record.DescriptionFile)
			return record, err
		}
		if record.State != "preparing" {
			return record, fmt.Errorf("invalid workspace state")
		}
	} else if !os.IsNotExist(err) {
		return record, err
	} else {
		// A release can retire the handle between directory and Mkdir; the
		// directory made here then goes.
		if _, err := os.Lstat(filepath.Join(p.root, "released", spec.Handle())); err == nil {
			if err := os.RemoveAll(dir); err != nil {
				return record, err
			}
			return record, errReleased
		}
		record = Record{Version: RecordVersion, Handle: spec.Handle(), State: "preparing", Spec: spec}
		if err := save(dir, record); err != nil {
			return record, err
		}
	}
	if err := ctx.Err(); err != nil {
		return record, err
	}
	diaglog.AddPhase(ctx, "lock", started)
	started = time.Now()
	// No execution has used a preparing handle, so its data directory can be
	// built again after a failed or interrupted materialization.
	data := filepath.Join(dir, "data")
	destination := filepath.Join(data, "work")
	if err := removeTree(data); err != nil {
		return record, err
	}
	record.Template, record.TemplateMiss, record.TemplateStart, record.TemplateKey = "", "", "", nil
	var c buildcontext.Description
	if spec.TemplateProject != "" {
		record.Template, record.TemplateStart, record.TemplateMiss = p.startFromTemplate(ctx, spec, dir, data)
	}
	var cache *buildcontext.CacheProfile
	var cacheTargets []string
	// The materializer brings data to the source: first the snapshot of a
	// template when there is one, and, when that fails or there is none, an
	// empty directory.
	for {
		fromTemplate := record.Template != ""
		if !fromTemplate {
			if err := createWorkspaceData(data); err != nil {
				return record, err
			}
			// Read and pin the small cache inputs before source materialization. A
			// remote source-object retention policy may expire the upload afterward.
			if cache, cacheTargets, err = p.cachePreparation(spec, data); err != nil {
				return record, err
			}
		}
		diaglog.AddPhase(ctx, "workspace_data", started)
		started = time.Now()
		c, err = p.materialize(ctx, spec, destination)
		if err == nil && fromTemplate {
			err = forgetTemplateAttempt(destination, c)
		}
		if err == nil {
			break
		}
		if !fromTemplate {
			return record, err
		}
		if e := ctx.Err(); e != nil {
			return record, e
		}
		// The same source is materialized again from nothing; a source
		// that cannot be materialized fails there.
		slog.Warn("bring a template to the source", "attempt", spec.AttemptID, "template", record.Template, "cause", err)
		record.Template, record.TemplateStart, record.TemplateMiss = "", "", TemplateMissSync
		if err := removeTree(data); err != nil {
			return record, err
		}
	}
	diaglog.AddPhase(ctx, "materialize", started)
	if key := spec.templateKeyOf(c.DependencySourcesSHA256, c.RootConfigSHA256); spec.TemplateProject != "" && key.complete() {
		record.TemplateKey = &key
	}
	started = time.Now()
	c.Version, c.AttemptID, c.SourceSHA256 = buildcontext.FlexibleVersion, spec.AttemptID, spec.Source.SHA256
	c.ParticipantID, c.CacheKey = spec.ParticipantID, spec.CacheKey
	c.ToolchainSHA256 = spec.ToolchainSHA256
	c.EnvironmentVars = spec.Environment
	c.UseLock = filepath.Join(dir, "use.lock")
	if c.ToolchainRoot != spec.ToolchainRoot {
		return record, fmt.Errorf("materializer changed toolchain root")
	}
	if c.BuildDirectories, err = declaredBuilds(destination, c); err != nil {
		return record, err
	}
	diaglog.AddPhase(ctx, "declared_builds", started)
	if err := ctx.Err(); err != nil {
		return record, err
	}
	started = time.Now()
	filename, err := buildcontext.Publish(destination, c)
	if err != nil {
		return record, err
	}
	diaglog.AddPhase(ctx, "publish", started)
	if cache != nil {
		defer diaglog.AddPhase(ctx, "worker_inputs", time.Now())
		logDir := filepath.Join(data, "cache-preparation")
		if err := os.MkdirAll(logDir, 0700); err != nil {
			return record, err
		}
		home, tmp := filepath.Join(logDir, "home"), filepath.Join(logDir, "tmp")
		for _, path := range []string{home, tmp} {
			if err := os.Mkdir(path, 0700); err != nil {
				return record, err
			}
		}
		// Native restoration needs the runtime's curl and other local tools,
		// but must not inherit operator credentials or a user's Lake config.
		base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + tmp, "LEAN_ABORT_ON_PANIC=1"}
		log, err := diaglog.Open(filepath.Join(logDir, "lake.log"), diaglog.Default)
		if err != nil {
			return record, err
		}
		receipt, prepareErr := buildcontext.PrepareWorkerInputsLocked(ctx, filename, cacheTargets, base, cache, logDir, useLock, log, log)
		closeErr := log.Close()
		if closeErr != nil {
			receipt.LoggingError = strings.TrimSpace(receipt.LoggingError + "\nclose cache diagnostic: " + closeErr.Error())
		}
		if err := prepareErr; err != nil {
			return record, fmt.Errorf("prepare native Lake cache: %w", err)
		}
		record.CachePreparation = &receipt
	}
	record.State, record.DescriptionFile = "ready", filename
	return record, save(dir, record)
}

func (p *Local) Inspect(ctx context.Context, handle string) (Record, error) {
	var record Record
	if err := ctx.Err(); err != nil {
		return record, err
	}
	dir, err := p.directory(handle)
	if err != nil {
		return record, err
	}
	// save replaces the record with a rename, so a read during preparation
	// or execution sees a whole record.
	return read(dir)
}

func (p *Local) Release(ctx context.Context, handle string) (Record, error) {
	var record Record
	if err := ctx.Err(); err != nil {
		return record, err
	}
	dir, err := p.directory(handle)
	if err != nil {
		return record, err
	}
	useLock, err := lockUse(dir, false)
	if errors.Is(err, os.ErrNotExist) {
		// Prepare creates the use lock right after the directory. A directory
		// that holds files and no use lock has another format, and its data
		// is not "nothing there".
		if entries, e := os.ReadDir(dir); e == nil && len(entries) > 0 {
			return record, fmt.Errorf("workspace directory %s holds files but no use.lock; this program reads workspace record version %d; remove the directory", dir, RecordVersion)
		}
	}
	if err != nil {
		return record, err
	}
	defer finishMutation(useLock)
	record, err = read(dir)
	if err != nil {
		return record, err
	}
	if record.State != "released" {
		if record, err = releaseData(dir, record); err != nil {
			return record, err
		}
	}
	return record, p.retire(dir)
}

// releaseData deletes the data of a workspace and marks it released. The
// caller holds the workspace's use lock exclusively, and retires the
// workspace after it (retire).
func releaseData(dir string, record Record) (Record, error) {
	record.State = "releasing"
	if err := save(dir, record); err != nil {
		return record, err
	}
	// On Btrfs the data directory is one subvolume, and removeTree deletes
	// it with one call.
	if err := removeTree(filepath.Join(dir, "data")); err != nil {
		return record, err
	}
	record.State, record.DescriptionFile = "released", ""
	return record, save(dir, record)
}

func read(dir string) (Record, error) {
	var r Record
	f, err := os.Open(filepath.Join(dir, "record.json"))
	if err != nil {
		return r, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 128<<10 {
		return r, fmt.Errorf("invalid workspace record")
	}
	err = buildcontext.DecodeVersion(f, "workspace record "+f.Name(), RecordVersion, &r)
	if err == nil && (r.Version != RecordVersion || r.Handle != filepath.Base(dir) || r.Spec.Handle() != r.Handle) {
		err = fmt.Errorf("invalid workspace record identity")
	}
	return r, err
}

// finishMutation unlocks and closes a mutation lock. A concurrent fork holds a
// copy of an O_CLOEXEC descriptor until its exec. A mutation lock has no child
// owner, so the explicit unlock keeps an unrelated child from delaying the
// next operation. A use lock that execution holds stays locked until its
// last inherited copy closes.
func finishMutation(lock *os.File) {
	_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	_ = lock.Close()
}

func save(dir string, record Record) error {
	f, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(record)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "record.json")); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Retain marks a ready workspace as kept on purpose by the build that built
// it. No process may hold its use lock.
func (p *Local) Retain(ctx context.Context, handle string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := p.directory(handle)
	if err != nil {
		return err
	}
	useLock, err := lockUse(dir, false)
	if err != nil {
		return fmt.Errorf("workspace is missing or in use: %w", err)
	}
	defer finishMutation(useLock)
	record, err := read(dir)
	if err != nil {
		return err
	}
	if record.State != "ready" {
		return fmt.Errorf("workspace is not ready (state %s)", record.State)
	}
	record.Retained = true
	return save(dir, record)
}
