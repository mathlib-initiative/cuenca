package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"golang.org/x/sys/unix"
)

// A template is the sealed, read-only data of a retained head workspace. A
// later head workspace that selects its key starts as a writable snapshot of
// it, and the materializer then brings its sources to the new build's recipe.
// A template only saves work: Lake checks every module of the new build
// against its sources. Lake trusts an output whose trace matches, so a
// template is as trusted as the build that wrote it; the scope of its key
// keeps the trust levels apart.
//
// Each fact of a seal has one owner:
//
//   - The controller knows that the cache service accepted the attempt's
//     publication, and asks the head for the seal (controller.sealsTemplate).
//   - The host knows the build and its trust from its own record of the
//     attempt: a publishing attempt (attempt.Spec.Publish) that succeeded,
//     without --no-build and without a Lake option that changes the
//     configuration. It chooses the scope
//     (hostservice sealScope).
//   - The manager does the mechanics: the workspace is a retained head with
//     a key, the snapshot, the record, the limits. It decides no trust.
//
// The store is the directory templates/ of the manager's state:
//
//	templates/lock                 one lock for selection, sealing and removal
//	templates/<handle>/record.json the Template
//	templates/<handle>/data        the read-only snapshot
//	templates/.stage-<handle>      a seal that has not finished
//
// <handle> is the handle of the head workspace that the template came from.
// The rename of the stage publishes a template, so a stage is never used and
// the next selection or seal removes it.
//
// A template outside TrustedScope can have a live workspace: the retained head
// that it was sealed from, which its owner keeps (a build session). The next
// workspace that selects the template takes the live data itself, with a
// rename, instead of a snapshot (takeLive). The rename keeps the inodes, so the
// kernel's page cache of the files stays warm; a snapshot has new inodes. The
// removal of a template also releases its live workspace (releaseLive).
//
// Templates are a cache. The free-space loop of the host (package
// diskspace) removes whole templates of every scope by their seal time,
// together with the oldest cache files (TemplateSource). This also removes
// trusted templates, which have no age limit.

// TemplateFormat is the version of the workspace layout inside a template. A
// release that changes the layout raises it. Templates of another format are
// never selected, and the next seal or prune removes them.
const TemplateFormat = 2

const templateRecordVersion = 1

// The reasons why a workspace that asked for a template started empty.
const (
	// TemplateMissNotBtrfs: the manager's state is not on a filesystem with
	// subvolumes.
	TemplateMissNotBtrfs = "not_btrfs"
	// TemplateMissNoMatch: no template has the key of the workspace, or the
	// source gives no dependency identity.
	TemplateMissNoMatch = "no_match"
	// TemplateMissSnapshot: the snapshot of the selected template failed.
	TemplateMissSnapshot = "snapshot_error"
	// TemplateMissSync: the snapshot could not be brought to the recipe.
	TemplateMissSync = "sync_error"
)

// TemplateMisses lists every miss reason.
var TemplateMisses = []string{TemplateMissNotBtrfs, TemplateMissNoMatch, TemplateMissSnapshot, TemplateMissSync}

// How a workspace started from its template.
const (
	// TemplateStartSnapshot: the data is a new writable snapshot.
	TemplateStartSnapshot = "snapshot"
	// TemplateStartLive: the data is the live workspace of the template,
	// taken by a rename (takeLive).
	TemplateStartLive = "live"
)

// TrustedScope is the scope of the templates that every build of a project
// may start from: the sealed heads of publishing builds.
const TrustedScope = ""

