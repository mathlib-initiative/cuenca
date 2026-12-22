package buildrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/peer"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// fleet is the participants of one build: the head (number 0) and its
// workers (from 1), with their workspaces. It owns what the build must
// release, and it is the only writer of the result's Handles, WorkerHosts
// and CachePreparations.
//
// A remote worker joins in three steps: plan (a participant number and a
// handle, on disk before any host changes), prepare (its workspace) and
// admit (its worker starts and is watched). The initial workers of a build
// without the worker cache are prepared before the coordinator starts and
// admitted before Lake starts (startPrepared). Every other remote worker
// is prepared beside the build and admitted when its preparation is ready
// (joined): the initial workers of a worker-cache build, and the late
// workers of the admission list (admitLate).
//
// Only the build's main goroutine calls the fleet, except prepare and admit,
// which read the slices of the plan.
type fleet struct {
	run *run
	// specs, remotes and the result's Handles have one entry for each
	// participant. remotes[i] is nil for the head and for a local worker.
	// endpoints[i-1] is the host of the remote worker i.
	specs     []workspace.Spec
	remotes   []*hostservice.Client
	endpoints []hostservice.Endpoint
	// initial is the count of the initial remote workers; the workers after
	// them are late.
	initial int
	late    []LateWorker
	// admissionClosed stops the late admission for the rest of the build.
	admissionClosed bool
	// cachePreparation is the frozen native cache input of each worker.
	cachePreparation *workspace.Source
	// preparations are those of the initial participants, and records the
	// workspace records of the participants that were ready before the
	// coordinator started; records[0] is the head's.
	preparations []preparation
	records      []workspace.Record
	// beside: the initial remote workers prepare beside the build.
	beside bool
	// deferred are the initial remote workers that wait for demand
	// (Config.WorkersOnDemand); demanded is set once they started.
	// samples counts the progress samples in a row with waiting jobs.
	deferred []int
	demanded bool
	samples  int
	// joinReady carries the preparations that run beside the build, and
	// joinPending counts those that have not arrived.
	joinReady   chan preparedRemote
	joinPending int
	// registered counts the initial participants whose registration the
	// build waits for.
	registered int
	// owned names the handles that the build must release. retryRelease
	// holds the request of a handle whose preparation ran beside the build:
	// its release can meet a preparation that still unwinds.
	owned        map[string]bool
	retryRelease map[string]workspace.Spec
	// uncertain: a failed preparation may have left a workspace on its host.
	uncertain bool
	// useLocks are the use locks of the local workspaces.
	useLocks []*os.File
	pool     *remotePool
}

// preparation is the result of the preparation of one participant.
type preparation struct {
	topology    *hostservice.InstalledTopology
	spec        workspace.Spec
	record      workspace.Record
	description buildcontext.Description
	useLock     *os.File
	// owned is the handle that the build must release.
	owned string
	// uncertain: the host can still hold a workspace of this request.
	uncertain bool
	err       error
}

type preparedRemote struct {
	index int
	preparation
}

// plan gives every initial participant its spec and its handle, and writes
// the result: result.json records every handle before the first workspace
// change.
func (f *fleet) plan() error {
	r := f.run
	cfg := &r.cfg
	if cfg.WorkerCache {
		frozen, input, err := workspace.FreezeCachePreparation(cfg.LakeCache, cfg.Targets, filepath.Join(cfg.Directory, "worker-cache-inputs"))
		if err != nil {
			return err
		}
		cfg.LakeCache, f.cachePreparation = frozen, &input
	}
	f.specs = make([]workspace.Spec, cfg.Workers+1)
	f.remotes = make([]*hostservice.Client, cfg.Workers+1)
	f.endpoints, f.initial = slices.Clone(cfg.RemoteWorkers), len(cfg.RemoteWorkers)
	for i := range f.specs {
		f.specs[i] = cfg.Spec
		f.specs[i].ParticipantID = workspace.HeadParticipant
		if i != 0 {
			f.specs[i] = f.workerSpec(i)
		}
		r.result.Handles = append(r.result.Handles, f.specs[i].Handle())
		if i > 0 && f.initial != 0 {
			client, err := hostservice.NewClient(cfg.Identity, f.endpoints[i-1])
			if err != nil {
				return err
			}
			f.remotes[i] = client
			r.result.WorkerHosts = append(r.result.WorkerHosts, f.endpoints[i-1].URL)
		}
	}
	return writeResult(cfg.Directory, r.result)
}

