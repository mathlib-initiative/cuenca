package cacheservice

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

var environment = strings.Repeat("e", 64)

func describe(data []byte) cacheoutbox.Descriptor {
	sha := sha256.Sum256(data)
	sum := md5.Sum(data)
	return cacheoutbox.Descriptor{Bytes: int64(len(data)), SHA256: hex.EncodeToString(sha[:]), MD5Base64: base64.StdEncoding.EncodeToString(sum[:])}
}

func artifactOf(name string, data []byte) Artifact {
	d := describe(data)
	return Artifact{Name: name, Bytes: d.Bytes, SHA256: d.SHA256, MD5Base64: d.MD5Base64}
}

// fakeHosts holds each host's outbox archives (by Lake hash) and the head's
// store (by artifact name), and counts calls.
type fakeHosts struct {
	mu         sync.Mutex
	store      *objectstore.Memory
	outboxes   map[string]map[string][]byte
	head       map[string][]byte
	upper      map[string][]byte
	hints      []cacheoutbox.Hint
	generation *string
	down       map[string]bool
	refuse     map[string]bool
	calls      map[string]int
	cleanups   []string
	// headHosts records the host of each call that only a head answers
	// (Describe, Hints, a store upload).
	headHosts []string
}

func newFakeHosts(store *objectstore.Memory) *fakeHosts {
	return &fakeHosts{store: store, outboxes: map[string]map[string][]byte{}, head: map[string][]byte{}, upper: map[string][]byte{},
		down: map[string]bool{}, refuse: map[string]bool{}, calls: map[string]int{}}
}

func (f *fakeHosts) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeHosts) Locate(_ context.Context, host, key string, items map[string]LocateItem) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["locate"]++
	if f.down[host] {
		return nil, fmt.Errorf("host %s unreachable", host)
	}
	out := map[string]bool{}
	for name, item := range items {
		data, ok := f.outboxes[host][name[:16]]
		out[name] = ok && describe(data).SHA256 == item.SHA256
	}
	return out, nil
}

func (f *fakeHosts) Upload(_ context.Context, host, key string, store bool, grants map[string]cacheoutbox.Grant) (map[string]cacheoutbox.Acknowledgment, error) {
	f.mu.Lock()
	f.calls["upload"]++
	if store {
		f.calls["store-upload"]++
		f.headHosts = append(f.headHosts, host)
	}
	down := f.down[host]
	var sources map[string][]byte
	if store {
		sources = f.head
	} else {
		sources = f.outboxes[host]
	}
	f.mu.Unlock()
	if down {
		return nil, fmt.Errorf("host %s unreachable", host)
	}
	out := map[string]cacheoutbox.Acknowledgment{}
	for name, g := range grants {
		key := name
		if !store {
			key = name[:16]
		}
		data, ok := sources[key]
		if !ok {
			return nil, fmt.Errorf("no file %s", name)
		}
		status, err := f.store.Upload(g.URL, data)
		if err != nil {
			return nil, err
		}
		out[name] = cacheoutbox.Acknowledgment{TicketID: g.TicketID, Status: "needs-verification", HTTPStatus: status}
	}
	return out, nil
}

func (f *fakeHosts) Describe(_ context.Context, host, key string, attempt string, names []string) (map[string]*cacheoutbox.Descriptor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["describe"]++
	f.headHosts = append(f.headHosts, host)
	if f.down[host] {
		return nil, fmt.Errorf("host %s unreachable", host)
	}
	f.calls["described"] += len(names)
	out := map[string]*cacheoutbox.Descriptor{}
	for _, name := range names {
		data, ok := f.head[name]
		if !ok && attempt != "" {
			data, ok = f.upper[name]
		}
		if ok {
			d := describe(data)
			out[name] = &d
		} else {
			out[name] = nil
		}
	}
	return out, nil
}

func (f *fakeHosts) Hints(_ context.Context, host, key string, _ string, offset int64) (cacheoutbox.HintAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["hints"]++
	f.headHosts = append(f.headHosts, host)
	answer := cacheoutbox.HintAnswer{CatalogGeneration: f.generation, Offset: offset, Size: int64(len(f.hints)), Hints: []cacheoutbox.Hint{}}
	for i := offset; i < int64(len(f.hints)); i++ {
		answer.Hints = append(answer.Hints, f.hints[i])
		answer.Offset = f.hints[i].Next
	}
	return answer, nil
}

func (f *fakeHosts) Cleanup(_ context.Context, host, key, build string, item CleanupItem) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls["cleanup"]++
	f.cleanups = append(f.cleanups, host)
	if f.down[host] {
		return nil, fmt.Errorf("%w: %s", ErrBusy, host)
	}
	if f.refuse[build] {
		// A per-build refusal: the host answers, but not for this build.
		return nil, fmt.Errorf("host %s refused cleanup with HTTP 502", host)
	}
	return json.Marshal(map[string]any{"version": 1, "cache_key": environment, "attempt_id": build,
		"authority_sha256": item.AuthoritySHA256, "ack_sha256": item.AckSHA256, "instance_id": item.InstanceID,
		"complete": true, "deleted_files": 1, "unlinked_bytes": 1, "remaining_receipts": 0, "available_bytes": 1})
}

