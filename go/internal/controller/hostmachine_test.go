package controller

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
	"github.com/mathlib-initiative/cuenca/go/internal/hoststate"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// realHost is a host service with an attempt store, as cuenca-host makes it.
// The controller reaches it through prepared, whose preparations succeed at
// once with the fixture source; the preparation routes have their own
// contract tests in hostservice.
type realHost struct {
	machine    *HostMachine
	prepared   *preparedHost
	attempts   *attempt.Store
	layout     hoststate.Layout
	workspaces *workspace.Local
	tc         string
}

func startHost(t *testing.T, name string) *realHost {
	t.Helper()
	return startHostWith(t, name, "")
}

// startHostWith starts a host with the toolchain at tc, or with one of its
// own.
func startHostWith(t *testing.T, name, tc string) *realHost {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := hoststate.Layout(filepath.Join(root, "state"))
	if tc == "" {
		tc = filepath.Join(root, "tc")
	}
	frontendtest.Install(t, filepath.Join(tc, "default"))
	for _, tool := range []string{"lean", "lake"} {
		if err := os.MkdirAll(filepath.Join(tc, "default", "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tc, "default", "bin", tool), []byte("#!/bin/sh\necho test\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A workspace of one package, without a build.
	materialize := func(_ context.Context, r workspace.Spec, destination string) (buildcontext.Description, error) {
		toolchain, err := buildcontext.InspectToolchain(r.ToolchainRoot)
		if err != nil {
			return buildcontext.Description{}, err
		}
		if err := os.MkdirAll(filepath.Join(destination, "workspace/.lake"), 0700); err != nil {
			return buildcontext.Description{}, err
		}
		if err := os.WriteFile(filepath.Join(destination, "packages.json"), []byte(`{"version":"1.2.0","packages":[]}`), 0600); err != nil {
			return buildcontext.Description{}, err
		}
		return buildcontext.Description{Workspace: "workspace", LakeDir: "workspace/.lake", PackagesFile: "packages.json", ToolchainRoot: r.ToolchainRoot, Toolchain: toolchain}, nil
	}
	workspaces, err := workspace.NewLocal(layout.Workspaces(), materialize)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := hostexec.New(layout.Execution(), "/unused/worker", "127.0.0.1", workspaces, time.Minute, hostexec.Limits{Workers: 2, Slots: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	attempts, err := attempt.Open(layout.Attempts())
	if err != nil {
		t.Fatal(err)
	}
	tlsHost := newHostTLS(t)
	service := &hostservice.Service{Workspaces: workspaces, State: string(layout), MinFreeBytes: 1, Execution: manager, Sources: layout.Sources(), Role: tlsHost.receiver.RequestRole,
		Attempts: attempts, HeadWorkerSlots: new(1), Peers: map[string]bool{}, Info: hostservice.Info{SourceFormat: "git-recipe-v2", Toolchains: buildcontext.ToolchainTable{pin: {CacheKey: envA, SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",

			Directory: tc}},
		}}
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	machine := tlsHost.machine(t, name, handler)
	return &realHost{machine: machine, prepared: &preparedHost{HostMachine: machine, layout: layout}, attempts: attempts, layout: layout, workspaces: workspaces, tc: tc}
}

// preparedHost stores the fixture source as a host preparation would and
// reports the preparation as succeeded.
type preparedHost struct {
	*HostMachine
	layout hoststate.Layout
}

func (p *preparedHost) Prepare(_ context.Context, spec preparation.Spec) (preparation.Status, error) {
	if err := os.MkdirAll(p.layout.Sources(), 0700); err != nil {
		return preparation.Status{}, err
	}
	if err := os.WriteFile(p.layout.Source(sourceDigest), []byte(sourceContent), 0600); err != nil {
		return preparation.Status{}, err
	}
	return p.Preparation(context.Background(), spec.Name)
}

func (p *preparedHost) Preparation(_ context.Context, name string) (preparation.Status, error) {
	return preparation.Status{Name: name, State: preparation.StateEnded, Result: &preparation.Result{State: preparation.Succeeded, Toolchain: pin, ToolchainSHA256: fixtureToolchains(envA)[pin].SHA256,
		SourceSHA256: sourceDigest, SourceBytes: int64(len(sourceContent))}}, nil
}

func (p *preparedHost) Status(ctx context.Context) (MachineStatus, error) {
	status, err := p.HostMachine.Status(ctx)
	status.MaxPreparations = 1
	return status, err
}

func (p *preparedHost) CancelPreparation(context.Context, string) error  { return nil }
func (p *preparedHost) ReleasePreparation(context.Context, string) error { return nil }
func (p *preparedHost) PreparationLog(context.Context, string, io.Writer) error {
	return nil
}

// unit does what the host's unit and the build do for each start file:
// take the attempt, write a result and the logs, and end it. It skips a start
// request that the attempt store does not begin.
func (h *realHost) unit(t *testing.T, state string) []string {
	t.Helper()
	entries, err := os.ReadDir(h.attempts.StartDirectory())
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	for _, e := range entries {
		if err := os.Remove(filepath.Join(h.attempts.StartDirectory(), e.Name())); err != nil {
			t.Fatal(err)
		}
		run, err := h.attempts.Begin(e.Name())
		if err != nil {
			continue
		}
		spec := run.Record.Spec
		if _, err := os.Stat(h.layout.Source(spec.SourceSHA256)); err != nil {
			t.Fatal("the build finds no source object: ", err)
		}
		if err := os.Mkdir(h.attempts.ResultDirectory(spec.Name), 0700); err != nil {
			t.Fatal(err)
		}
		result, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: spec.Name, State: state, Cleanup: true})
		if err := os.WriteFile(filepath.Join(h.attempts.ResultDirectory(spec.Name), "result.json"), result, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.attempts.LogFile(spec.Name), []byte("built "+strings.Join(spec.LakeArguments, " ")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h.attempts.ResultDirectory(spec.Name), "coordinator.log"), []byte("assigned\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run.End(); err != nil {
			t.Fatal(err)
		}
		ran = append(ran, spec.Name)
	}
	return ran
}

func hostHarness(t *testing.T, hosts ...*realHost) (*Controller, *Store, identity.Caller, Request) {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.WorkerCache = false
	project.RuntimeLogs = RuntimeLogsAlways
	cfg.Projects["tauceti"] = project
	var machines []Machine
	for _, h := range hosts {
		machines = append(machines, h.prepared)
	}
	c, err := New(store, cfg, machines, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, store, caller("agent", "tauceti"), Request{RequestID: "r", Project: "tauceti", Commit: commitA, Targets: []string{"TauCeti"}}
}

const sourceContent = "frozen sources"

// sha256 of sourceContent
const sourceDigest = "c2e8be9b8e74a0f81f62b747db0ecd46d892bfd602888f46d98fbc2441ac1ef3"

func TestRequestRunsOnAHostServiceAndIsReleasedThere(t *testing.T) {
	host := startHost(t, "m1")
	c, store, agent, request := hostHarness(t, host)
	ctx := t.Context()
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	record, _ := c.Get(agent, "r")
	if a := record.Current(); a == nil || !a.Confirmed || a.Machine != "m1" || record.SourceSHA256 != sourceDigest {
		t.Fatalf("%+v", record)
	}
	status, err := host.machine.Status(ctx)
	if err != nil || status.Attempts != 1 || status.MaxRunningAttempts != 1 || status.Toolchains[pin].CacheKey != envA || status.FreeBytes < 1 || status.MinFreeBytes != 1 || status.HeadWorkerSlots == nil || *status.HeadWorkerSlots != 1 {
		t.Fatalf("%+v %v", status, err)
	}
	if ran := host.unit(t, StateSucceeded); len(ran) != 1 || ran[0] != "r-a1" {
		t.Fatal(ran)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	record, _ = c.Get(agent, "r")
	if record.State != StateSucceeded {
		t.Fatalf("%+v", record)
	}
	var log bytes.Buffer
	if err := c.Log(agent, "r", &log); err != nil || log.String() != "built TauCeti\n" {
		t.Fatalf("%q %v", log.String(), err)
	}
	archive, err := os.Open(filepath.Join(store.ResultPath("r", 1), "runtime-logs.tar"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if h, err := tar.NewReader(archive).Next(); err != nil || h.Name != "coordinator.log" {
		t.Fatal(h, err)
	}
	// The machine keeps nothing of an attempt whose result files are stored.
	if _, err := host.attempts.Load("r-a1"); !errors.Is(err, attempt.ErrUnknown) {
		t.Fatal("the attempt stays on its machine: ", err)
	}
}

func TestMachineUsesOnlyConfirmedTopology(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		receipt *hostservice.InstalledTopology
		through int64
	}{
		{nil, -1},
		{&hostservice.InstalledTopology{Revision: 1, Complete: true}, -1},
		{&hostservice.InstalledTopology{Revision: 2, Complete: true}, 2},
		{&hostservice.InstalledTopology{Revision: 3, SHA256: digest}, -1},
		{&hostservice.InstalledTopology{Revision: 3, Complete: true}, -1},
		{&hostservice.InstalledTopology{Revision: 3, Complete: true, SHA256: digest}, 3},
		{&hostservice.InstalledTopology{Revision: 4, Complete: true}, -1},
	} {
		m := tlsMachine(t, "worker", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(hostservice.Status{Info: hostservice.Info{Version: hostservice.InfoVersion, Topology: tc.receipt}})
		}))
		m.roster.Through = 2
		m.topology = &delivery{desired: &hostservice.Topology{Revision: 3, SHA256: digest}}
		status, err := m.Status(t.Context())
		if err != nil || (status.Unfit != "") != (tc.through < 0) || status.Roster.Through != tc.through {
			t.Fatalf("receipt %+v: through %d, unfit %q, error %v", tc.receipt, status.Roster.Through, status.Unfit, err)
		}
	}
}

// A machine that the configuration does not mark as a head prepares no
// source and runs no attempt, also when it reports the capacity for both.
func TestAWorkerOnlyMachineNeitherPreparesNorRunsAttempts(t *testing.T) {
	worker, head := startHost(t, "m1"), startHost(t, "m2")
	worker.machine.head = false
	ctx := t.Context()
	status, err := worker.prepared.Status(ctx)
	if err != nil || status.MaxPreparations < 1 || status.MaxRunningAttempts < 1 || status.HeadWorkerSlots == nil || *status.HeadWorkerSlots < 1 || status.Head {
		t.Fatalf("the worker-only machine: %+v %v", status, err)
	}
	c, _, agent, request := hostHarness(t, worker, head)
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	record, _ := c.Get(agent, "r")
	if a := record.Current(); a == nil || a.Machine != "m2" || len(record.Preparations) != 1 || record.Preparations[0].Machine != "m2" {
		t.Fatalf("%+v", record)
	}
	if entries, err := os.ReadDir(worker.attempts.StartDirectory()); err != nil || len(entries) != 0 {
		t.Fatalf("the worker-only machine got an attempt: %v %v", entries, err)
	}
}

func TestAttemptThatTheHostNeverStartedIsPlacedAgain(t *testing.T) {
	head := startHost(t, "m1")
	now := time.Now()
	clock := func() time.Time { return now }
	head.attempts.Now = clock
	c, _, agent, request := hostHarness(t, head)
	c.Now = clock
	ctx := t.Context()
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	// The unit of the head machine does not run. After the start limit, the
	// machine reports an attempt that ended with nothing; the next attempt
	// prepares the source again (the same digest) on the only machine.
	now = now.Add(head.attempts.StartLimit + time.Second)
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	record, _ := c.Get(agent, "r")
	if len(record.Attempts) != 2 || record.Attempts[0].Outcome != OutcomeAbandoned || record.Current().Machine != "m1" || len(record.Preparations) != 2 || record.Preparations[1].SourceSHA256 != record.SourceSHA256 {
		t.Fatalf("%+v", record)
	}
	// The late unit runs only the new attempt.
	if ran := head.unit(t, StateSucceeded); len(ran) != 1 || ran[0] != "r-a2" {
		t.Fatal("ran: ", ran)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if record, _ = c.Get(agent, "r"); record.State != StateSucceeded {
		t.Fatalf("%+v", record)
	}
}

func TestCancellationReachesTheBuildThroughTheHostService(t *testing.T) {
	host := startHost(t, "m1")
	c, _, agent, request := hostHarness(t, host)
	ctx := t.Context()
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := host.attempts.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Cancel(agent, "r"); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host.attempts.CancelFile("r-a1")); err != nil {
		t.Fatal("the build finds no cancellation: ", err)
	}
	if record, _ := c.Get(agent, "r"); record.State != StateRunning {
		t.Fatalf("%+v", record)
	}
	if err := os.Mkdir(host.attempts.ResultDirectory("r-a1"), 0700); err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: "r-a1", State: StateCancelled, Cleanup: true})
	if err := os.WriteFile(filepath.Join(host.attempts.ResultDirectory("r-a1"), "result.json"), result, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if record, _ := c.Get(agent, "r"); record.State != StateCancelled {
		t.Fatalf("%+v", record)
	}
}

// The build runs as the owner of the attempt's directory and can damage its
// record. The machine still takes the cancel of such an attempt, and the
// controller releases it when it has ended.
func TestAttemptWithADamagedRecordIsCancelledAndReleased(t *testing.T) {
	host := startHost(t, "m1")
	c, store, agent, request := hostHarness(t, host)
	ctx := t.Context()
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := host.attempts.Begin("r-a1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host.layout.Attempts(), "records", "r-a1", "record.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Cancel(agent, "r"); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host.attempts.CancelFile("r-a1")); err != nil {
		t.Fatal("the build finds no cancellation: ", err)
	}
	if record, _ := c.Get(agent, "r"); record.State != StateRunning {
		t.Fatalf("%+v", record)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if record, _ := c.Get(agent, "r"); record.State != StateCancelled {
		t.Fatalf("%+v", record)
	}
	if pending, err := store.PendingReleases(); err != nil || len(pending) != 0 {
		t.Fatalf("the attempt is still to release: %+v %v", pending, err)
	}
	if _, err := host.attempts.Load("r-a1"); !errors.Is(err, attempt.ErrUnknown) {
		t.Fatal("the attempt stays on its machine: ", err)
	}
}

func TestConfigurationFile(t *testing.T) {
	dir := t.TempDir()
	token := func(name, value string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ci, other := token("ci", strings.Repeat("k", 40)), token("other", strings.Repeat("p", 40))
	tlsFields, host := configTLS(t)
	writePolicy := func(principal string) string {
		path := filepath.Join(dir, "policy.json")
		data := `{"version":1,"projects":{"tauceti":{"package_dir":".","prepare":"locked","repository":"https://github.com/TauCetiProject/TauCeti",
			"cache":{"revision_maps":true,"platform_independent":true},"build":{"deadline_seconds":600,"remote_workers":2}}},
			"access":{"principals":{"` + principal + `":{"projects":["tauceti"],"priority":2}}}}`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	policyFile := writePolicy("ci")
	write := func(content string) File {
		path := filepath.Join(dir, "controller.json")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		file, err := ReadFile(path)
		if err != nil {
			return File{PolicyFile: "/unreadable"}
		}
		return file
	}
	machine := `{"name":"m1","url":"https://10.0.0.2:8090","certificate":` + host + `,"instance_id":"6bbf170d-2f68-43a0-813a-4329e69380cf","head":true}`
	good := `{"reserve_bytes":1,"policy_file":"` + policyFile + `",` + tlsFields + `,"toolchains":{"` + pin + `":{"cache_key":"` + envA + `","sha256":"` + strings.Repeat("d", 64) + `"}},
		"machines":[` + machine + `],
		"credentials":{"principals":{"ci":"` + ci + `"}}}`
	loaded, err := write(good).Load()
	if err != nil {
		t.Fatal(err)
	}
	project := loaded.Config.Projects["tauceti"]
	if loaded.Config.MaxAttempts != 2 || len(loaded.Machines) != 1 || loaded.Machines[0].(*HostMachine).InstanceID() != "6bbf170d-2f68-43a0-813a-4329e69380cf" || !loaded.Machines[0].(*HostMachine).head || loaded.Credentials.Tokens["ci"] != strings.Repeat("k", 40) ||
		loaded.Config.Toolchains[pin].CacheKey != envA || !project.WorkerCache || !project.NativeCache || project.MaxRemoteWorkers != 2 ||
		loaded.Config.Priorities["ci"] != 2 || loaded.Publisher.Name != CachePublisherName ||
		loaded.Observer != nil {
		t.Fatalf("%+v", loaded)
	}
	for name, bad := range map[string]string{
		"unknown field":         strings.Replace(good, `"machines"`, `"principals":[],"machines"`, 1),
		"retired project field": strings.Replace(good, `"machines"`, `"projects":{},"machines"`, 1),
		"fixed limit":           strings.Replace(good, `"machines"`, `"max_attempts":2,"machines"`, 1),
		"removed limit":         strings.Replace(good, `"machines"`, `"preparation_seconds":1800,"machines"`, 1),
		"invalid cache key":     strings.Replace(good, envA, "../escape", 1),
		"no machine":            strings.Replace(good, machine, ``, 1),
		"machine without TLS":   strings.Replace(good, `"url":"https://10.0.0.2:8090"`, `"url":"http://10.0.0.2:8090"`, 1),
		"unknown machine field": strings.Replace(good, `"certificate":`+host, `"certificate":`+host+`,"extra":"x"`, 1),
		"no identity":           strings.Replace(good, tlsFields+",", ``, 1),
		"machine name":          strings.Replace(good, `"name":"m1"`, `"name":"M 1"`, 1),
		"instance":              strings.Replace(good, `"instance_id":"6bbf170d-2f68-43a0-813a-4329e69380cf"`, `"instance_id":"x"`, 1),
		"unknown principal":     strings.Replace(good, `"principals":{"ci"`, `"principals":{"other"`, 1),
		"shared token":          strings.Replace(good, `"principals":{"ci":"`+ci+`"}`, `"principals":{"ci":"`+ci+`","other":"`+ci+`"}`, 1),
		"retired publisher":     strings.Replace(good, `"principals":{"ci":"`+ci+`"}`, `"principals":{"ci":"`+ci+`"},"cache_publisher":"`+other+`"`, 1),
	} {
		if _, err := write(bad).Load(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A machine certificate that is not valid makes that machine unavailable, not the file invalid.
	second := strings.NewReplacer(`"m1"`, `"m2"`, "10.0.0.2", "10.0.0.3", host, `"none"`, "6bbf170d", "7bbf170d").Replace(machine)
	if loaded, err := write(strings.Replace(good, machine, machine+","+second, 1)).Load(); err != nil || len(loaded.Machines) != 2 {
		t.Fatalf("a machine without a valid certificate: %v", err)
	}
	// An internal principal name is reserved; the role admin has none.
	writePolicy(ObserverName)
	if _, err := write(strings.Replace(good, `"principals":{"ci"`, `"principals":{"`+ObserverName+`"`, 1)).Load(); err == nil {
		t.Error("a policy principal took an internal name")
	}
	writePolicy("admin")
	if _, err := write(strings.Replace(good, `"principals":{"ci"`, `"principals":{"admin"`, 1)).Load(); err != nil {
		t.Errorf("the public principal admin: %v", err)
	}
}

func TestMachineOfAnotherHostAPIVersionTakesNoAttempt(t *testing.T) {
	var calls []string
	var mu sync.Mutex
	machine := tlsMachine(t, "m1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/status" {
			calls = append(calls, r.Method+" "+r.URL.Path)
			http.Error(w, "not here", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(hostservice.Status{Info: hostservice.Info{Version: hostservice.InfoVersion - 1, SourceFormat: "git-recipe-v2", Toolchains: fixtureToolchains(envA)},
			Workers: []hostexec.Status{}, Attempts: []attempt.Status{}, MaxRunningAttempts: 1, MaxWorkers: 1, MaxSlots: 1, FreeBytes: 1 << 40})
	}))
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cfg := config()
	project := cfg.Projects["tauceti"]
	project.WorkerCache = false
	cfg.Projects["tauceti"] = project
	var logged bytes.Buffer
	c, err := New(store, cfg, []Machine{machine}, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	agent := caller("agent", "tauceti")
	if _, _, err := c.Submit(agent, Request{RequestID: "r", Project: "tauceti", Commit: commitA, Targets: []string{"TauCeti"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	record, err := c.Get(agent, "r")
	mu.Lock()
	defer mu.Unlock()
	if err != nil || record.State != StateQueued || len(record.Attempts) != 0 || len(calls) != 0 {
		t.Fatalf("%+v %v; calls %v", record, err, calls)
	}
	if want := fmt.Sprintf("host API version %d; this controller speaks version %d", hostservice.InfoVersion-1, hostservice.InfoVersion); !strings.Contains(logged.String(), want) {
		t.Fatalf("the log does not say why: %s", logged.String())
	}
}

func TestHostMachineRequiresActivatedInvitation(t *testing.T) {
	for _, reported := range []int64{0, 1, 2, 3} {
		machine := tlsMachine(t, "owner", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			info := hostservice.Info{Version: hostservice.InfoVersion}
			if reported != 0 {
				info.Invitation = &hostservice.InstalledInvitation{PeerRevision: reported}
			}
			_ = json.NewEncoder(w).Encode(hostservice.Status{Info: info})
		}))
		machine.roster.Through = 2
		status, err := machine.Status(t.Context())
		if err != nil || (status.Unfit != "") != (reported < 2) || status.Roster.Through != 2 {
			t.Fatalf("reported %d: roster %+v, unfit %q, err %v", reported, status.Roster, status.Unfit, err)
		}
	}
}

func TestHostMachineReadsOptionalHeadCapacity(t *testing.T) {
	for _, slots := range []*int{nil, new(0), new(4), new(-1)} {
		label := "missing"
		if slots != nil {
			label = fmt.Sprint(*slots)
		}
		t.Run(label, func(t *testing.T) {
			machine := tlsMachine(t, "head", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(hostservice.Status{
					Info:            hostservice.Info{Version: hostservice.InfoVersion, SourceFormat: "git-recipe-v2", Toolchains: fixtureToolchains(envA)},
					HeadWorkerSlots: slots,
				})
			}))
			status, err := machine.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if slots == nil {
				if status.HeadWorkerSlots != nil || status.Unfit != "" {
					t.Fatalf("old host capability was invented or excluded from remote execution: %+v", status)
				}
			} else if status.HeadWorkerSlots == nil || *status.HeadWorkerSlots != *slots || (status.Unfit != "") != (*slots < 0) {
				t.Fatalf("advertised head capacity: %+v", status)
			}
		})
	}
}

func TestHostLogRetainsLateFailureWithinControllerBudget(t *testing.T) {
	host := startHost(t, "m1")
	c, _, agent, request := hostHarness(t, host)
	if _, _, err := c.Submit(agent, request); err != nil {
		t.Fatal(err)
	}
	if err := c.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	host.unit(t, StateFailed)
	path := host.attempts.LogFile("r-a1")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	start, diagnostic := "build began\n", "ReadPackageTwistHeq: compiler panic SIGABRT\n"
	if _, err = f.WriteString(start); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(attempt.MaxRuntimeLogBytes+4096, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(diagnostic); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	var raw countingLog
	if err := host.machine.client.AttemptLog(t.Context(), "r-a1", &raw); err != nil || raw.n <= maxBuildLogBytes {
		t.Fatalf("raw endpoint was truncated: %d %v", raw.n, err)
	}
	if err := c.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	var viewed countingLog
	if err := c.Log(agent, "r", &viewed); err != nil {
		t.Fatal(err)
	}
	if viewed.n > maxBuildLogBytes || !strings.HasPrefix(viewed.first, start) || !strings.Contains(viewed.last, diagnostic) {
		t.Fatalf("bounded client log lost diagnostics: bytes=%d head=%q tail=%q", viewed.n, viewed.first, viewed.last)
	}
	if viewed.n != maxBuildLogBytes {
		t.Fatalf("unexpected bounded size %d", viewed.n)
	}
}

type countingLog struct {
	n           int64
	first, last string
}

func (w *countingLog) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	if len(w.first) < 128 {
		n := min(128-len(w.first), len(p))
		w.first += string(p[:n])
	}
	if len(p) >= 256 {
		w.last = string(p[len(p)-256:])
	} else {
		w.last += string(p)
		if len(w.last) > 256 {
			w.last = w.last[len(w.last)-256:]
		}
	}
	return len(p), nil
}

// A machine that runs other software than the configuration pins gets the
// pin and takes no new work. Its host service keeps the pin in memory, and
// ends for it when it is idle and has run for UpdateRetry; only then does
// it write the pin file. A start after a failed installation ends again for
// the pin only after UpdateRetry.
func TestMachineOfOtherSoftwareGetsThePinAndEndsWhenIdle(t *testing.T) {
	root := t.TempDir()
	workspaces, err := workspace.NewLocal(filepath.Join(root, "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	installed, pinned := strings.Repeat("a", 64), strings.Repeat("b", 64)
	tlsHost := newHostTLS(t)
	toolchains := fixtureToolchains(envA)
	for pin, entry := range toolchains {
		entry.Directory = "/toolchain"
		toolchains[pin] = entry
	}
	clock := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	// Each start of the host service is a new Service with the installed software.
	var mu sync.Mutex
	var active http.Handler
	start := func(installedPin string) *hostservice.Service {
		service := &hostservice.Service{MaintenanceLock: filepath.Join(root, "maintenance.lock"), Workspaces: workspaces, Execution: &hostexec.Manager{},
			Sources: filepath.Join(root, "sources"), Role: tlsHost.receiver.RequestRole, UpdatePinFile: filepath.Join(root, "pin.json"), Now: now,
			Info: hostservice.Info{SourceFormat: "git-recipe-v2", Toolchains: toolchains, UpdatePin: installedPin}}
		handler, err := service.Handler()
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		active = handler
		mu.Unlock()
		return service
	}
	service := start(installed)
	endpoint := tlsHost.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handler := active
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	machine, err := NewHostMachine("m1", tlsHost.controller.TLS, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Hour)
	if _, ok := service.UpdateRestart(); ok {
		t.Fatal("the host ends without a new pin")
	}
	pin := hostservice.UpdatePin{ID: pinned, Runtime: json.RawMessage(`{"url":"https://example.org/r.tar.zst"}`), ToolchainSet: json.RawMessage(`{"version":1}`)}
	// A head, which calls the control API of its peers, does not reach the update route.
	headClient, err := hostservice.NewClient(tlsHost.head.TLS, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	var refused *hostservice.StatusError
	if _, err := headClient.PutUpdate(t.Context(), pin); !errors.As(err, &refused) || refused.Code != http.StatusForbidden {
		t.Fatalf("a head sent an update pin: %v", err)
	}
	if _, ok := service.UpdateRestart(); ok {
		t.Fatal("a pin of a head ends the host")
	}
	// The controller sends the pin over its own client: the role controller reaches the update route.
	machine.update = &pin
	status, err := machine.Status(t.Context())
	if err != nil || !strings.Contains(status.Unfit, pinned) {
		t.Fatalf("the machine is not unfit: %+v %v", status, err)
	}
	// Until the host ends, the pin is only in memory: a start never installs it while builds run.
	if _, err := os.Stat(service.UpdatePinFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the pin file exists before the end: %v", err)
	}
	// A request in flight holds the maintenance lock shared: the host waits.
	admission, err := buildcontext.Lock(service.MaintenanceLock, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := service.UpdateRestart(); ok {
		t.Fatal("the host ends during a request")
	}
	admission.Close()
	lock, ok := service.UpdateRestart()
	if !ok {
		t.Fatal("an idle host with a new pin does not end")
	}
	var written hostservice.UpdatePin
	if data, err := os.ReadFile(service.UpdatePinFile); err != nil || json.Unmarshal(data, &written) != nil || written.ID != pinned {
		t.Fatalf("the host did not write the pin at its end: %s %v", data, err)
	}
	if _, err := buildcontext.Lock(service.MaintenanceLock, false, true); err == nil {
		t.Fatal("the ending host admits work")
	}
	lock.Close()
	// The installation failed, and the host starts with the old software. It
	// gets the pin again, and ends for it again only after UpdateRetry.
	service = start(installed)
	if status, err := machine.Status(t.Context()); err != nil || status.Unfit == "" {
		t.Fatalf("%+v %v", status, err)
	}
	if _, ok := service.UpdateRestart(); ok {
		t.Fatal("the host ends again at once after a failed installation")
	}
	clock = clock.Add(hostservice.UpdateRetry)
	lock, ok = service.UpdateRestart()
	if !ok {
		t.Fatal("the host does not try the pin again after the retry time")
	}
	lock.Close()
	// A machine that runs the pinned software is fit.
	start(pinned)
	if status, err := machine.Status(t.Context()); err != nil || status.Unfit != "" {
		t.Fatalf("%+v %v", status, err)
	}
}

// A machine that is unfit for another reason also gets the pin.
func TestMachineOfAnotherHostAPIVersionAlsoGetsTheUpdatePin(t *testing.T) {
	var mu sync.Mutex
	var put []string
	machine := tlsMachine(t, "m1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/v1/update" {
			var pin hostservice.UpdatePin
			_ = json.NewDecoder(r.Body).Decode(&pin)
			mu.Lock()
			put = append(put, pin.ID)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(hostservice.Info{})
			return
		}
		_ = json.NewEncoder(w).Encode(hostservice.Status{Info: hostservice.Info{Version: hostservice.InfoVersion - 1, SourceFormat: "git-recipe-v2",
			Toolchains: fixtureToolchains(envA), UpdatePin: strings.Repeat("a", 64)}, Workers: []hostexec.Status{}, Attempts: []attempt.Status{}})
	}))
	pinned := strings.Repeat("b", 64)
	machine.update = &hostservice.UpdatePin{ID: pinned, Runtime: json.RawMessage(`{}`), ToolchainSet: json.RawMessage(`{}`)}
	status, err := machine.Status(t.Context())
	if err != nil || !strings.Contains(status.Unfit, "host API version") || !strings.Contains(status.Unfit, pinned) {
		t.Fatalf("%+v %v", status, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(put) != 1 || put[0] != pinned {
		t.Fatalf("the machine did not get the pin: %v", put)
	}
}

// A configuration with an update pin gives each machine the pin. The
// controller sends it with the client of the control API.
func TestConfigurationWithAnUpdatePinGivesEachMachineThePin(t *testing.T) {
	dir := t.TempDir()
	ci := filepath.Join(dir, "ci")
	if err := os.WriteFile(ci, []byte(strings.Repeat("k", 40)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(policy, []byte(`{"version":1,"projects":{"tauceti":{"package_dir":".","prepare":"locked","repository":"https://github.com/TauCetiProject/TauCeti",
		"cache":{"revision_maps":true,"platform_independent":true},"build":{"deadline_seconds":600,"remote_workers":2}}},
		"access":{"principals":{"ci":{"projects":["tauceti"],"priority":2}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	controller, host := servicetlstest.New(t, servicetls.ServiceController), servicetlstest.New(t, servicetls.ServiceHost)
	trust := filepath.Join(dir, "trust.json")
	servicetlstest.WriteTrust(t, trust, controller.Entry("controller", servicetls.RoleAdmin))
	file := File{PolicyFile: policy, Identity: controller.Files(), Trust: trust, Toolchains: buildcontext.ToolchainTable{pin: {CacheKey: envA, SHA256: strings.Repeat("d", 64)}}, ReserveBytes: 1,
		Machines:    []MachineFile{{Name: "m1", URL: "https://10.0.0.2:8090", Certificate: host.PEM}},
		Credentials: CredentialsFile{Principals: map[string]string{"ci": ci}},
		UpdatePin:   &hostservice.UpdatePin{ID: strings.Repeat("b", 64), Runtime: json.RawMessage(`{}`), ToolchainSet: json.RawMessage(`{}`)}}
	loaded, err := file.Load()
	if err != nil || loaded.Machines[0].(*HostMachine).update == nil || loaded.Machines[0].(*HostMachine).update.ID != file.UpdatePin.ID {
		t.Fatalf("%+v %v", loaded.Machines, err)
	}
}