// workerSpec is the workspace spec of the worker number i.
func (f *fleet) workerSpec(i int) workspace.Spec {
	spec := f.run.cfg.Spec
	spec.ParticipantID = workspace.WorkerParticipant(i)
	spec.CachePreparation = f.cachePreparation
	// Templates are for the head only.
	spec.TemplateProject, spec.TemplateScopes, spec.CatalogGeneration = "", nil, ""
	return spec
}

// slotsOf is the slot count of the remote worker i (from 1).
func (f *fleet) slotsOf(i int) int {
	if i > f.initial {
		return f.late[i-1-f.initial].Slots
	}
	return f.run.cfg.remoteSlots(i - 1)
}

// prepare makes one participant's workspace. It changes no state of the
// build, so the participants on remote hosts are prepared at the same
// time.
func (f *fleet) prepare(ctx context.Context, spec workspace.Spec, remote *hostservice.Client, endpoint string) (p preparation) {
	workspaces := f.run.cfg.Workspaces
	// Retain the actual request, including the remote toolchain/blob paths,
	// for ownership checks if cancellation races the host's use-lock release.
	defer func() { p.spec = spec }()
	if remote != nil {
		info, e := remote.Info(ctx)
		if e != nil {
			p.err = e
			return p
		}
		if info.Version != hostservice.InfoVersion || info.CuencaRevision != buildinfo.Revision() {
			p.err = fmt.Errorf("remote host %s runs another cuenca revision (API %d, revision %q; the head has API %d, revision %q)", endpoint, info.Version, info.CuencaRevision, hostservice.InfoVersion, buildinfo.Revision())
			return p
		}
		p.topology = info.Topology
		entry, installed := info.Toolchains.ForCacheKey(spec.CacheKey)
		if !installed || entry.SHA256 != spec.ToolchainSHA256 || info.SourceFormat != spec.Source.Format {
			p.err = fmt.Errorf("remote host %s has another build environment or source format", endpoint)
			return p
		}
		spec.ToolchainRoot, p.err = spec.Frontend.Root(entry.Directory)
		if p.err != nil {
			return p
		}
		if p.err = remote.Upload(ctx, spec.Source.SHA256, spec.Source.Location); p.err != nil {
			return p
		}
		spec.Source.Location = "sha256:" + spec.Source.SHA256
		if spec.CachePreparation != nil {
			input := *spec.CachePreparation
			if p.err = remote.Upload(ctx, input.SHA256, input.Location); p.err != nil {
				return p
			}
			input.Location = "sha256:" + input.SHA256
			spec.CachePreparation = &input
		}
		var prepared hostservice.Prepared
		prepared, p.err = remote.Prepare(ctx, spec)
		p.record, p.description = prepared.Record, prepared.Description
	} else {
		p.record, p.err = workspaces.Prepare(ctx, spec)
	}
	if p.err != nil {
		// A failed prepare can leave a recoverable record. The build
		// releases it only when it names this request's inputs, so a
		// handle that another caller holds stays.
		inspect, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		var r workspace.Record
		var inspectErr error
		if remote != nil {
			r, inspectErr = remote.Inspect(inspect, spec.Handle())
			// A remote record names the source in the host's blob store,
			// so the comparison uses the local locations.
			r.Spec.Source.Location = spec.Source.Location
			if r.Spec.CachePreparation != nil && spec.CachePreparation != nil {
				input := *r.Spec.CachePreparation
				input.Location = spec.CachePreparation.Location
				r.Spec.CachePreparation = &input
			}
		} else {
			r, inspectErr = workspaces.Inspect(inspect, spec.Handle())
		}
		if inspectErr == nil && r.Spec.Equal(spec) {
			p.owned = r.Handle
		} else if inspectErr != nil && (remote != nil || !errors.Is(inspectErr, os.ErrNotExist)) {
			// A remote prepare can still publish after a lost response. A
			// 404 at once does not prove that the request leaves no state.
			p.uncertain = true
		}
		return p
	}
	if p.record.State != "ready" || p.record.Handle != spec.Handle() {
		p.err = fmt.Errorf("workspace manager returned an unexpected handle/state")
		return p
	}
	p.owned = p.record.Handle
	if remote == nil {
		p.description, p.useLock, p.err = buildcontext.Acquire(p.record.DescriptionFile)
	}
	return p
}