// TemplateKey says which workspaces can start from a template: the same
// scope, project, cache key, archive digest, catalog generation, dependency
// sources and layout format.
type TemplateKey struct {
	Frontend frontend.Name `json:"frontend,omitempty"`
	// Scope separates templates by who may start from them and by the trust
	// in the build that wrote them. TrustedScope (empty) holds the heads of
	// publishing builds. Another scope belongs to one owner, for example a
	// build session, and only a workspace that names the scope selects it.
	Scope           string `json:"scope,omitempty"`
	Project         string `json:"project"`
	ToolchainSHA256 string `json:"toolchain_sha256"`
	CacheKey        string `json:"cache_key"`
	// CatalogGeneration is the generation of the project's catalog of
	// accepted maps. The template's Lake state holds outputs that the
	// accepted maps of its generation name. A catalog that starts over gets
	// a new generation, so its first build does not start from a template
	// whose outputs no accepted map names, and publishes every module.
	CatalogGeneration       string `json:"catalog_generation,omitempty"`
	DependencySourcesSHA256 string `json:"dependency_sources_sha256"`
	// RootConfigSHA256 identifies the root package's Lake configuration:
	// lakefile.lean and lakefile.toml with their mode, bytes, presence and
	// links (prep rootConfiguration). A library that a configuration drops
	// leaves its outputs in the template, where an import still finds them,
	// so a template serves only the configuration that it was built with.
	// Selection and seal both need it; a template without it is obsolete
	// (pruneTemplates).
	RootConfigSHA256 string `json:"root_config_sha256,omitempty"`
	Format           int    `json:"format"`
}

// complete reports whether the key names every input of a template: a
// workspace without either identity selects and seals no template.
func (k TemplateKey) complete() bool {
	return buildcontext.DigestValid(k.DependencySourcesSHA256) && buildcontext.DigestValid(k.RootConfigSHA256)
}

// Template is the record of a sealed template.
type Template struct {
	Version int `json:"version"`
	// ID is the attempt whose head workspace was sealed.
	ID  string      `json:"id"`
	Key TemplateKey `json:"key"`
	// SourceSHA256 is the source object of that attempt.
	SourceSHA256 string    `json:"source_sha256"`
	SealedAt     time.Time `json:"sealed_at"`
}

// TemplateLimits bound the template store.
type TemplateLimits struct {
	// PerKey and PerScope are the templates kept: the newest under each key
	// and the newest in each scope. The count limits of one scope never
	// remove another scope's templates; the free-space loop removes
	// templates of every scope (TemplateSource).
	PerKey, PerScope int
	// MinUnallocatedBytes is the Btrfs unallocated space that a seal needs
	// (the seal reserve). Zero checks nothing.
	MinUnallocatedBytes uint64
	// MaxScopedAge removes a template outside TrustedScope, and its live
	// workspace, that was sealed longer ago. The owner of the scope seals
	// again while it lives, so a scope whose owner is gone leaves no disk.
	// Zero keeps them.
	MaxScopedAge time.Duration
}

func DefaultTemplateLimits() TemplateLimits {
	return TemplateLimits{PerKey: 2, PerScope: 6, MinUnallocatedBytes: 16 << 30, MaxScopedAge: 8 * time.Hour}
}

// SetTemplateLimits replaces the default limits. Call it before the first use.
func (p *Local) SetTemplateLimits(limits TemplateLimits) { p.templateLimits = limits }

// templateLockWait bounds the wait for the template lock. Its holders only
// snapshot and delete subvolumes.
const templateLockWait = time.Minute

const templateStagePrefix = ".stage-"

type storedTemplate struct {
	Template
	dir string
}

func (t storedTemplate) data() string { return filepath.Join(t.dir, "data") }

func (p *Local) templatesDirectory() string { return filepath.Join(p.root, "templates") }

func (p *Local) lockTemplates(ctx context.Context) (*os.File, error) {
	if err := os.MkdirAll(p.templatesDirectory(), 0700); err != nil {
		return nil, err
	}
	return buildcontext.LockWithin(ctx, filepath.Join(p.templatesDirectory(), "lock"), true, true, templateLockWait)
}

// listTemplates returns the sealed templates, newest first. The caller holds
// the template lock. An unfinished seal and an entry without a valid record
// and snapshot are removed.
func (p *Local) listTemplates() ([]storedTemplate, error) {
	entries, err := os.ReadDir(p.templatesDirectory())
	if err != nil {
		return nil, err
	}
	var list []storedTemplate
	for _, entry := range entries {
		if entry.Name() == "lock" {
			continue
		}
		t := storedTemplate{dir: filepath.Join(p.templatesDirectory(), entry.Name())}
		err := fmt.Errorf("unfinished seal")
		if !strings.HasPrefix(entry.Name(), templateStagePrefix) {
			t.Template, err = readTemplate(t.dir)
		}
		if err == nil && !isSubvolume(t.data()) {
			err = fmt.Errorf("no snapshot")
		}
		if err != nil {
			slog.Warn("remove an unusable template", "directory", t.dir, "cause", err)
			if err := removeTree(t.dir); err != nil {
				return nil, err
			}
			continue
		}
		list = append(list, t)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].SealedAt.After(list[j].SealedAt) })
	return list, nil
}

