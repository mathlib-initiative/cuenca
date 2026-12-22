package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// headSpec turns the fixture's spec into the head of an attempt that asks
// for a template of the project.
func headSpec(spec Spec, attempt, project string) Spec {
	spec.AttemptID, spec.ParticipantID, spec.TemplateProject = attempt, HeadParticipant, project
	return spec
}

// recapture freezes the fixture's source directory as it is now.
func recapture(t *testing.T, p *Local, spec *Spec, name string) {
	t.Helper()
	base := filepath.Dir(p.root)
	bundle := filepath.Join(base, name+".tar")
	digest, err := prep.CaptureRecipe(t.Context(), filepath.Join(base, "source"), bundle)
	if err != nil {
		t.Fatal(err)
	}
	spec.Source.Location, spec.Source.SHA256 = bundle, digest
}

func templateIDs(t *testing.T, p *Local) []string {
	t.Helper()
	lock, err := p.lockTemplates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer finishMutation(lock)
	list, err := p.listTemplates()
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, entry := range list {
		ids = append(ids, entry.ID)
	}
	return ids
}

// Without a filesystem that has subvolumes, a head that asks for a template
// starts empty and says why, and a seal changes nothing.
func TestTemplateRequestStartsEmptyWithAReason(t *testing.T) {
	p, spec := fixture(t)
	worker := spec
	worker.TemplateProject = "demo"
	if _, err := p.Prepare(t.Context(), worker); err == nil {
		t.Fatal("a worker workspace took a template project")
	}
	spec = headSpec(spec, "build-1", "demo")
	r, err := p.Prepare(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	want := TemplateMissNotBtrfs
	if onSubvolumeFilesystem(p.root) {
		want = TemplateMissNoMatch
	}
	if r.State != "ready" || r.Template != "" || r.TemplateMiss != want {
		t.Fatalf("template %q miss %q, want a miss for %s", r.Template, r.TemplateMiss, want)
	}
	key := r.TemplateKey
	if key == nil || key.Project != "demo" || key.CacheKey != spec.CacheKey || key.Format != TemplateFormat || !buildcontext.DigestValid(key.DependencySourcesSHA256) {
		t.Fatalf("template key: %+v", key)
	}
	if _, err := p.Seal(t.Context(), r.Handle, TrustedScope); err == nil {
		t.Fatal("sealed a workspace that no build retained")
	}
	if err := p.Retain(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if !onSubvolumeFilesystem(p.root) {
		if _, err := p.Seal(t.Context(), r.Handle, TrustedScope); err == nil {
			t.Fatal("sealed a template without subvolumes")
		}
		if after, err := p.Inspect(t.Context(), r.Handle); err != nil || after.State != "ready" || !after.Retained {
			t.Fatalf("a failed seal changed the workspace: %+v %v", after, err)
		}
		if _, err := buildcontext.Load(r.DescriptionFile); err != nil {
			t.Fatal(err)
		}
	}
	if released, err := p.Release(t.Context(), r.Handle); err != nil || released.State != "released" {
		t.Fatalf("release: %+v %v", released, err)
	}
	// A store without templates lists none, prunes nothing and deletes none.
	if listed, err := p.Templates(); err != nil || len(listed) != 0 {
		t.Fatalf("templates: %+v %v", listed, err)
	}
	if !onSubvolumeFilesystem(p.root) {
		if removed, err := p.PruneTemplates(t.Context(), buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: spec.CacheKey, SHA256: spec.ToolchainSHA256}}, nil); err != nil || removed != 0 {
			t.Fatalf("prune: %d %v", removed, err)
		}
		if err := p.DeleteTemplate(t.Context(), "build-1"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("delete: %v", err)
		}
	}
	bad := headSpec(spec, "build-2", "demo")
	bad.TemplateScopes = []string{"not a scope"}
	if _, err := p.Prepare(t.Context(), bad); err == nil {
		t.Fatal("a workspace took an invalid template scope")
	}
}