// track records what a preparation leaves for the build to release.
func (f *fleet) track(p preparation) {
	if p.owned != "" {
		f.owned[p.owned] = true
	}
	if p.useLock != nil {
		f.useLocks = append(f.useLocks, p.useLock)
	}
	f.uncertain = f.uncertain || p.uncertain
}

// prepareBeside prepares the remote worker i beside the build. Its result
// arrives on joinReady, also after a cancellation, and counts as capacity
// that still joins until joined has handled it.
func (f *fleet) prepareBeside(i int) {
	spec, remote, endpoint := f.specs[i], f.remotes[i], f.endpoints[i-1].URL
	f.pool.join()
	f.joinPending++
	go func() {
		f.joinReady <- preparedRemote{i, f.prepare(f.run.joinCtx, spec, remote, endpoint)}
	}()
}

// accept takes one preparation that ran beside the build.
func (f *fleet) accept(p preparedRemote) {
	f.joinPending--
	if p.index < len(f.preparations) {
		f.preparations[p.index] = p.preparation
	}
	f.track(p.preparation)
	if p.owned != "" {
		f.retryRelease[p.owned] = p.spec
	}
	if p.record.CachePreparation != nil {
		f.run.result.CachePreparations = append(f.run.result.CachePreparations, *p.record.CachePreparation)
	}
}

// drain takes every preparation that still runs beside the build, so that
// the record of what the build owns is complete before the release.
func (f *fleet) drain() {
	for f.joinPending > 0 {
		f.accept(<-f.joinReady)
	}
}

// prepareInitial prepares the workspaces of the initial participants. The
// remote hosts prepare at the same time; with the worker cache they prepare
// beside the build. The local workspace manager prepares its participants
// in turn, and a failure ends the turn. The head is always local and first.
func (f *fleet) prepareInitial() {
	r := f.run
	cfg := r.cfg
	f.preparations = make([]preparation, len(f.specs))
	f.beside = (cfg.WorkerCache || cfg.WorkersOnDemand) && f.initial > 0
	if f.beside || cfg.Admission != nil {
		// There is one response per host, even on cancellation. A buffer for
		// every possible host lets each producer finish while the head prepares
		// or exits.
		f.joinReady = make(chan preparedRemote, f.initial+workspace.MaxWorkers)
	}
	var remotePreparations sync.WaitGroup
	for i := range f.specs {
		if f.remotes[i] == nil {
			continue
		}
		if f.beside {
			if cfg.WorkersOnDemand {
				f.deferred = append(f.deferred, i)
			} else {
				f.prepareBeside(i)
			}
			continue
		}
		spec, remote, endpoint := f.specs[i], f.remotes[i], f.endpoints[i-1].URL
		remotePreparations.Go(func() {
			f.preparations[i] = f.prepare(r.ctx, spec, remote, endpoint)
		})
	}
	times := &PreparationTimes{SetupSeconds: diaglog.RoundSeconds(time.Since(r.runStarted))}
	r.result.Preparation = times
	fmt.Fprintf(r.stderr, "cuenca: head workspace preparation started setup_s=%.3f\n", times.SetupSeconds)
	for i := range f.specs {
		if f.remotes[i] == nil {
			pctx, steps, prepared := r.ctx, (*diaglog.PhaseTimes)(nil), time.Now()
			if i == 0 {
				steps = &diaglog.PhaseTimes{}
				pctx = diaglog.WithPhaseTimes(r.ctx, steps)
			}
			f.preparations[i] = f.prepare(pctx, f.specs[i], nil, "")
			if i == 0 {
				times.HeadWorkspaceSeconds = diaglog.RoundSeconds(time.Since(prepared))
				times.HeadWorkspaceSteps = steps.List()
				fmt.Fprintf(r.stderr, "cuenca: head workspace prepared workspace_s=%.3f %s\n", times.HeadWorkspaceSeconds, steps)
			}
			if f.preparations[i].err != nil {
				break
			}
		}
	}
	// A remote preparation runs to its end also after another one failed:
	// the build must know every workspace that it has to release.
	waited := time.Now()
	remotePreparations.Wait()
	times.WorkersSeconds = diaglog.RoundSeconds(time.Since(waited))
	for i, p := range f.preparations {
		if !f.beside || f.remotes[i] == nil {
			f.track(p)
		}
	}
}