func readTemplate(dir string) (Template, error) {
	var t Template
	f, err := os.Open(filepath.Join(dir, "record.json"))
	if err != nil {
		return t, err
	}
	defer f.Close()
	if err := buildcontext.DecodeVersion(f, "template record "+f.Name(), templateRecordVersion, &t); err != nil {
		return t, err
	}
	if t.ID == "" || t.SealedAt.IsZero() || (Spec{AttemptID: t.ID, ParticipantID: HeadParticipant}).Handle() != filepath.Base(dir) {
		return t, fmt.Errorf("invalid template record identity")
	}
	return t, nil
}

// templateKeyOf is the key in TrustedScope of a workspace of spec whose
// dependency sources have the digest dependencies and whose root Lake
// configuration has the digest rootConfig.
func (r Spec) templateKeyOf(dependencies, rootConfig string) TemplateKey {
	return TemplateKey{Frontend: r.Frontend, Project: r.TemplateProject, CacheKey: r.CacheKey, ToolchainSHA256: r.ToolchainSHA256,
		CatalogGeneration: r.CatalogGeneration, DependencySourcesSHA256: dependencies, RootConfigSHA256: rootConfig, Format: TemplateFormat}
}

// templateKey reads the key of a workspace from its source alone, before
// anything is materialized. scratch holds the private copy of the recipe for
// the time of the call. The materializer opens the recipe again, so a head
// that asks for a template copies and hashes its recipe archive twice.
func templateKey(ctx context.Context, spec Spec, scratch string) (TemplateKey, error) {
	key := spec.templateKeyOf("", "")
	if spec.Source.Format != prep.RecipeFormat {
		return key, fmt.Errorf("source format %q gives no dependency identity", spec.Source.Format)
	}
	f, err := os.Open(spec.Source.Location)
	if err != nil {
		return key, err
	}
	defer f.Close()
	recipe, err := prep.OpenRecipe(ctx, f, spec.Source.SHA256, spec.ToolchainRoot, scratch)
	if err != nil {
		return key, err
	}
	defer recipe.Close()
	key.DependencySourcesSHA256 = recipe.DependencySourcesSHA256()
	key.RootConfigSHA256 = recipe.RootConfigSHA256()
	return key, nil
}

// selectTemplate returns the template that a workspace starts from: the
// newest one under the first of keys that has any. list is ordered newest
// first and holds no template that is older than its scope lives. keys are
// ordered most preferred first.
func selectTemplate(list []storedTemplate, keys []TemplateKey) (storedTemplate, bool) {
	for _, key := range keys {
		for _, t := range list {
			if t.Key == key {
				return t, true
			}
		}
	}
	return storedTemplate{}, false
}

// expired reports whether a template is older than its scope can live
// (TemplateLimits.MaxScopedAge). A later scope can have the same name.
func (p *Local) expired(t storedTemplate) bool {
	limit := p.templateLimits.MaxScopedAge
	return t.Key.Scope != TrustedScope && limit > 0 && time.Since(t.SealedAt) > limit
}