// fakeController serves finalizations and evidence and records acks.
type fakeController struct {
	mu       sync.Mutex
	jobs     []controller.CacheFinalization
	evidence map[string][]byte
	acks     []controller.CacheAck
	onAck    func(controller.CacheAck)
	records  map[string]controller.Record
	uploads  []controller.CacheUpload
	// buildRecords are listed until acked with their digest.
	buildRecords []controller.BuildRecordUpload
	recordAcks   []string
	// status is the last status report.
	status *Status
}

func (f *fakeController) ReportStatus(_ context.Context, status Status) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = &status
	return nil
}

func (f *fakeController) Finalizations(context.Context, uint64) (controller.CachePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return controller.CachePage{Jobs: append([]controller.CacheFinalization{}, f.jobs...)}, nil
}

func (f *fakeController) Evidence(_ context.Context, request, kind string, _ int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.evidence[request+"/"+kind]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (f *fakeController) Ack(_ context.Context, request string, ack controller.CacheAck) error {
	if f.onAck != nil {
		f.onAck(ack)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, ack)
	if ack.Status == "published" {
		for i := range f.jobs {
			if f.jobs[i].RequestID == request {
				f.jobs = append(f.jobs[:i], f.jobs[i+1:]...)
				break
			}
		}
	}
	return nil
}

func (f *fakeController) Record(_ context.Context, request string) (controller.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.records[request]
	if !ok {
		return controller.Record{}, ErrRequestGone
	}
	return r, nil
}

func (f *fakeController) Uploads(context.Context) ([]controller.CacheUpload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.uploads, nil
}

func (f *fakeController) BuildRecordUploads(context.Context) ([]controller.BuildRecordUpload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]controller.BuildRecordUpload{}, f.buildRecords...), nil
}

func (f *fakeController) AckBuildRecord(_ context.Context, request, digest string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, r := range f.buildRecords {
		if r.RequestID == request && r.SHA256 == digest {
			f.buildRecords = append(f.buildRecords[:i], f.buildRecords[i+1:]...)
			f.recordAcks = append(f.recordAcks, request)
			return nil
		}
	}
	return fmt.Errorf("no such build record version")
}

// fixture is one service with a project "rh" on a temporary catalog.
type fixture struct {
	t          *testing.T
	project    string
	dir        string
	service    *Service
	stores     map[string]objectstore.Store
	store      *objectstore.Memory
	hosts      *fakeHosts
	controller *fakeController
	config     Config
}