// checkPrepared checks the participants that were prepared before the
// coordinator starts, in their order, as if they were prepared in turn: the
// head's description counts, also for the cleanup, before the failure of a
// worker ends the build. It sets the head's description.
func (f *fleet) checkPrepared() error {
	r := f.run
	for i, p := range f.preparations {
		if f.beside && f.remotes[i] != nil {
			continue
		}
		if p.err != nil {
			return p.err
		}
		if i == 0 {
			if err := matchesSpec(f.specs[i], p.description); err != nil {
				return err
			}
			r.head = p.description
			r.result.Template, r.result.TemplateMiss, r.result.TemplateStart = p.record.Template, p.record.TemplateMiss, p.record.TemplateStart
			if r.result.Template != "" || r.result.TemplateMiss != "" {
				fmt.Fprintf(r.stderr, "cuenca: head workspace template=%q start=%q miss=%q\n", r.result.Template, r.result.TemplateStart, r.result.TemplateMiss)
			}
		} else if err := compatibleParticipant(f.specs[i], p.description, r.head); err != nil {
			return err
		}
		f.records = append(f.records, p.record)
		if p.record.CachePreparation != nil {
			r.result.CachePreparations = append(r.result.CachePreparations, *p.record.CachePreparation)
		}
	}
	return nil
}

// admit starts the worker of the prepared remote participant i and watches
// it. It is the one path by which a remote worker joins the build.
func (f *fleet) admit(ctx context.Context, i int, p *preparation) error {
	r := f.run
	remote, participant, host := f.remotes[i], f.specs[i].ParticipantID, f.endpoints[i-1].URL
	// Set the topology before Start can register this participant. This
	// includes hosts admitted after Lake started. A missing receipt
	// leaves the head upload path available.
	endpoint := f.endpoints[i-1]
	roster := peer.Roster{Since: endpoint.PeerSince}
	if endpoint.TracksTopology {
		roster.Through = -1
		if p.topology != nil && p.topology.Complete && p.topology.Revision > 0 {
			roster.Through = p.topology.Revision
		}
	}
	r.coordinator.SetRoster(participant, roster)
	sent := time.Now()
	started, err := remote.Start(ctx, hostexec.Spec{Handle: p.record.Handle, Coordinator: r.coordinatorAddress, Slots: f.slotsOf(i)}, r.token)
	if err != nil {
		return err
	}
	lease, err := started.Lease()
	if err != nil {
		// The build cannot renew this worker, so it does not use it.
		stopRemote(remote, p.record.Handle)
		return err
	}
	f.pool.started()
	go watchRemote(r.ctx, remote, p.record.Handle, lease, sent, func(e error) { f.pool.lose(participant, host, e) })
	return nil
}

// startPrepared admits the remote workers that were prepared before the
// coordinator started. The hosts start their workers at the same time, and
// a start that fails ends the build.
func (f *fleet) startPrepared() error {
	failures := make([]error, len(f.records))
	var starts sync.WaitGroup
	for i := 1; i < len(f.records); i++ {
		if f.remotes[i] == nil {
			continue
		}
		starts.Add(1)
		// A start on its way counts as capacity until it ends.
		f.pool.join()
		go func() {
			defer starts.Done()
			defer f.pool.joined()
			failures[i] = f.admit(f.run.ctx, i, &f.preparations[i])
		}()
	}
	starts.Wait()
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return nil
}