// startFromTemplate makes data the template that selectTemplate gives for
// the scopes of spec: its live workspace when one is free (takeLive), else a
// writable snapshot. It returns the template's ID and the start, or the
// reason why data does not exist. dir is the workspace's handle directory.
func (p *Local) startFromTemplate(ctx context.Context, spec Spec, dir, data string) (id, start, miss string) {
	if !onSubvolumeFilesystem(p.root) {
		return "", "", TemplateMissNotBtrfs
	}
	key, err := templateKey(ctx, spec, dir)
	if err != nil || !key.complete() {
		// The materializer reports a source that cannot be read. A root
		// configuration with unknown inputs selects no template.
		return "", "", TemplateMissNoMatch
	}
	lock, err := p.lockTemplates(ctx)
	if err != nil {
		slog.Warn("lock the template store", "cause", err)
		return "", "", TemplateMissSnapshot
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		slog.Warn("list the templates", "cause", err)
		return "", "", TemplateMissSnapshot
	}
	list = slices.DeleteFunc(list, p.expired)
	keys := []TemplateKey{}
	for _, scope := range spec.templateScopes() {
		scoped := key
		scoped.Scope = scope
		keys = append(keys, scoped)
	}
	t, ok := selectTemplate(list, keys)
	if !ok {
		return "", "", TemplateMissNoMatch
	}
	start = TemplateStartSnapshot
	if t.Key.Scope != TrustedScope && p.takeLive(t, data) {
		start = TemplateStartLive
	} else {
		err = btrfs.Snapshot(t.data(), data)
	}
	if err == nil {
		err = keepOnlyWork(data)
	}
	if err != nil {
		slog.Warn("start from a template", "template", t.ID, "start", start, "cause", err)
		if err := removeTree(data); err != nil {
			slog.Warn("remove a failed template start", "path", data, "cause", err)
		}
		return "", "", TemplateMissSnapshot
	}
	return t.ID, start, ""
}

// takeLive moves the data of the template's live workspace to data, and
// releases that workspace. It does so only when the workspace is still the
// retained head that the template was sealed from and no process uses it.
// Nothing changes such a workspace after its seal, so its data equals the
// template. The caller holds the template lock. False means that nothing
// changed; the caller then makes a snapshot.
func (p *Local) takeLive(t storedTemplate, data string) bool {
	dir, err := p.directory(filepath.Base(t.dir))
	if err != nil {
		return false
	}
	useLock, err := lockUse(dir, false)
	if err != nil {
		return false
	}
	defer finishMutation(useLock)
	record, err := read(dir)
	live := filepath.Join(dir, "data")
	if err != nil || record.State != "ready" || !record.Retained || record.Spec.AttemptID != t.ID || !isSubvolume(live) {
		return false
	}
	// The rename comes first. A crash after it leaves a ready record without
	// data: no build prepares the handle again, a later take finds no data,
	// and the removal of the template releases the record (releaseLive).
	if err := os.Rename(live, data); err != nil {
		slog.Warn("take a live workspace", "template", t.ID, "cause", err)
		return false
	}
	record.State, record.DescriptionFile = "released", ""
	if err := save(dir, record); err != nil {
		slog.Warn("record a taken live workspace", "template", t.ID, "cause", err)
	} else if err := p.retire(dir); err != nil {
		slog.Warn("retire a taken live workspace", "template", t.ID, "cause", err)
	}
	return true
}