// The whole life of templates, on a filesystem with subvolumes.
func TestTemplatesSealStartAndEvict(t *testing.T) {
	p, spec := fixture(t)
	if !onSubvolumeFilesystem(p.root) {
		t.Skip("the test directory is not on a filesystem with subvolumes")
	}
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 3})
	source := filepath.Join(filepath.Dir(p.root), "source")
	prepare := func(s Spec) (Record, buildcontext.Description) {
		t.Helper()
		r, err := p.Prepare(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		c, err := buildcontext.Load(r.DescriptionFile)
		if err != nil {
			t.Fatal(err)
		}
		if c.AttemptID != s.AttemptID {
			t.Fatalf("the workspace of %s names the attempt %s", s.AttemptID, c.AttemptID)
		}
		data := filepath.Join(p.root, r.Handle, "data")
		if !isSubvolume(data) || len(subvolumesUnder(t, data)) != 0 {
			t.Fatalf("the data of %s is not one subvolume", s.AttemptID)
		}
		return r, c
	}
	// finish ends a build as a successful publishing attempt does: the head
	// is retained, sealed and then released.
	finish := func(r Record) (Template, error) {
		t.Helper()
		if err := p.Retain(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
		sealed, sealErr := p.Seal(t.Context(), r.Handle, TrustedScope)
		if sealErr == nil {
			again, err := p.Seal(t.Context(), r.Handle, TrustedScope)
			if err != nil || again != sealed {
				t.Fatalf("a repeated seal: %+v %v, want %+v", again, err, sealed)
			}
		}
		if released, err := p.Release(t.Context(), r.Handle); err != nil || released.State != "released" {
			t.Fatalf("release after a seal: %+v %v", released, err)
		}
		if _, err := os.Lstat(filepath.Join(p.root, r.Handle, "data")); !os.IsNotExist(err) {
			t.Fatalf("data stays after the release: %v", err)
		}
		return sealed, sealErr
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// The first build finds no template and becomes one.
	first := headSpec(spec, "build-1", "demo")
	r, c := prepare(first)
	if r.Template != "" || r.TemplateMiss != TemplateMissNoMatch {
		t.Fatalf("first build: template %q miss %q", r.Template, r.TemplateMiss)
	}
	olean := filepath.Join(".lake", "build", "lib", "Main.olean")
	put(t, filepath.Join(c.Workspace, olean), "output of build-1", 0600)
	put(t, filepath.Join(c.Workspace, "stray.txt"), "written by the build", 0600)
	put(t, filepath.Join(filepath.Dir(r.DescriptionFile), buildcontext.TemplateMaps, "maps.json"), "the maps of build-1", 0600)
	sealed, err := finish(r)
	if err != nil || sealed.ID != "build-1" || sealed.SourceSHA256 != first.Source.SHA256 || sealed.Key != *r.TemplateKey {
		t.Fatalf("seal: %+v %v", sealed, err)
	}
	template := filepath.Join(p.templatesDirectory(), r.Handle, "data")
	if readOnly, err := btrfs.ReadOnly(template); err != nil || !readOnly {
		t.Fatalf("the template is writable: %v", err)
	}
	// A seal that a crash interrupted stays as a stage and is never used.
	stage := filepath.Join(p.templatesDirectory(), templateStagePrefix+strings.Repeat("0", 64))
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := btrfs.Snapshot(template, filepath.Join(stage, "data")); err != nil {
		t.Fatal(err)
	}

	// A later commit starts from the template. Its sources are its own; the
	// outputs of the template stay for Lake to check.
	put(t, filepath.Join(source, "Main.lean"), "def edited := 8", 0600)
	put(t, filepath.Join(source, "New.lean"), "def new := 1", 0600)
	second := headSpec(spec, "build-2", "demo")
	recapture(t, p, &second, "second")
	r, c = prepare(second)
	if r.Template != "build-1" || r.TemplateMiss != "" {
		t.Fatalf("second build: template %q miss %q", r.Template, r.TemplateMiss)
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("the interrupted seal stays: %v", err)
	}
	// The record of the maps that the template's build imported comes along.
	if read(filepath.Join(filepath.Dir(r.DescriptionFile), buildcontext.TemplateMaps, "maps.json")) != "the maps of build-1" {
		t.Fatal("the workspace lost the record of the template's maps")
	}
	if read(filepath.Join(c.Workspace, "Main.lean")) != "def edited := 8" || read(filepath.Join(c.Workspace, "New.lean")) != "def new := 1" {
		t.Fatal("the workspace does not hold the sources of its build")
	}
	if read(filepath.Join(c.Workspace, olean)) != "output of build-1" {
		t.Fatal("the outputs of the template are gone")
	}
	if _, err := os.Lstat(filepath.Join(c.Workspace, "stray.txt")); !os.IsNotExist(err) {
		t.Fatalf("a file that is no source stays: %v", err)
	}
	if !strings.HasPrefix(c.Workspace, filepath.Join(p.root, r.Handle)) {
		t.Fatalf("the workspace is outside its handle: %s", c.Workspace)
	}
	if read(filepath.Join(template, "work", "workspace", "Main.lean")) != "def edited := 7" {
		t.Fatal("a build changed its template")
	}
	if again, err := p.Prepare(t.Context(), second); err != nil || again.Template != "build-1" || again.DescriptionFile != r.DescriptionFile {
		t.Fatalf("a repeated prepare: %+v %v", again, err)
	}
	put(t, filepath.Join(c.Workspace, olean), "output of build-2", 0600)
	if _, err := finish(r); err != nil {
		t.Fatal(err)
	}

	// A snapshot that cannot be brought to the source is thrown away, and
	// the build starts empty.
	materialize := p.materialize
	p.materialize = func(ctx context.Context, s Spec, destination string) (buildcontext.Description, error) {
		if _, err := os.Lstat(destination); err == nil {
			return buildcontext.Description{}, errors.New("the tree cannot be synced")
		}
		return materialize(ctx, s, destination)
	}
	r, c = prepare(headSpec(second, "build-fallback", "demo"))
	p.materialize = materialize
	if r.Template != "" || r.TemplateMiss != TemplateMissSync {
		t.Fatalf("fallback: template %q miss %q", r.Template, r.TemplateMiss)
	}
	if _, err := os.Lstat(filepath.Join(c.Workspace, olean)); !os.IsNotExist(err) {
		t.Fatalf("the fallback kept files of the template: %v", err)
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}

	// The newest template under the key is used. A key keeps two templates.
	r, c = prepare(headSpec(second, "build-3", "demo"))
	if r.Template != "build-2" || read(filepath.Join(c.Workspace, olean)) != "output of build-2" {
		t.Fatalf("third build started from %q", r.Template)
	}
	if _, err := finish(r); err != nil {
		t.Fatal(err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-3", "build-2"}) {
		t.Fatalf("templates after three seals of one key: %v", got)
	}

	// Another project has another key, and a scope keeps three in all.
	for _, attempt := range []string{"build-4", "build-5"} {
		r, _ = prepare(headSpec(second, attempt, "other"))
		if want := map[string]string{"build-4": "", "build-5": "build-4"}[attempt]; r.Template != want {
			t.Fatalf("%s started from %q, want %q", attempt, r.Template, want)
		}
		if _, err := finish(r); err != nil {
			t.Fatal(err)
		}
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-5", "build-4", "build-3"}) {
		t.Fatalf("templates after the scope limit: %v", got)
	}

	// A scope keeps its templates apart from the trusted ones. Only a
	// workspace that names the scope starts from them, in the order of its
	// list, and the limits count each scope alone.
	scoped := headSpec(second, "build-s1", "other")
	scoped.TemplateScopes = []string{"session-1", TrustedScope}
	r, _ = prepare(scoped)
	if r.Template != "build-5" {
		t.Fatalf("the first build of a scope started from %q, want the trusted build-5", r.Template)
	}
	if err := p.Retain(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Seal(t.Context(), r.Handle, "not a scope"); err == nil {
		t.Fatal("sealed under an invalid scope")
	}
	inScope, err := p.Seal(t.Context(), r.Handle, "session-1")
	if err != nil || inScope.Key.Scope != "session-1" || inScope.Key.Project != "other" {
		t.Fatalf("seal in a scope: %+v %v", inScope, err)
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	for attempt, want := range map[string]string{"build-s2": "build-s1", "build-t": "build-5"} {
		next := headSpec(second, attempt, "other")
		if attempt == "build-s2" {
			next.TemplateScopes = scoped.TemplateScopes
		}
		r, _ = prepare(next)
		if r.Template != want {
			t.Fatalf("%s started from %q, want %q", attempt, r.Template, want)
		}
		if _, err := p.Release(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-s1", "build-5", "build-4", "build-3"}) {
		t.Fatalf("templates of two scopes: %v", got)
	}
	if listed, err := p.Templates(); err != nil || len(listed) != 4 || listed[0] != inScope {
		t.Fatalf("listed templates: %+v %v", listed, err)
	}
	// A prune applies the limits without a seal, and the owner of a scope
	// deletes its template.
	p.SetTemplateLimits(TemplateLimits{PerKey: 1, PerScope: 3})
	if removed, err := p.PruneTemplates(t.Context(), buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: spec.CacheKey, SHA256: spec.ToolchainSHA256}}, nil); err != nil || removed != 1 {
		t.Fatalf("prune: %d %v", removed, err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-s1", "build-5", "build-3"}) {
		t.Fatalf("templates after a prune: %v", got)
	}
	if err := p.DeleteTemplate(t.Context(), "build-s1"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteTemplate(t.Context(), "build-s1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a second delete: %v", err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-5", "build-3"}) {
		t.Fatalf("templates after a delete: %v", got)
	}
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 3})

	// A second toolchain preserves the first toolchain's templates.
	moved := headSpec(second, "build-6", "demo")
	moved.CacheKey = strings.Repeat("b", 64)
	r, _ = prepare(moved)
	if r.Template != "" || r.TemplateMiss != TemplateMissNoMatch {
		t.Fatalf("another environment: template %q miss %q", r.Template, r.TemplateMiss)
	}
	if _, err := finish(r); err != nil {
		t.Fatal(err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-6", "build-5", "build-3"}) {
		t.Fatalf("templates after a change of environment: %v", got)
	}

	// The free-space loop removes the oldest template
	// (TestTemplateSourceGivesTemplatesBySealTime).
	if got := removeOldestTemplate(t, p); got != "build-3" {
		t.Fatalf("the free-space loop removed %q, want build-3", got)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-6", "build-5"}) {
		t.Fatalf("templates after a removal for space: %v", got)
	}
	// The unallocated space of the test filesystem is known, and a floor
	// above it refuses the seal in the same way.
	unallocated, err := btrfs.Unallocated(p.root)
	if err != nil || unallocated == 0 {
		t.Fatalf("unallocated space: %d %v", unallocated, err)
	}
	t.Logf("unallocated bytes: %d", unallocated)
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 3, MinUnallocatedBytes: unallocated + 1})
	moved.AttemptID = "build-8"
	r, _ = prepare(moved)
	if sealed, err := finish(r); err == nil || !strings.Contains(err.Error(), "unallocated") {
		t.Fatalf("sealed %+v with too little unallocated space: %v", sealed, err)
	}
}

// A scope whose owner keeps its sealed heads (a build session): the next
// workspace takes the live head by a rename, a stopped build falls back to a
// snapshot of the last seal, and the removal of a template frees its live
// head too.
func TestScopedTemplatesTakeTheLiveWorkspace(t *testing.T) {
	p, spec := fixture(t)
	if !onSubvolumeFilesystem(p.root) {
		t.Skip("the test directory is not on a filesystem with subvolumes")
	}
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 10})
	source := filepath.Join(filepath.Dir(p.root), "source")
	olean := filepath.Join(".lake", "build", "lib", "Main.olean")
	prepare := func(s Spec) (Record, buildcontext.Description) {
		t.Helper()
		r, err := p.Prepare(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		c, err := buildcontext.Load(r.DescriptionFile)
		if err != nil {
			t.Fatal(err)
		}
		return r, c
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	state := func(handle string) string {
		t.Helper()
		r, err := p.Inspect(t.Context(), handle)
		if err != nil {
			t.Fatal(err)
		}
		return r.State
	}
	session := func(attempt string) Spec {
		s := headSpec(spec, attempt, "demo")
		s.TemplateScopes = []string{"session-1", TrustedScope}
		return s
	}
	keep := func(r Record) {
		t.Helper()
		if err := p.Retain(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Seal(t.Context(), r.Handle, "session-1"); err != nil {
			t.Fatal(err)
		}
	}

	// A trusted template from a publishing build.
	r, c := prepare(headSpec(spec, "build-1", "demo"))
	put(t, filepath.Join(c.Workspace, olean), "output of build-1", 0600)
	if err := p.Retain(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Seal(t.Context(), r.Handle, TrustedScope); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Release(t.Context(), r.Handle); err != nil {
		t.Fatal(err)
	}

	// The first build of the session snapshots the trusted template and
	// stays live after its seal, with the list of its sources.
	first, c := prepare(session("s-1"))
	if first.Template != "build-1" || first.TemplateStart != TemplateStartSnapshot {
		t.Fatalf("first session build: template %q start %q", first.Template, first.TemplateStart)
	}
	put(t, filepath.Join(c.Workspace, olean), "output of s-1", 0600)
	keep(first)
	liveTree := filepath.Join(p.root, first.Handle, "data", "work")
	if _, err := os.Lstat(filepath.Join(liveTree, prep.TemplateFiles)); err != nil {
		t.Fatalf("the live workspace has no list of its sources: %v", err)
	}

	// The next build takes the live head: the same inode, its sources synced.
	before, err := os.Stat(filepath.Join(c.Workspace, olean))
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(source, "Main.lean"), "def edited := 9", 0600)
	next := session("s-2")
	recapture(t, p, &next, "s-2")
	second, c := prepare(next)
	if second.Template != "s-1" || second.TemplateStart != TemplateStartLive {
		t.Fatalf("second session build: template %q start %q", second.Template, second.TemplateStart)
	}
	after, err := os.Stat(filepath.Join(c.Workspace, olean))
	if err != nil || !os.SameFile(before, after) || read(filepath.Join(c.Workspace, olean)) != "output of s-1" {
		t.Fatalf("the live head was not taken: %v", err)
	}
	if read(filepath.Join(c.Workspace, "Main.lean")) != "def edited := 9" {
		t.Fatal("the taken head does not hold the sources of its build")
	}
	if state(first.Handle) != "released" {
		t.Fatal("the taken head is not released")
	}
	if _, err := os.Lstat(filepath.Join(p.root, first.Handle, "data")); !os.IsNotExist(err) {
		t.Fatalf("data stays in the taken head: %v", err)
	}
	if read(filepath.Join(p.templatesDirectory(), first.Handle, "data", "work", "workspace", ".lake", "build", "lib", "Main.olean")) != "output of s-1" {
		t.Fatal("the take changed the template")
	}
	put(t, filepath.Join(c.Workspace, olean), "output of s-2", 0600)
	keep(second)
	if removed, err := p.DeleteScope(t.Context(), "session-1", "s-2"); err != nil || removed != 1 {
		t.Fatalf("replace the last good state: %d %v", removed, err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"s-2", "build-1"}) {
		t.Fatalf("templates after a replace: %v", got)
	}

	// A stopped build takes the live head and is not retained. The next one
	// starts from a snapshot of the last seal.
	stopped, _ := prepare(session("s-3"))
	if stopped.Template != "s-2" || stopped.TemplateStart != TemplateStartLive {
		t.Fatalf("third session build: template %q start %q", stopped.Template, stopped.TemplateStart)
	}
	if _, err := p.Release(t.Context(), stopped.Handle); err != nil {
		t.Fatal(err)
	}
	fourth, c := prepare(session("s-4"))
	if fourth.Template != "s-2" || fourth.TemplateStart != TemplateStartSnapshot || read(filepath.Join(c.Workspace, olean)) != "output of s-2" {
		t.Fatalf("after a stopped build: template %q start %q", fourth.Template, fourth.TemplateStart)
	}
	keep(fourth)
	// A release of the live head that stopped before its end: the removal
	// of the template finishes it (below).
	r, err = p.Inspect(t.Context(), fourth.Handle)
	if err != nil {
		t.Fatal(err)
	}
	r.State = "releasing"
	if err := save(filepath.Join(p.root, fourth.Handle), r); err != nil {
		t.Fatal(err)
	}

	// A trusted workspace never takes a scoped live head, and the age rule
	// removes the scope's templates with their live head.
	trusted, _ := prepare(headSpec(spec, "build-2", "demo"))
	if trusted.Template != "build-1" || trusted.TemplateStart != TemplateStartSnapshot {
		t.Fatalf("a trusted build: template %q start %q", trusted.Template, trusted.TemplateStart)
	}
	if _, err := p.Release(t.Context(), trusted.Handle); err != nil {
		t.Fatal(err)
	}
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 10, MaxScopedAge: time.Nanosecond})
	if removed, err := p.PruneTemplates(t.Context(), buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: spec.CacheKey, SHA256: spec.ToolchainSHA256}}, nil); err != nil || removed != 2 {
		t.Fatalf("prune by age: %d %v", removed, err)
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"build-1"}) {
		t.Fatalf("templates after the age rule: %v", got)
	}
	if state(fourth.Handle) != "released" {
		t.Fatal("the live head of a removed template stays")
	}
	if _, err := p.DeleteScope(t.Context(), TrustedScope, ""); err == nil {
		t.Fatal("deleted the trusted scope")
	}
}