// joined handles one preparation that ran beside the build: it admits the
// worker, or records why the worker does not join.
func (f *fleet) joined(p preparedRemote) {
	r := f.run
	f.accept(p)
	// Lake may finish with cache hits before workers finish preparing.
	// Keep their ownership evidence, but do not start an unused worker
	// or replace the completed build's outcome with a cancellation error.
	if r.joinCtx.Err() != nil {
		f.pool.joined()
		return
	}
	i := p.index
	// A worker on demand joins like a late one: the build does not wait
	// for it, and its failure does not end the build.
	late := i > f.initial || r.cfg.WorkersOnDemand
	participant, host := f.specs[i].ParticipantID, f.endpoints[i-1].URL
	err := p.err
	if err == nil {
		err = compatibleParticipant(f.specs[i], p.description, r.head)
	}
	if err == nil {
		err = f.admit(r.joinCtx, i, &p.preparation)
	}
	if err == nil {
		// A late worker adds capacity when it registers; the build
		// does not wait for it.
		if !late {
			f.registered++
			// Registration is still bounded after Start, but a worker
			// that is warming does not delay any ready participant.
			go func(count int) {
				ready, stop := context.WithTimeout(r.joinCtx, r.cfg.ReadyTimeout)
				defer stop()
				if e := waitReady(ready, r.coordinator, r.cfg.Spec.AttemptID, func() int { return count - f.pool.lostCount() }); e != nil && r.joinCtx.Err() == nil {
					r.cancel(fmt.Errorf("initial worker registration: %w", e))
				}
			}(f.registered)
		}
		fmt.Fprintf(r.headLog, "builder admitted: participant=%s host=%s slots=%d\n", participant, host, f.slotsOf(i))
	}
	// Only after a started worker counts as live, so that a loss
	// beside this start never sees the pool empty.
	f.pool.joined()
	switch {
	case err == nil || r.joinCtx.Err() != nil:
	case late:
		// A late worker adds capacity; its failure does not end the build.
		fmt.Fprintf(r.headLog, "builder admission failed: participant=%s host=%s error=%v\n", participant, host, err)
		f.pool.failedJoin(fmt.Errorf("late worker admission left no capacity: %w", err))
	default:
		// Like a lost worker, a failed initial one ends the build
		// only when no other capacity remains.
		fmt.Fprintf(r.headLog, "builder preparation failed: participant=%s host=%s error=%v\n", participant, host, err)
		f.pool.failedJoin(fmt.Errorf("prepare initial worker %s: %w", participant, err))
	}
	if writeErr := writeResult(r.cfg.Directory, r.result); writeErr != nil {
		// The handles are on disk since their admission; this write
		// adds only progress, and the final write reports a failure.
		fmt.Fprintf(r.headLog, "builder result write failed: %v\n", writeErr)
	}
}

// admitLate reads the admission list and plans and prepares the workers
// that are new in it.
func (f *fleet) admitLate() {
	r := f.run
	if r.cfg.Admission == nil || f.admissionClosed || r.joinCtx.Err() != nil || r.cfg.WorkersOnDemand && !f.demanded {
		return
	}
	next, err := nextAdmissions(r.cfg, f.endpoints[:f.initial], f.late)
	if err != nil {
		fmt.Fprintln(r.headLog, "builder admission rejected:", err)
		return
	}
	for _, w := range next {
		// The late workers take their participant numbers in the order of
		// the list, as the controller reserved them. A host whose endpoint
		// is not valid stops this pass; the next poll tries it again before
		// any host after it.
		remote, err := hostservice.NewClient(r.cfg.Identity, w.Endpoint)
		if err != nil {
			fmt.Fprintf(r.headLog, "builder admission waits: host=%s error=%v\n", w.Endpoint.URL, err)
			break
		}
		i := len(f.specs)
		f.late = append(f.late, w)
		f.specs = append(f.specs, f.workerSpec(i))
		f.remotes = append(f.remotes, remote)
		f.endpoints = append(f.endpoints, w.Endpoint)
		r.result.Handles = append(r.result.Handles, f.specs[i].Handle())
		r.result.WorkerHosts = append(r.result.WorkerHosts, w.Endpoint.URL)
		// Recovery must know the handle before the host receives any
		// mutation. Without it the worker is not admitted, and no
		// other is: a late worker's failure does not end the build,
		// and the controller's release covers an unread reservation.
		if err = writeResult(r.cfg.Directory, r.result); err != nil {
			fmt.Fprintf(r.headLog, "builder admission rejected: host=%s error=%v\n", w.Endpoint.URL, err)
			f.late = f.late[:len(f.late)-1]
			f.specs, f.remotes, f.endpoints = f.specs[:i], f.remotes[:i], f.endpoints[:len(f.endpoints)-1]
			r.result.Handles, r.result.WorkerHosts = r.result.Handles[:i], r.result.WorkerHosts[:len(r.result.WorkerHosts)-1]
			f.admissionClosed = true
			break
		}
		// The late hosts prepare at the same time, beside the build and
		// beside any initial host that still prepares.
		f.prepareBeside(i)
	}
}

// demand starts the remote workers of a build with WorkersOnDemand when at
// least as many jobs as the head worker has slots waited for a slot at two
// progress samples in a row (about 2 s). The queue then holds another head
// worker's work: the build is wide. Fewer waiting jobs finish on the head
// worker sooner than a remote worker joins.
func (f *fleet) demand(waiting int) {
	r := f.run
	if !r.cfg.WorkersOnDemand || f.demanded || r.joinCtx.Err() != nil {
		return
	}
	if waiting < r.cfg.HeadWorkerSlots {
		f.samples = 0
		return
	}
	if f.samples++; f.samples < 2 {
		return
	}
	f.demanded = true
	fmt.Fprintf(r.headLog, "builder demand: waiting=%d initial_workers=%d\n", waiting, len(f.deferred))
	for _, i := range f.deferred {
		f.prepareBeside(i)
	}
	f.deferred = nil
	f.admitLate()
}