// keepOnlyWork removes everything from a workspace data directory except
// the materialized tree.
func keepOnlyWork(data string) error {
	entries, err := os.ReadDir(data)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "work" {
			if err := os.RemoveAll(filepath.Join(data, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// forgetTemplateAttempt removes the attempt markers of the two roots, which
// name the template's attempt in a snapshot. Publish writes them again for
// the new attempt. The materializer has already removed the template's
// workspace description (prep syncTree).
func forgetTemplateAttempt(destination string, c buildcontext.Description) error {
	var names []string
	for _, root := range []string{c.Workspace, c.LakeDir} {
		if !filepath.IsLocal(root) {
			return fmt.Errorf("invalid root")
		}
		names = append(names, filepath.Join(root, ".lake-cuenca-attempt"))
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(destination, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Seal makes a template from the data of a retained head workspace and
// returns it. The template gets the key of the workspace in the given
// scope. The caller decides the scope: TrustedScope only for a build whose
// outputs every build of the project may start from. The workspace stays as
// it is; the caller releases it. No process may hold its use lock. Seal
// also keeps the store in its count, age and key limits (pruneTemplates).
// A filesystem that is short of space gets no new template; PruneTemplates
// removes templates for space. An error means that no new template exists;
// it never damages the workspace or another template.
func (p *Local) Seal(ctx context.Context, handle, scope string) (Template, error) {
	var sealed Template
	if err := ctx.Err(); err != nil {
		return sealed, err
	}
	dir, err := p.directory(handle)
	if err != nil {
		return sealed, err
	}
	useLock, err := lockUse(dir, false)
	if err != nil {
		return sealed, fmt.Errorf("workspace is missing or in use: %w", err)
	}
	defer finishMutation(useLock)
	record, err := read(dir)
	if err != nil {
		return sealed, err
	}
	data := filepath.Join(dir, "data")
	switch {
	case scope != TrustedScope && attemptid.Validate(scope) != nil:
		return sealed, fmt.Errorf("invalid template scope")
	case record.State != "ready" || !record.Retained:
		return sealed, fmt.Errorf("workspace is not a retained head (state %s)", record.State)
	case record.TemplateKey == nil || !record.TemplateKey.complete():
		return sealed, fmt.Errorf("workspace has no template key")
	case !isSubvolume(data):
		return sealed, fmt.Errorf("workspace data is not a subvolume")
	}
	lock, err := p.lockTemplates(ctx)
	if err != nil {
		return sealed, err
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		return sealed, err
	}
	for _, t := range list {
		if t.ID == record.Spec.AttemptID {
			return t.Template, nil
		}
	}
	// Templates that no workspace of this host can use go first.
	if list, _, err = p.pruneTemplates(list, nil, nil); err != nil {
		return sealed, err
	}
	short, err := p.shortOfSpace()
	if err != nil {
		return sealed, fmt.Errorf("no template sealed: %w", err)
	}
	if short != "" {
		return sealed, fmt.Errorf("no template sealed: %s", short)
	}
	key := *record.TemplateKey
	key.Scope = scope
	sealed = Template{Version: templateRecordVersion, ID: record.Spec.AttemptID, Key: key, SourceSHA256: record.Spec.Source.SHA256, SealedAt: time.Now().UTC()}
	// The template lists the head's sources that are unchanged since the
	// manager published the workspace; a build trusts only those.
	// A list that cannot be made is empty: a build then hashes every source,
	// and the template is still worth its snapshot.
	var listed []prep.RecipeFile
	check := func(tree string) error {
		verified, err := verifiedHeadSources(ctx, record, dir, tree)
		if err != nil {
			slog.Warn("list the verified sources of a template", "attempt", record.Spec.AttemptID, "cause", err)
			verified = nil
		}
		listed = verified
		return prep.WriteTemplateFiles(tree, verified)
	}
	if err := p.sealData(data, handle, sealed, check); err != nil {
		return Template{}, err
	}
	// The workspace is the template's live workspace while its owner keeps
	// it, and a later build may take it (takeLive). It gets the same list:
	// nothing changes it between the seal and that take. Without the list
	// such a build hashes every source.
	tree := filepath.Join(data, "work")
	if err := os.Remove(filepath.Join(tree, prep.TemplateFiles)); err != nil && !os.IsNotExist(err) {
		slog.Warn("list the sources of a live workspace", "attempt", record.Spec.AttemptID, "cause", err)
	} else if err := prep.WriteTemplateFiles(tree, listed); err != nil {
		slog.Warn("list the sources of a live workspace", "attempt", record.Spec.AttemptID, "cause", err)
	}
	list = append([]storedTemplate{{Template: sealed, dir: filepath.Join(p.templatesDirectory(), handle)}}, list...)
	if _, _, err := p.pruneTemplates(list, nil, nil); err != nil {
		slog.Warn("evict templates", "cause", err)
	}
	return sealed, nil
}

// CatalogGenerations gives the installed catalog generation of a project and
// cache key (buildcontext.CacheProfile.CatalogGeneration). False means that
// the host does not know it; such a template stays.
type CatalogGenerations func(cacheKey, project string) (string, bool)

// pruneTemplates removes the templates that no workspace of this host can
// use (a retired key, obsolete archive digest, layout format or another
// catalog generation), the scoped templates older than MaxScopedAge, and
// those that the count limits do not keep. list is ordered newest first. It
// returns the templates that stay and the number removed.
func (p *Local) pruneTemplates(list []storedTemplate, table buildcontext.ToolchainTable, generations CatalogGenerations) (kept []storedTemplate, removed int, err error) {
	limits := p.templateLimits
	foreign := func(t storedTemplate) bool {
		entry, installed := table.ForCacheKey(t.Key.CacheKey)
		if t.Key.Format != TemplateFormat || !t.Key.complete() || table != nil && (!installed || entry.SHA256 != t.Key.ToolchainSHA256) {
			return true
		}
		generation, known := "", false
		if generations != nil {
			generation, known = generations(t.Key.CacheKey, t.Key.Project)
		}
		return known && generation != t.Key.CatalogGeneration
	}
	causes := map[string]string{}
	current := []storedTemplate{}
	for _, t := range list {
		switch {
		case foreign(t):
			causes[t.dir] = "retired key, obsolete archive digest, format, catalog generation or a key without a root configuration"
		case p.expired(t):
			causes[t.dir] = "older than the lifetime of a scope"
		default:
			current = append(current, t)
		}
	}
	for _, t := range surplusTemplates(current, limits) {
		causes[t.dir] = "more templates than the limits keep"
	}
	for _, t := range list {
		cause, remove := causes[t.dir]
		if remove {
			if e := p.removeTemplate(t, cause); e == nil {
				removed++
				continue
			} else {
				err = errors.Join(err, e)
			}
		}
		kept = append(kept, t)
	}
	return kept, removed, err
}

// PruneTemplates keeps the store in its limits without a seal: it removes
// unfinished seals, unusable entries, templates of retired keys, obsolete
// archive digests or formats or another catalog generation than the
// installed one (generations, which can be nil), and templates over the
// count and age limits. Host maintenance calls it once a minute, so a store
// shrinks also when no build seals. It returns the number of templates
// removed.
func (p *Local) PruneTemplates(ctx context.Context, table buildcontext.ToolchainTable, generations CatalogGenerations) (int, error) {
	if _, err := os.Lstat(p.templatesDirectory()); os.IsNotExist(err) {
		return 0, nil
	}
	lock, err := p.lockTemplates(ctx)
	if err != nil {
		return 0, err
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		return 0, err
	}
	_, removed, err := p.pruneTemplates(list, table, generations)
	return removed, err
}

// TemplateSource gives the sealed templates to the free-space loop of the
// host (package diskspace). The time of a template is its seal time. A pass
// removes at most one template: Btrfs frees the space of a deleted
// subvolume later, and the next pass measures it. The source keeps a
// template outside TrustedScope whose live workspace a process uses,
// because that data stays in any case.
func (p *Local) TemplateSource() diskspace.Source { return &templateSource{p: p} }

type templateSource struct {
	p      *Local
	window []storedTemplate
}

func (s *templateSource) Window() diskspace.Window {
	s.window = s.window[:0]
	entries, err := os.ReadDir(s.p.templatesDirectory())
	if os.IsNotExist(err) {
		return diskspace.Window{}
	}
	if err != nil {
		return diskspace.Window{Skip: "templates_unavailable"}
	}
	w := diskspace.Window{Limit: 1}
	for _, entry := range entries {
		if entry.Name() == "lock" || strings.HasPrefix(entry.Name(), templateStagePrefix) {
			continue
		}
		t := storedTemplate{dir: filepath.Join(s.p.templatesDirectory(), entry.Name())}
		if t.Template, err = readTemplate(t.dir); err != nil {
			// The next prune removes an unusable entry.
			continue
		}
		if t.Key.Scope != TrustedScope && s.p.liveInUse(entry.Name()) {
			w.Kept++
			continue
		}
		w.Candidates = append(w.Candidates, diskspace.Candidate{Time: t.SealedAt, Ref: len(s.window)})
		s.window = append(s.window, t)
	}
	return w
}

// Remove removes one template of the last window under the template lock,
// when it is still there and its live workspace is not in use. It does not
// wait for a lock, and it does not wait for Btrfs to free the space: it
// returns zero bytes.
func (s *templateSource) Remove(c diskspace.Candidate) (int64, string) {
	id := s.window[c.Ref].ID
	lock, err := buildcontext.Lock(filepath.Join(s.p.templatesDirectory(), "lock"), true, true)
	if err != nil {
		return 0, "templates_busy"
	}
	defer finishMutation(lock)
	list, err := s.p.listTemplates()
	if err != nil {
		return 0, "templates_unavailable"
	}
	for _, t := range list {
		if t.ID != id {
			continue
		}
		if t.Key.Scope != TrustedScope && s.p.liveInUse(filepath.Base(t.dir)) {
			return 0, ""
		}
		if err := s.p.removeTemplate(t, "the filesystem is below its free-space target"); err != nil {
			return 0, "remove_failed"
		}
		return 0, ""
	}
	return 0, ""
}

// liveInUse reports whether a process holds the use lock of the workspace
// with the handle: for a template, its live workspace.
func (p *Local) liveInUse(handle string) bool {
	dir, err := p.directory(handle)
	if err != nil {
		return false
	}
	lock, err := buildcontext.Lock(filepath.Join(dir, "use.lock"), true, false)
	if err != nil {
		return errors.Is(err, unix.EWOULDBLOCK)
	}
	finishMutation(lock)
	return false
}

// DeleteTemplate removes the template of the given ID (the attempt whose
// head was sealed). The owner of a scope calls it when the scope ends. A
// workspace that started from the template keeps its own snapshot. A
// template that does not exist gives os.ErrNotExist.
func (p *Local) DeleteTemplate(ctx context.Context, id string) error {
	if attemptid.Validate(id) != nil {
		return fmt.Errorf("invalid template ID")
	}
	if _, err := os.Lstat(p.templatesDirectory()); os.IsNotExist(err) {
		return fmt.Errorf("template %s: %w", id, os.ErrNotExist)
	}
	lock, err := p.lockTemplates(ctx)
	if err != nil {
		return err
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		return err
	}
	for _, t := range list {
		if t.ID == id {
			return p.removeTemplate(t, "deleted by its owner")
		}
	}
	return fmt.Errorf("template %s: %w", id, os.ErrNotExist)
}

// DeleteScope removes every template of a scope other than TrustedScope,
// with its live workspace, except the template whose ID is keep (empty keeps
// none). The owner of the scope calls it after a new seal, and when the scope
// ends. It returns the number removed.
func (p *Local) DeleteScope(ctx context.Context, scope, keep string) (int, error) {
	if scope == TrustedScope || attemptid.Validate(scope) != nil {
		return 0, fmt.Errorf("invalid template scope")
	}
	if _, err := os.Lstat(p.templatesDirectory()); os.IsNotExist(err) {
		return 0, nil
	}
	lock, err := p.lockTemplates(ctx)
	if err != nil {
		return 0, err
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		return 0, err
	}
	removed := 0
	var failed error
	for _, t := range list {
		if t.Key.Scope != scope || t.ID == keep {
			continue
		}
		if err := p.removeTemplate(t, "its scope replaced or ended it"); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		removed++
	}
	return removed, failed
}

// Templates lists the sealed templates, newest first. It takes no lock and
// changes nothing: it skips an unfinished seal and an entry that it cannot
// read, so a seal or a removal at the same time only hides that entry.
func (p *Local) Templates() ([]Template, error) {
	entries, err := os.ReadDir(p.templatesDirectory())
	if os.IsNotExist(err) {
		return []Template{}, nil
	} else if err != nil {
		return nil, err
	}
	list := []Template{}
	for _, entry := range entries {
		if entry.Name() == "lock" || strings.HasPrefix(entry.Name(), templateStagePrefix) {
			continue
		}
		if t, err := readTemplate(filepath.Join(p.templatesDirectory(), entry.Name())); err == nil {
			list = append(list, t)
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].SealedAt.After(list[j].SealedAt) })
	return list, nil
}

// sealData publishes a read-only snapshot of data with its record. The
// record is durable before the rename, and the rename is the publication.
func (p *Local) sealData(data, handle string, t Template, check func(tree string) error) (err error) {
	stage := filepath.Join(p.templatesDirectory(), templateStagePrefix+handle)
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeTree(stage))
		}
	}()
	snapshot := filepath.Join(stage, "data")
	if err := btrfs.Snapshot(data, snapshot); err != nil {
		return err
	}
	// check sees the snapshot, which no build changes, and adds the list of
	// its sources before it becomes read-only.
	if err := check(filepath.Join(snapshot, "work")); err != nil {
		return err
	}
	if err := btrfs.SetReadOnly(snapshot, true); err != nil {
		return err
	}
	content, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := writeSynced(filepath.Join(stage, "record.json"), append(content, '\n')); err != nil {
		return err
	}
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, filepath.Join(p.templatesDirectory(), handle)); err != nil {
		return err
	}
	return syncDirectory(p.templatesDirectory())
}

func writeSynced(filename string, content []byte) error {
	f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeTemplate releases a template's live workspace and removes the
// template. The release goes first: a removal that stops before its end
// leaves the template, and the next removal finishes the release. The caller
// holds the template lock.
func (p *Local) removeTemplate(t storedTemplate, cause string) error {
	slog.Info("remove a template", "template", t.ID, "scope", t.Key.Scope, "project", t.Key.Project, "sealed_at", t.SealedAt, "cause", cause)
	if t.Key.Scope != TrustedScope {
		p.releaseLive(filepath.Base(t.dir), t.ID)
	}
	return removeTree(t.dir)
}

// releaseLive releases the live workspace of a template that goes: the
// retained head with the template's handle that the template was sealed
// from, when no process uses it. It also finishes a release of that head
// that stopped before its end. A live workspace goes with its template, so
// the removal of a scope frees all its disk. Any other workspace stays.
func (p *Local) releaseLive(handle, id string) {
	dir, err := p.directory(handle)
	if err != nil {
		return
	}
	useLock, err := lockUse(dir, false)
	if err != nil {
		return
	}
	defer finishMutation(useLock)
	record, err := read(dir)
	if err != nil || record.State != "ready" && record.State != "releasing" || !record.Retained || record.Spec.AttemptID != id {
		return
	}
	if _, err := releaseData(dir, record); err != nil {
		slog.Warn("release the live workspace of a removed template", "template", id, "cause", err)
	} else if err := p.retire(dir); err != nil {
		slog.Warn("retire the live workspace of a removed template", "template", id, "cause", err)
	}
}

// surplusTemplates returns the templates that the count limits do not keep.
// list is ordered newest first. Each key keeps its newest PerKey templates,
// and then each scope keeps the newest PerScope of the rest.
func surplusTemplates(list []storedTemplate, limits TemplateLimits) []storedTemplate {
	var surplus []storedTemplate
	perKey, perScope := map[TemplateKey]int{}, map[string]int{}
	for _, t := range list {
		perKey[t.Key]++
		if perKey[t.Key] > limits.PerKey || perScope[t.Key.Scope+"/"+t.Key.CacheKey] >= limits.PerScope {
			surplus = append(surplus, t)
			continue
		}
		perScope[t.Key.Scope+"/"+t.Key.CacheKey]++
	}
	return surplus
}

// shortOfSpace says why the filesystem of the store cannot take a new
// template, or returns "". A snapshot shares its data with its source, but
// it needs metadata, and its data stops being shared as builds change files.
// A seal needs the seal reserve of unallocated space, into which metadata
// grows. The free-space loop of the host keeps the free space. An error
// means that the space is unknown.
func (p *Local) shortOfSpace() (string, error) {
	minimum := p.templateLimits.MinUnallocatedBytes
	if minimum == 0 {
		return "", nil
	}
	unallocated, err := btrfs.Unallocated(p.root)
	if err != nil {
		return "", fmt.Errorf("the unallocated space is unknown: %w", err)
	}
	if unallocated < minimum {
		return fmt.Sprintf("%d bytes of the filesystem are unallocated; a seal needs %d", unallocated, minimum), nil
	}
	return "", nil
}

// verifiedHeadSources lists the sources of the head's snapshot tree that are
// unchanged since the manager published the workspace (workspace.json is the
// last file that publication writes).
func verifiedHeadSources(ctx context.Context, record Record, dir, tree string) ([]prep.RecipeFile, error) {
	published, err := os.Stat(filepath.Join(tree, "workspace.json"))
	if err != nil {
		return nil, err
	}
	source, err := os.Open(record.Spec.Source.Location)
	if err != nil {
		return nil, fmt.Errorf("read the head's source: %w", err)
	}
	defer source.Close()
	recipe, err := prep.OpenRecipe(ctx, source, record.Spec.Source.SHA256, record.Spec.ToolchainRoot, dir)
	if err != nil {
		return nil, fmt.Errorf("open the head's recipe: %w", err)
	}
	defer recipe.Close()
	return prep.VerifiedSources(ctx, tree, recipe, prep.ChangeTime(published))
}