// removeOldestTemplate removes the oldest template of a window of the
// template source, as the free-space loop does, and returns its ID.
func removeOldestTemplate(t *testing.T, p *Local) string {
	t.Helper()
	source := p.TemplateSource()
	w := source.Window()
	if w.Skip != "" || w.More || len(w.Candidates) == 0 {
		t.Fatalf("template window: %+v", w)
	}
	oldest := slices.MinFunc(w.Candidates, func(a, b diskspace.Candidate) int { return a.Time.Compare(b.Time) })
	id := source.(*templateSource).window[oldest.Ref].ID
	if freed, skip := source.Remove(oldest); freed != 0 || skip != "" {
		t.Fatalf("remove template %s: %d %q", id, freed, skip)
	}
	return id
}

// The template source gives every template by its seal time, and keeps a
// scoped template whose live workspace a process uses. The removal of a
// scoped template releases its live workspace. On a filesystem without
// subvolumes the test checks only the window.
func TestTemplateSourceGivesTemplatesBySealTime(t *testing.T) {
	p, spec := fixture(t)
	real := onSubvolumeFilesystem(p.root)
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 10})
	heads := map[string]string{}
	sealed := time.Now().Add(-time.Hour)
	add := func(id, scope string) {
		t.Helper()
		r, err := p.Prepare(t.Context(), headSpec(spec, id, "demo"))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Retain(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
		heads[id] = r.Handle
		if real {
			if _, err := p.Seal(t.Context(), r.Handle, scope); err != nil {
				t.Fatal(err)
			}
		} else {
			sealed = sealed.Add(time.Minute)
			record := fmt.Sprintf(`{"version":1,"id":%q,"key":{"scope":%q,"project":"demo","toolchain_sha256":"","cache_key":"","dependency_sources_sha256":"","format":1},"source_sha256":"","sealed_at":%q}`,
				id, scope, sealed.UTC().Format(time.RFC3339Nano))
			put(t, filepath.Join(p.templatesDirectory(), r.Handle, "record.json"), record, 0600)
		}
		if scope == TrustedScope {
			if _, err := p.Release(t.Context(), r.Handle); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("s-busy", "session-1")
	add("build-old", TrustedScope)
	add("s-idle", "session-2")
	add("build-new", TrustedScope)
	use, err := buildcontext.Lock(filepath.Join(p.root, heads["s-busy"], "use.lock"), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer use.Close()

	source := p.TemplateSource()
	w := source.Window()
	var ids []string
	sorted := slices.SortedFunc(slices.Values(w.Candidates), func(a, b diskspace.Candidate) int { return a.Time.Compare(b.Time) })
	for _, c := range sorted {
		ids = append(ids, source.(*templateSource).window[c.Ref].ID)
	}
	if w.Skip != "" || w.More || w.Kept != 1 || !slices.Equal(ids, []string{"build-old", "s-idle", "build-new"}) {
		t.Fatalf("template window %+v: %v", w, ids)
	}
	if !real {
		return
	}
	for _, want := range []string{"build-old", "s-idle", "build-new"} {
		if got := removeOldestTemplate(t, p); got != want {
			t.Fatalf("removed %s, want %s", got, want)
		}
	}
	if got := templateIDs(t, p); !slices.Equal(got, []string{"s-busy"}) {
		t.Fatalf("templates: %v", got)
	}
	for id, want := range map[string]string{"s-busy": "ready", "s-idle": "released"} {
		r, err := p.Inspect(t.Context(), heads[id])
		if err != nil || r.State != want {
			t.Fatalf("live workspace of %s: %q %v, want %q", id, r.State, err, want)
		}
	}
	// A process ends its use: the template goes.
	use.Close()
	if got := removeOldestTemplate(t, p); got != "s-busy" {
		t.Fatalf("removed %s, want s-busy", got)
	}
}

func TestTemplateLimitsPreserveOtherToolchain(t *testing.T) {
	key := TemplateKey{Project: "demo", Scope: TrustedScope, CacheKey: "rc1_amd64", ToolchainSHA256: strings.Repeat("a", 64), Format: TemplateFormat,
		DependencySourcesSHA256: strings.Repeat("e", 64), RootConfigSHA256: strings.Repeat("f", 64)}
	other := key
	other.CacheKey = "rc2_amd64"
	other.ToolchainSHA256 = strings.Repeat("b", 64)
	list := []storedTemplate{{Key: key}, {Key: other}}
	if extra := surplusTemplates(list, TemplateLimits{PerKey: 1, PerScope: 1}); len(extra) != 0 {
		t.Fatal("other toolchain was evicted", extra)
	}
	p, _ := fixture(t)
	table := buildcontext.ToolchainTable{"test/lean:v1": {CacheKey: key.CacheKey, SHA256: key.ToolchainSHA256}, "test/lean:v2": {CacheKey: other.CacheKey, SHA256: other.ToolchainSHA256}}
	p.templateLimits = TemplateLimits{PerKey: 1, PerScope: 1}
	kept, removed, err := p.pruneTemplates(list, table, nil)
	if err != nil || removed != 0 || len(kept) != 2 {
		t.Fatalf("kept %d removed %d: %v", len(kept), removed, err)
	}
}

// A template of another catalog generation than the installed profile of its
// project goes at the next prune. A template whose project's generation the
// host does not know stays.
func TestPruneRemovesTemplatesOfAnotherCatalogGeneration(t *testing.T) {
	p, _ := fixture(t)
	key := TemplateKey{Project: "demo", CacheKey: "rc1_amd64", ToolchainSHA256: strings.Repeat("a", 64), Format: TemplateFormat,
		DependencySourcesSHA256: strings.Repeat("e", 64), RootConfigSHA256: strings.Repeat("f", 64)}
	var list []storedTemplate
	for i, change := range []func(*TemplateKey){
		func(k *TemplateKey) { k.CatalogGeneration = strings.Repeat("1", 32) },
		func(k *TemplateKey) { k.CatalogGeneration = strings.Repeat("2", 32) },
		func(k *TemplateKey) { k.CatalogGeneration = "" },
		func(k *TemplateKey) { k.Project, k.CatalogGeneration = "unknown", strings.Repeat("2", 32) },
	} {
		k := key
		change(&k)
		dir := filepath.Join(t.TempDir(), fmt.Sprint(i))
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		list = append(list, storedTemplate{ID: fmt.Sprint(i), Key: k, dir: dir})
	}
	installed := func(cacheKey, project string) (string, bool) {
		return strings.Repeat("1", 32), cacheKey == key.CacheKey && project == "demo"
	}
	kept, removed, err := p.pruneTemplates(list, nil, installed)
	if err != nil || removed != 2 || len(kept) != 2 || kept[0].ID != "0" || kept[1].ID != "3" {
		t.Fatalf("kept %+v removed %d: %v", kept, removed, err)
	}
	if _, err := os.Lstat(list[1].dir); !os.IsNotExist(err) {
		t.Fatalf("a template of another generation stays: %v", err)
	}
}

// A template whose key has no root configuration identity goes at the next
// prune.
func TestPruneRemovesTemplatesWithoutARootConfiguration(t *testing.T) {
	p, _ := fixture(t)
	key := TemplateKey{Project: "demo", CacheKey: "rc1_amd64", ToolchainSHA256: strings.Repeat("a", 64), Format: TemplateFormat,
		DependencySourcesSHA256: strings.Repeat("e", 64), RootConfigSHA256: strings.Repeat("f", 64)}
	old := key
	old.RootConfigSHA256 = ""
	var list []storedTemplate
	for i, k := range []TemplateKey{key, old} {
		dir := filepath.Join(t.TempDir(), fmt.Sprint(i))
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		list = append(list, storedTemplate{ID: fmt.Sprint(i), Key: k, dir: dir})
	}
	kept, removed, err := p.pruneTemplates(list, nil, nil)
	if err != nil || removed != 1 || len(kept) != 1 || kept[0].ID != "0" {
		t.Fatalf("kept %+v removed %d: %v", kept, removed, err)
	}
}

// A root lakefile.toml whose library goes from Old to New. A template of the
// Old configuration holds Old.olean, which an import would still find, so the
// New configuration never starts from it. A change of other sources keeps the
// configuration and the template. A dynamic lakefile.lean can read other
// sources, so it needs identical inputs.
func TestTemplatesFollowTheRootConfiguration(t *testing.T) {
	p, spec := fixture(t)
	p.SetTemplateLimits(TemplateLimits{PerKey: 2, PerScope: 10})
	source := filepath.Join(filepath.Dir(p.root), "source")
	subvolumes := onSubvolumeFilesystem(p.root)
	oldConfig := "name = \"test\"\ndefaultTargets = [\"Old\"]\n\n[[lean_lib]]\nname = \"Old\"\n"
	newConfig := "name = \"test\"\ndefaultTargets = [\"New\"]\n\n[[lean_lib]]\nname = \"New\"\n"
	olean := filepath.Join(".lake", "build", "lib", "lean", "Old.olean")
	// build prepares the head of attempt from the source as it is now, and
	// ends it as a publishing build that wrote Old.olean and was sealed.
	build := func(attempt string, seal bool) (Record, bool) {
		t.Helper()
		s := headSpec(spec, attempt, "demo")
		recapture(t, p, &s, attempt)
		r, err := p.Prepare(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		c, err := buildcontext.Load(r.DescriptionFile)
		if err != nil {
			t.Fatal(err)
		}
		_, kept := os.Lstat(filepath.Join(c.Workspace, olean))
		put(t, filepath.Join(c.Workspace, olean), "output of "+attempt, 0600)
		if err := p.Retain(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Seal(t.Context(), r.Handle, TrustedScope); seal && (err == nil) != subvolumes {
			t.Fatalf("seal of %s with subvolumes=%v: %v", attempt, subvolumes, err)
		} else if !seal && err == nil {
			t.Fatalf("sealed %s, whose root configuration has unknown inputs", attempt)
		}
		if _, err := p.Release(t.Context(), r.Handle); err != nil {
			t.Fatal(err)
		}
		return r, kept == nil
	}
	miss := TemplateMissNotBtrfs
	if subvolumes {
		miss = TemplateMissNoMatch
	}

	put(t, filepath.Join(source, "lakefile.toml"), oldConfig, 0600)
	first, _ := build("build-old", true)
	if first.TemplateKey == nil || !first.TemplateKey.complete() {
		t.Fatalf("first key: %+v", first.TemplateKey)
	}

	// The library goes from Old to New: another key, and no Old.olean.
	put(t, filepath.Join(source, "lakefile.toml"), newConfig, 0600)
	renamed, hasOld := build("build-new", true)
	if renamed.Template != "" || renamed.TemplateMiss != miss || hasOld {
		t.Fatalf("a changed configuration: template %q miss %q, Old.olean %v", renamed.Template, renamed.TemplateMiss, hasOld)
	}
	if k := renamed.TemplateKey; k == nil || k.RootConfigSHA256 == first.TemplateKey.RootConfigSHA256 || k.DependencySourcesSHA256 != first.TemplateKey.DependencySourcesSHA256 {
		t.Fatalf("keys of two configurations: %+v and %+v", first.TemplateKey, k)
	}

	// Only the mode of the configuration changes: another key.
	if err := os.Chmod(filepath.Join(source, "lakefile.toml"), 0700); err != nil {
		t.Fatal(err)
	}
	mode, _ := build("build-mode", true)
	if mode.Template != "" || mode.TemplateKey == nil || mode.TemplateKey.RootConfigSHA256 == renamed.TemplateKey.RootConfigSHA256 {
		t.Fatalf("a changed mode: template %q key %+v", mode.Template, mode.TemplateKey)
	}
	if err := os.Chmod(filepath.Join(source, "lakefile.toml"), 0600); err != nil {
		t.Fatal(err)
	}

	// A source edit keeps the configuration: the New template serves.
	put(t, filepath.Join(source, "Main.lean"), "def edited := 9", 0600)
	stable, _ := build("build-stable", true)
	if stable.TemplateKey == nil || *stable.TemplateKey != *renamed.TemplateKey {
		t.Fatalf("a stable configuration changed the key: %+v and %+v", renamed.TemplateKey, stable.TemplateKey)
	}
	if want := map[bool]string{true: "build-new", false: ""}[subvolumes]; stable.Template != want {
		t.Fatalf("a stable configuration started from %q, want %q", stable.Template, want)
	}

	// A lakefile.lean beside the TOML file: Lake prefers it, and the key changes.
	put(t, filepath.Join(source, "lakefile.lean"), "import Lake\nopen Lake DSL\npackage test\nlean_lib New\n", 0600)
	added, _ := build("build-lean", true)
	if added.Template != "" || added.TemplateKey == nil || added.TemplateKey.RootConfigSHA256 == stable.TemplateKey.RootConfigSHA256 {
		t.Fatalf("an added lakefile.lean: template %q key %+v", added.Template, added.TemplateKey)
	}

	// A lakefile.lean that imports a file of the package has unknown inputs.
	put(t, filepath.Join(source, "Config.lean"), "def libs := 1", 0600)
	put(t, filepath.Join(source, "lakefile.lean"), "import Lake\nimport Config\nopen Lake DSL\npackage test\nlean_lib New\n", 0600)
	dynamic, _ := build("build-dynamic", true)
	if dynamic.Template != "" || dynamic.TemplateKey == nil {
		t.Fatalf("a dynamic configuration: template %q key %+v", dynamic.Template, dynamic.TemplateKey)
	}

	again, _ := build("build-identical", true)
	if subvolumes && again.Template != "build-dynamic" {
		t.Fatal("identical Lean configuration missed its template")
	}
	put(t, filepath.Join(source, "Config.lean"), "def libs := 2", 0600)
	changed, _ := build("build-edited", true)
	if changed.Template != "" || changed.TemplateKey.RootConfigSHA256 == dynamic.TemplateKey.RootConfigSHA256 {
		t.Fatal("changed configuration input reused the old template")
	}

	// Back to the Old TOML configuration alone: the Old template serves again.
	if err := os.Remove(filepath.Join(source, "lakefile.lean")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(source, "lakefile.toml"), oldConfig, 0600)
	back, hasOld := build("build-back", true)
	if want := map[bool]string{true: "build-old", false: ""}[subvolumes]; back.Template != want || hasOld != subvolumes {
		t.Fatalf("the Old configuration again: template %q, want %q; Old.olean %v", back.Template, want, hasOld)
	}
}