// stop asks every remote host to stop its worker and fetches the worker's
// log, all hosts at the same time. The returned function waits for them and
// gives their failures.
func (f *fleet) stop() (wait func() []error) {
	r := f.run
	failures := make([]error, len(f.remotes))
	var stops sync.WaitGroup
	for i, remote := range f.remotes {
		handle := r.result.Handles[i]
		if remote == nil || !f.owned[handle] {
			continue
		}
		stops.Go(func() {
			limit, stop := context.WithTimeout(context.Background(), stopLimit)
			defer stop()
			stopped, e := remote.Stop(limit, handle)
			if stopped.LoggingError != "" {
				r.logDrain.Record("remote worker log", errors.New(stopped.LoggingError))
			}
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				failures[i] = fmt.Errorf("stop remote worker: %w", oneLine(e))
			}
			log, logErr := diaglog.Open(filepath.Join(r.cfg.Directory, fmt.Sprintf("worker-%d.log", i)), diaglog.Default)
			if logErr == nil {
				logErr = remote.Log(limit, handle, r.logDrain.Writer(log.Name(), log))
				r.logDrain.Record(log.Name(), log.Close())
			}
			if logErr != nil && !errors.Is(logErr, os.ErrNotExist) {
				failures[i] = errors.Join(failures[i], fmt.Errorf("capture remote log: %w", oneLine(logErr)))
			}
		})
	}
	return func() []error {
		stops.Wait()
		return failures
	}
}

// unlock closes the use locks of the local workspaces.
func (f *fleet) unlock() {
	for _, lock := range f.useLocks {
		lock.Close()
	}
}

// headStay says why the build does not release its head workspace: the
// build retained it, or it stays for recovery with a reason. The zero value
// releases the head.
type headStay struct {
	retained bool
	recovery string
}

// pending lists, in the form of cleanup lines, the workspaces that the
// build still releases or leaves. The controller repairs each line by its
// own release.
func (f *fleet) pending(head headStay) []string {
	var lines []string
	for i, handle := range f.run.result.Handles {
		switch {
		case !f.owned[handle] || i == 0 && head.retained:
		case i == 0 && head.recovery != "":
			lines = append(lines, "the head workspace "+handle+" stays for recovery: "+head.recovery)
		default:
			lines = append(lines, "release "+handle+": the build ended before the release")
		}
	}
	if f.uncertain {
		lines = append(lines, uncertainPreparation)
	}
	return lines
}

// uncertainPreparation is the cleanup line of a failed preparation whose
// host may still hold a workspace.
const uncertainPreparation = "a preparation that failed may have left a workspace on its host"

// release releases the workspaces of the build. The remote hosts release
// theirs at the same time. The local manager then releases its workspaces
// in turn, the head last, unless the head stays. It returns the failures.
func (f *fleet) release(head headStay) []error {
	r := f.run
	handles := r.result.Handles
	failures := make([]error, len(handles))
	release := func(i int) {
		limit, stop := context.WithTimeout(context.Background(), r.cfg.ReleaseTimeout)
		defer stop()
		var e error
		if f.remotes[i] != nil {
			if expected, retry := f.retryRelease[handles[i]]; retry {
				e = releasePreparingRemote(limit, f.remotes[i], handles[i], expected)
			} else {
				_, e = f.remotes[i].Release(limit, handles[i])
			}
			e = oneLine(e)
		} else {
			_, e = r.cfg.Workspaces.Release(limit, handles[i])
		}
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			failures[i] = fmt.Errorf("release %s: %w", handles[i], e)
		}
	}
	var releases sync.WaitGroup
	for i := range handles {
		if f.remotes[i] != nil && f.owned[handles[i]] {
			releases.Go(func() {
				release(i)
			})
		}
	}
	releases.Wait()
	var failed []error
	for i := len(handles) - 1; i >= 0; i-- {
		switch {
		case !f.owned[handles[i]] || f.remotes[i] != nil:
		case i == 0 && head.recovery != "":
			failures[i] = fmt.Errorf("the head workspace %s stays for recovery: %s", handles[i], head.recovery)
		case i == 0 && head.retained:
		default:
			release(i)
		}
		if failures[i] != nil {
			failed = append(failed, failures[i])
		}
	}
	return failed
}
