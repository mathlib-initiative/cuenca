// Command cuenca-host serves the host API of one machine: source objects,
// workspace preparation, build workers, attempts and source preparations.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/attemptrun"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheprofiles"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/hoststate"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cuenca-host:", err)
		os.Exit(1)
	}
}

func run() error {
	var executor execution.Profile
	executor.Flags(flag.CommandLine)
	maintenanceLock := flag.String("maintenance-lock", "", "lock file that maintenance mode takes so that the host admits nothing; requests hold it shared (default: state/maintenance.lock)")
	state := flag.String("state", "", "persistent private state directory")
	listen := flag.String("listen", "127.0.0.1:8090", "HTTPS listen address of the host API (mutual TLS)")
	host := flag.String("advertise-host", "", "worker host name reachable from the head and peers")
	identityKey := flag.String("identity-key", "", "the host service's ML-DSA-87 key (PEM, PKCS#8 seed-only)")
	identityCertificate := flag.String("identity-certificate", "", "the host service's certificate (PEM)")
	trustFile := flag.String("trust", "", "trust file: the callers' certificates and their roles; the service reads it again when it changes")
	publisherConfig := flag.String("publisher-config", "", "root-owned cache outbox upload policy: endpoint, bucket, scopes and installation identity; no credentials. It enables the cache outbox routes of the role cache")
	tableFile := flag.String("toolchains", "", "installed toolchain table")
	worker := flag.String("worker", "", "absolute worker binary")
	cacheOutbox := flag.String("cache-outbox", "", "persistent pending native cache archives; no upload credentials")
	inputCacheMaxBytes := flag.Int64("input-cache-max-bytes", 0, "persistent worker input cache byte limit; 0 disables the cache")
	inputCacheMaxEntries := flag.Int("input-cache-max-entries", 0, "persistent worker input cache entry limit")
	inputCacheMinFreeBytes := flag.Int64("input-cache-min-free-bytes", 0, "free space to preserve on the worker input cache filesystem")

	maxWorkers := flag.Int("max-workers", 8, "maximum active build workers on this host")
	workerLease := flag.Duration("worker-lease", 30*time.Second, "how long a start or a renewal keeps a build's worker alive; a longer lease rides out longer network gaps to the head, and keeps the worker of a build that ended without a stop for that long")
	maxSlots := flag.Int("max-slots", runtime.NumCPU(), "maximum sum of active worker slots on this host")
	maxRunningAttempts := flag.Int("max-running-attempts", 0, "attempts that this machine runs at once as the head; 0 for a machine that takes none. The host starts the build of an attempt from the start file under state/attempts/start")
	headWorkerSlots := flag.Int("head-worker-slots", -1, "compiler slots configured for each attempt's head worker; must match the build launcher; -1 leaves capacity unknown")
	startLimit := flag.Duration("attempt-start-limit", attempt.DefaultStartLimit, "how long after its acceptance the host may start an attempt")
	minFreeBytes := flag.Uint64("min-free-bytes", 0, "free space of the state filesystem below which this machine takes no attempt; 0 checks nothing")
	peersFile := flag.String("peers", "", "JSON object from machine name to the endpoint of its host service: the worker hosts that an attempt here may name")
	cacheProfiles := flag.String("lake-cache-profiles", "", "directory of the installed native Lake cache profiles, DIR/<cache key>/<project>/profile.json; an attempt must name a project with a profile here and use worker_cache. Only one attempt per cache key can run at a time. The build launcher uses the same directory")
	maxPreparations := flag.Int("max-preparations", 0, "pinned source preparations that this machine runs at once; 0 for a machine that prepares none. The root dispatcher starts each capture from the start file under state/preparations/start")
	hostProjects := flag.String("host-projects", "", "host view of the project policy (host-projects.json): project to repository and toolchain")
	updatePin := flag.String("update-pin", "", "pin file of the software folder; PUT /v1/update writes it, and the host ends when it is idle after a pin of other software")
	updatePinID := flag.String("update-pin-id", "", "ID of the installed update pin, which /v1/info reports")
	topology := flag.Bool("topology", false, "receive signed peer updates for a worker-only host")
	invitation := flag.String("invitation", "", "invitation file of an owner-managed worker (JSON: sha256, generation, peer_revision, complete); /v1/info reports the invitation when complete is true")
	templateLimits := workspace.DefaultTemplateLimits()
	flag.Uint64Var(&templateLimits.MinUnallocatedBytes, "template-min-unallocated-bytes", templateLimits.MinUnallocatedBytes, "Btrfs unallocated space that the seal of a workspace template needs")
	flag.Parse()
	if *state == "" {
		return fmt.Errorf("--state is required")
	}
	if *workerLease < 10*time.Second || *workerLease > hostexec.MaxLease {
		return fmt.Errorf("--worker-lease must be from 10s to %s", hostexec.MaxLease)
	}
	root, err := filepath.Abs(*state)
	if err != nil {
		return err
	}
	if *identityKey == "" || *identityCertificate == "" || *trustFile == "" {
		return fmt.Errorf("--identity-key, --identity-certificate and --trust are required")
	}
	identity, err := servicetls.LoadIdentity(servicetls.ServiceHost, *identityKey, *identityCertificate)
	if err != nil {
		return err
	}
	receiver, err := servicetls.NewReceiver(identity, *trustFile)
	if err != nil {
		return err
	}
	layout := hoststate.Layout(root)
	limits := hostexec.Limits{
		Workers: *maxWorkers, Slots: *maxSlots, HostSlotsDir: layout.HostSlots(), CacheOutbox: *cacheOutbox, Executor: executor,
		InputCacheMaxBytes: *inputCacheMaxBytes, InputCacheMaxEntries: *inputCacheMaxEntries, InputCacheMinFreeBytes: *inputCacheMinFreeBytes,
	}
	if *inputCacheMaxBytes != 0 || *inputCacheMaxEntries != 0 || *inputCacheMinFreeBytes != 0 {
		limits.InputCacheDir = filepath.Join(root, "worker-input-cache")
	}
	table, err := buildcontext.LoadToolchains(*tableFile)
	if err != nil {
		return err
	}
	materialize, err := workspace.SelectMaterializer(prep.RecipeFormat, layout.Mirrors(), true)
	if err != nil {
		return err
	}
	workspaces, err := workspace.NewLocal(layout.Workspaces(), materialize)
	if err != nil {
		return err
	}
	workspaces.SetTemplateLimits(templateLimits)
	manager, err := hostexec.New(layout.Execution(), *worker, *host, workspaces, *workerLease, limits)
	if err != nil {
		return err
	}
	defer manager.Close()
	if *maintenanceLock == "" {
		*maintenanceLock = filepath.Join(root, "maintenance.lock")
	}
	if (*updatePin == "") != (*updatePinID == "") {
		return fmt.Errorf("--update-pin and --update-pin-id are required together")
	}
	s := hostservice.Service{MaintenanceLock: *maintenanceLock, Workspaces: workspaces, State: root, MinFreeBytes: *minFreeBytes, SealReserveBytes: templateLimits.MinUnallocatedBytes,
		// The installer puts the data image in /var/lib (deploy/host/configure.py).
		SystemDirectory: "/var/lib", Execution: manager, Sources: layout.Sources(), Role: receiver.RequestRole, SourceRetention: hostservice.DefaultSourceRetention, Info: hostservice.Info{SourceFormat: prep.RecipeFormat, Toolchains: table, UpdatePin: *updatePinID}, UpdatePinFile: *updatePin, InvitationFile: *invitation}
	if *topology {
		s.TopologyFile = "/config/topology.json"
		s.TopologyInbox = "/state/topology.pending"
	}
	outboxes := map[string]*cacheoutbox.Outbox{}
	if *publisherConfig != "" {
		policy, err := cacheoutbox.LoadConfig(*publisherConfig)
		if err != nil {
			return err
		}
		if want := filepath.Join(root, "cache-outbox"); *cacheOutbox != want {
			return fmt.Errorf("publisher requires --cache-outbox %s", want)
		}
		for _, entry := range table {
			policy.CacheKey = entry.CacheKey
			outbox, err := cacheoutbox.New(policy, root)
			if err != nil {
				return err
			}
			outboxes[entry.CacheKey] = outbox
		}
		boxes := []*cacheoutbox.Outbox{}
		for _, box := range outboxes {
			boxes = append(boxes, box)
		}
		s.Publisher, err = hostservice.NewOutboxPublisher(boxes...)
		if err != nil {
			return err
		}
	}
	if *headWorkerSlots < -1 {
		return fmt.Errorf("--head-worker-slots must be nonnegative or -1 for unknown")
	}
	if *headWorkerSlots >= 0 {
		s.HeadWorkerSlots = headWorkerSlots
	}
	if *maxRunningAttempts < 0 || *maxRunningAttempts > 64 || *startLimit < time.Second {
		return fmt.Errorf("invalid --max-running-attempts or --attempt-start-limit")
	}
	if *maxRunningAttempts > 0 {
		attempts, err := attempt.Open(layout.Attempts())
		if err != nil {
			return err
		}
		attempts.MaxRunningAttempts, attempts.StartLimit = *maxRunningAttempts, *startLimit
		s.Attempts = attempts
		s.PeerNames = func() (map[string]bool, error) {
			peers, err := attemptrun.LoadPeers(*peersFile)
			if err != nil {
				return nil, err
			}
			names := map[string]bool{}
			for name := range peers {
				names[name] = true
			}
			return names, nil
		}
		if _, err := s.PeerNames(); err != nil {
			return err
		}
	}
	if *maxPreparations < 0 || *maxPreparations > 64 {
		return fmt.Errorf("invalid --max-preparations")
	}
	if *maxPreparations > 0 {
		native := preparation.Native{
			Toolchains: table, Executor: executor, Mirrors: layout.Mirrors(), Runtime: *updatePinID,
			Cgroup: "/sys/fs/cgroup/cuenca.slice/cuenca-host.service",
		}
		if err := openPreparations(&s, layout, *hostProjects, *maxPreparations, native); err != nil {
			return err
		}
	}
	if *cacheProfiles != "" {
		s.CacheProfiles = *cacheProfiles
		// The installer writes a complete catalog; anything else is a
		// configuration error that stops the host before it admits work.
		var stores []string
		for _, entry := range table {
			profiles, err := cacheprofiles.Projects(filepath.Join(*cacheProfiles, entry.CacheKey))
			if err != nil {
				return err
			}
			stores = append(stores, cacheprofiles.Stores(profiles)...)
		}
		// A build that died left its new artifacts in a private upper. They
		// enter the shared store before this host serves evidence; a failure
		// leaves them in place for the evidence route to try again.
		if err := hostservice.ReclaimCaches(stores); err != nil {
			fmt.Fprintln(os.Stderr, "cuenca-host:", err)
		}
		// The head serves its one shared artifact store to the cache service
		// on the cache outbox routes, so no other service reads the store.
		if s.Publisher != nil {
			for _, directory := range stores {
				box := outboxes[filepath.Base(directory)]
				if box == nil {
					return fmt.Errorf("cache store names no installed toolchain")
				}
				store, err := cacheoutbox.NewStore(box, directory, &s)
				if err != nil {
					return err
				}
				s.Publisher.SetStore(store)
			}
		}
	}
	// The free-space loop of the state filesystem: the workspace templates,
	// the Git mirrors and the cache directories of each cache key. A head
	// (installed profiles and an attempt store) also has its shared native
	// store, and a host that prepares sources its capture mirrors.
	disk := []diskspace.Task{{Name: "templates", Source: workspaces.TemplateSource()},
		{Name: "git-mirrors", Source: prep.MirrorSource(layout.Mirrors())}}
	if s.Preparations != nil {
		disk = append(disk, diskspace.Task{Name: "capture-mirrors", Source: s.Preparations.CaptureMirrors(layout.CaptureMirrors())})
	}
	// The stores of a cache key, as the builds and workers of this host use
	// them.
	s.StoresOf = func(key string) hostservice.Stores {
		stores := hostservice.Stores{Head: filepath.Join(filepath.Dir(root), "native-lake-cache", key), WorkerNative: workspaces.NativeCacheDirectory(key),
			Mathlib: hostservice.MathlibGlob(filepath.Dir(root), key)}
		if limits.CacheOutbox != "" {
			stores.Outbox = filepath.Join(limits.CacheOutbox, key)
		}
		if limits.InputCacheDir != "" {
			stores.InputCache = filepath.Join(limits.InputCacheDir, key)
		}
		return stores
	}
	for _, entry := range table {
		stores := s.StoresOf(entry.CacheKey)
		if *cacheProfiles == "" || s.Attempts == nil {
			stores.Head = ""
		}
		disk = append(disk, hostservice.CacheTasks(entry.CacheKey, stores, s.Attempts)...)
	}
	s.Disk = &diskspace.Loop{Path: root, Tasks: disk}
	handler, err := s.Handler()
	if err != nil {
		return err
	}
	// The zero Protocols is HTTP/1.1 only.
	server := &http.Server{Addr: *listen, Handler: handler, TLSConfig: receiver.TLSConfig(), Protocols: new(http.Protocols), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Minute, WriteTimeout: 6 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	done := make(chan error, 1)
	// The TLS configuration holds the identity; no file names are needed.
	go func() { done <- server.ListenAndServeTLS("", "") }()
	// After a pin of other software, the host ends when it is idle. It holds
	// the maintenance lock until the process ends, so it admits nothing more.
	var updateLock io.Closer
	if *updatePin != "" {
		go func() {
			tick := time.NewTicker(5 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				if lock, ok := s.UpdateRestart(); ok {
					updateLock = lock
					fmt.Fprintln(os.Stderr, "cuenca-host: the host ends for the installation of a new update pin")
					cancel()
					return
				}
			}
		}()
	}
	defer func() {
		if updateLock != nil {
			updateLock.Close()
		}
	}()
	go s.Maintain(ctx)
	select {
	case err = <-done:
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := server.Shutdown(shutdown); e != nil {
			_ = server.Close()
		}
		err = <-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// openPreparations opens the preparation store of this host. The capture
// mirrors are a directory of their own, apart from the materializer's
// mirrors: the sandbox writes them, and Git does not check an object's hash
// when it reads it.
func openPreparations(s *hostservice.Service, layout hoststate.Layout, hostProjects string, places int, native preparation.Native) error {
	if hostProjects == "" {
		return fmt.Errorf("preparations need --host-projects")
	}
	view, err := policy.LoadHostView(hostProjects)
	if err != nil {
		return err
	}
	mirrors, materializer := layout.CaptureMirrors(), layout.Mirrors()
	if mirrors == materializer || strings.HasPrefix(mirrors, materializer+string(filepath.Separator)) || strings.HasPrefix(materializer, mirrors+string(filepath.Separator)) {
		return fmt.Errorf("the capture mirrors must be apart from the materializer mirrors")
	}
	if err := os.MkdirAll(mirrors, 0700); err != nil {
		return err
	}
	if err := os.Chmod(mirrors, 0700); err != nil {
		return err
	}
	store, err := preparation.Open(layout.Preparations(), preparation.Config{Native: &native, Sources: layout.Sources(), Projects: view, MaxActive: places})
	if err != nil {
		return err
	}
	s.Preparations = store
	return nil
}