func mapOf(t *testing.T, rows ...string) lakemap.Map {
	t.Helper()
	var data strings.Builder
	data.WriteString(`"` + lakemap.Schema + `"` + "\n")
	for _, row := range rows {
		data.WriteString(row + "\n")
	}
	m, err := lakemap.Parse([]byte(data.String()))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newFixture(t *testing.T, project Project, baseline lakemap.Map) *fixture {
	t.Helper()
	dir := t.TempDir()
	if project.Store == "" {
		project.Store = "private"
	}
	host := servicetlstest.New(t, servicetls.ServiceHost).PEM
	config := Config{Version: 2, Listen: "10.79.0.10:8096", AllowCIDR: "10.79.0.0/24",
		Stores: map[string]StoreConfig{
			"private": {Endpoint: "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com", Bucket: "cache-bucket", CredentialsFile: "/config/credentials.json"},
			"public":  {Endpoint: "https://objects.example.org", Bucket: "public-cache", CredentialsFile: "/config/credentials.json", Public: true},
		},
		BuildRecordsStore: "private", State: filepath.Join(dir, "state"), Profiles: filepath.Join(dir, "profiles"),
		Identity:     servicetls.IdentityFiles{Key: "/config/identity/key.pem", Certificate: "/config/identity/cert.pem"},
		ExportListen: "127.0.0.1:8101", ExportTrust: "/config/export-trust.json",
		Controller: Endpoint{URL: "https://127.0.0.1:8095", Certificate: servicetlstest.New(t, servicetls.ServiceController).PEM},
		Toolchains: buildcontext.ToolchainTable{"leanprover/lean4:v4.37.0-rc1": {CacheKey: environment, SHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"}}, Platform: "x86_64-unknown-linux-gnu",
		Heads: []string{"head"},
		Hosts: map[string]Host{
			"head": {URL: "https://10.79.0.10:8090", Certificate: host, InstanceID: "11111111-1111-1111-1111-111111111111"},
			"w1":   {URL: "https://10.79.0.11:8090", Certificate: host, InstanceID: "22222222-2222-2222-2222-222222222222"},
			"w2":   {URL: "https://10.79.0.12:8090", Certificate: host, InstanceID: "33333333-3333-3333-3333-333333333333"},
		},
		Projects: map[string]Project{"rh": project}}
	stores := map[string]objectstore.Store{}
	for name, destination := range config.Stores {
		memory := objectstore.NewMemory(destination.Endpoint, destination.Bucket)
		memory.Public = destination.Public
		stores[name] = memory
	}
	store := stores[project.Store].(*objectstore.Memory)
	hosts := newFakeHosts(store)
	ctrl := &fakeController{evidence: map[string][]byte{}, records: map[string]controller.Record{}}
	f := &fixture{t: t, project: "rh", dir: dir, stores: stores, store: store, hosts: hosts, controller: ctrl, config: config}
	f.installProfile(baseline)
	service, err := New(config, stores, ctrl, hosts, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	f.service = service
	return f
}

func (f *fixture) projectDir() string {
	return filepath.Join(f.config.Profiles, environment, f.project)
}

func (f *fixture) profile(private ...string) buildcontext.CacheProfile {
	p := buildcontext.CacheProfile{CacheKey: environment, Directory: "/state/native-lake-cache/" + environment,
		Config: filepath.Join(f.projectDir(), "config.toml"), ConfigSHA256: strings.Repeat("c", 64), Service: "private",
		Scope:    f.config.Projects[f.project].Scope,
		Mappings: []buildcontext.CacheMapping{{Path: filepath.Join(f.projectDir(), strings.Repeat("b", 64)+".jsonl"), SHA256: strings.Repeat("b", 64), Service: "public", Scope: "upstream"}}}
	for _, sha := range private {
		p.Mappings = append(p.Mappings, buildcontext.CacheMapping{Path: filepath.Join(f.projectDir(), sha+".jsonl"), SHA256: sha})
	}
	return p
}

func (f *fixture) installProfile(baseline lakemap.Map) {
	f.t.Helper()
	if err := os.MkdirAll(f.projectDir(), 0o755); err != nil {
		f.t.Fatal(err)
	}
	data := baseline.Encode()
	sha := digest(data)
	if err := os.WriteFile(filepath.Join(f.projectDir(), sha+".jsonl"), data, 0o644); err != nil {
		f.t.Fatal(err)
	}
	raw, _ := json.Marshal(f.profile(sha))
	if err := os.WriteFile(filepath.Join(f.projectDir(), "profile.json"), raw, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) installedProfile() buildcontext.CacheProfile {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.projectDir(), "profile.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var p buildcontext.CacheProfile
	if err := json.Unmarshal(data, &p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// job queues one finalization of attempt <request>-a1 whose build imported
// the currently installed private map and produced outputs.
func (f *fixture) job(request string, outputs lakemap.Map, clean bool, commit string) controller.CacheFinalization {
	f.t.Helper()
	installed := f.installedProfile()
	evidence := installed
	evidence.IsolateMappings = true
	evidence.Config = "/tmp/build/config.toml"
	if clean {
		evidence.Mappings = nil
	}
	profileBytes, _ := json.Marshal(evidence)
	outputBytes := outputs.Encode()
	attempt := request + "-a1"
	code := 0
	result, _ := json.Marshal(map[string]any{"attempt_id": attempt, "state": "succeeded", "build_exit_code": code,
		"head_retained": true, "cleanup": true, "toolchain_sha256": "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "handles": []string{strings.Repeat("a", 64)}})
	job := controller.CacheFinalization{RequestID: request, Project: f.project, Toolchain: "leanprover/lean4:v4.37.0-rc1", CleanProject: clean,
		Commit: commit, Attempt: attempt, Machine: "head", Workers: []string{"w1"}, SourceSHA256: strings.Repeat("5", 64),
		CacheKey: environment, OutputsSHA256: digest(outputBytes), ProfileSHA256: digest(profileBytes), State: "pending", Result: result, ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	f.controller.mu.Lock()
	f.controller.jobs = append(f.controller.jobs, job)
	f.controller.evidence[request+"/profile"] = profileBytes
	f.controller.evidence[request+"/outputs"] = outputBytes
	f.controller.records[request] = controller.Record{Request: controller.Request{RequestID: request, Project: f.project}}
	f.controller.mu.Unlock()
	return job
}

func (f *fixture) once() {
	f.t.Helper()
	f.service.releaseAt = time.Now().Add(time.Hour)
	f.service.Once(context.Background())
}

func (f *fixture) acks(status string) []controller.CacheAck {
	f.controller.mu.Lock()
	defer f.controller.mu.Unlock()
	var out []controller.CacheAck
	for _, a := range f.controller.acks {
		if a.Status == status {
			out = append(out, a)
		}
	}
	return out
}
