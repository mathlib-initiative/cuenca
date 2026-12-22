package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// patchObject is a patch of commitA that adds one file.
func patchObject(t *testing.T, base string) []byte {
	t.Helper()
	content := "def patched := 1\n"
	sum := sha256.Sum256([]byte(content))
	p := prep.Patch{Version: prep.PatchVersion, Base: base, Deleted: []string{},
		Files: []prep.PatchFile{{Path: "TauCeti/Patched.lean", Mode: 0644, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}}}
	var object bytes.Buffer
	if err := prep.WritePatch(&object, p, func(prep.PatchFile) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(content)), nil
	}); err != nil {
		t.Fatal(err)
	}
	return object.Bytes()
}

// postPatch sends a multipart submission through the public handler's
// reader, as the caller.
func postPatch(t *testing.T, h *harness, caller identity.Caller, r Request, object []byte) (Record, error) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormField("request")
	_ = json.NewEncoder(part).Encode(r)
	part, _ = form.CreateFormFile("patch", "patch.tar.zst")
	_, _ = part.Write(object)
	_ = form.Close()
	req := httptest.NewRequest("POST", "/v1/repo-builds", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	api := &PublicAPI{Controller: h.c}
	record, _, err := api.submitPatch(caller, httptest.NewRecorder(), req)
	return record, err
}

func TestSessionPatchPlacementAlongsideProjectPublisher(t *testing.T) {
	const second = "leanprover/lean4:v4.37.0-rc2"
	for _, tc := range []struct {
		name      string
		toolchain string
		patch     bool
		limit     int
		placed    bool
	}{
		{"session_patch_rc2", second, true, 1, true},
		{"session_patch_same_key", pin, true, 1, false},
		{"publisher_rc2", second, false, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := nativeConfig()
			cfg.MaxUnpublishedAttempts = tc.limit
			cfg.Toolchains[second] = buildcontext.ToolchainEntry{CacheKey: "rc2_amd64", SHA256: strings.Repeat("e", 64)}
			m := machine("head", envA)
			m.status.Toolchains = cfg.Toolchains
			m.status.MaxRunningAttempts = 2
			headSlots := 2
			m.status.HeadWorkerSlots = &headSlots
			h := start(t, cfg, m)
			h.submit(h.request("commit"))
			h.step()
			if a := h.get("commit").Current(); a == nil || !a.Publish || a.CacheKey != cfg.Toolchains[pin].CacheKey {
				t.Fatalf("rc1 publisher did not start: %+v", a)
			}
			m.set(func(f *fake) {
				f.prepareResult = &preparation.Result{State: preparation.Succeeded, Toolchain: tc.toolchain, ToolchainSHA256: cfg.Toolchains[tc.toolchain].SHA256, SourceSHA256: sourceA, SourceBytes: 100}
			})
			r := h.request("waiting")
			if tc.patch {
				user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"}}
				if _, _, err := h.c.OpenSession(user, "s1", "tauceti"); err != nil {
					t.Fatal(err)
				}
				r.Session = "s1"
				object := patchObject(t, commitA)
				sum := sha256.Sum256(object)
				r.Patch = hex.EncodeToString(sum[:])
				m.set(func(f *fake) { f.notHeld = map[string]bool{r.Patch: true} })
				if _, err := postPatch(t, h, user, r, object); err != nil {
					t.Fatal(err)
				}
			} else {
				h.submit(r)
			}
			h.step()
			waiting, err := h.store.Load("waiting")
			if err != nil {
				t.Fatal(err)
			}
			if waiting.Source == nil || waiting.Toolchain != tc.toolchain {
				t.Fatalf("waiting request was not prepared: %+v", waiting)
			}
			if tc.placed {
				if a := waiting.Current(); a == nil || a.Machine != "head" || a.Publish || a.CacheKey != cfg.Toolchains[second].CacheKey {
					t.Fatalf("rc2 session patch was not placed without publication: %+v", a)
				}
				if spec := m.specs["waiting-a1"]; spec.Publish || spec.Session != "s1" {
					t.Fatalf("session patch attempt spec: %+v", spec)
				}
			} else if len(waiting.Attempts) != 0 {
				t.Fatalf("blocked request consumed an attempt: %+v", waiting)
			}
			if a := h.get("commit").Current(); a == nil || !a.Publish {
				t.Fatal("publisher stopped while placing the waiting request")
			}
		})
	}
}

// A patch build of an onboarded user runs on the patched source of its
// commit and publishes nothing: its head is not kept, no finalization
// starts, and its outboxes are released.
func TestPatchBuildRunsPatchedSourceAndPublishesNothing(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.instances(map[string]string{"head": instance1})
	m.set(func(f *fake) { f.notHeld = map[string]bool{} })
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"},
		User: &identity.GitHubUser{ID: "1", Login: "someone"}}
	object := patchObject(t, commitA)
	sum := sha256.Sum256(object)
	r := h.request("patched")
	r.Patch = hex.EncodeToString(sum[:])
	m.set(func(f *fake) { f.notHeld[r.Patch] = true })

	var refusal *Refusal
	if _, err := postPatch(t, h, h.agent, r, object); !errors.As(err, &refusal) || refusal.Code != CodeLoginRequired {
		t.Fatalf("a static token built a patch: %v", err)
	}
	wrong := r
	wrong.Commit = strings.Repeat("1", 40)
	if _, err := postPatch(t, h, user, wrong, object); !errors.As(err, &refusal) || refusal.Code != CodeInvalidPatch {
		t.Fatalf("a patch of another base was taken: %v", err)
	}
	record, err := postPatch(t, h, user, r, object)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(record.Authority), `"patch":"`+r.Patch+`"`) {
		t.Fatalf("authority %s", record.Authority)
	}
	if again, err := postPatch(t, h, user, r, object); err != nil || again.Sequence != record.Sequence {
		t.Fatal("a repeated submission is not idempotent", err)
	}

	// The request belongs to the user; h.get reads as the static token.
	get := func() *Record {
		record, err := h.c.Get(user, "patched")
		if err != nil {
			t.Fatal(err)
		}
		return &record
	}
	if _, err := h.c.Get(h.agent, "patched"); err == nil {
		t.Fatal("another owner reads the patch build")
	}
	h.step()
	if !bytes.Equal(m.uploads[r.Patch], object) {
		t.Fatal("the host did not get the patch object before its preparation")
	}
	if got := get().SourceSHA256; got != sourceOf(commitA+r.Patch) {
		t.Fatalf("source %s", got)
	}
	h.step()
	spec := m.specs["patched-a1"]
	a := get().Current()
	if a == nil || !a.NativeCache || a.Publish || spec.Publish {
		t.Fatalf("attempt %+v spec %+v", a, spec)
	}
	if o := observeRecord(*get()).Attempts[0]; !o.NativeCache || o.Publish {
		t.Fatalf("observed attempt %+v", o)
	}
	nativeEnd(m, "patched-a1", true)
	h.step()
	done := get()
	if done.State != StateSucceeded || done.Cache != nil {
		t.Fatalf("record %+v", done)
	}
	// The step marks the outbox and may release it through the host at once.
	released := append(h.outboxMarks(), m.outboxCalls()...)
	if len(released) == 0 || released[0].Attempt != "patched-a1" {
		t.Fatalf("outbox not released: %+v", released)
	}
	if page, err := h.c.CacheFinalizations(publisher(h), 0); err != nil || len(page.Jobs) != 0 {
		t.Fatal(page, err)
	}
}

// The observer reads a patch build's repository, its patch flag and its
// patch as text, through the private API. Binary and large files carry no
// text, and a build without a patch has no patch view.
func TestObserverReadsThePatchOfAPatchBuild(t *testing.T) {
	cfg := policyConfig(t, testPolicy(t))
	if cfg.Projects["tauceti"].Repository != "https://github.com/TauCetiProject/TauCeti" {
		t.Fatalf("the policy repository is not in the project: %+v", cfg.Projects["tauceti"])
	}
	m := machine("head", envA)
	h := start(t, cfg, m)
	user := identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: "github:user:1", Projects: []string{"tauceti"},
		User: &identity.GitHubUser{ID: "1", Login: "someone"}}
	contents := map[string]string{
		"TauCeti/Basic.lean": "theorem t : 1 < 2 & true := by decide -- <b>\n",
		"TauCeti/Data.bin":   "\x00\x01binary",
		"TauCeti/Large.lean": strings.Repeat("x", MaxObservedPatchFileBytes+1),
	}
	p := prep.Patch{Version: prep.PatchVersion, Base: commitA, Deleted: []string{"TauCeti/Old.lean"}}
	for _, name := range []string{"TauCeti/Basic.lean", "TauCeti/Data.bin", "TauCeti/Large.lean"} {
		sum := sha256.Sum256([]byte(contents[name]))
		p.Files = append(p.Files, prep.PatchFile{Path: name, Mode: 0644, Size: int64(len(contents[name])), SHA256: hex.EncodeToString(sum[:])})
	}
	var object bytes.Buffer
	if err := prep.WritePatch(&object, p, func(f prep.PatchFile) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(contents[f.Path])), nil
	}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(object.Bytes())
	r := h.request("patched")
	r.Patch = hex.EncodeToString(sum[:])
	if _, err := postPatch(t, h, user, r, object.Bytes()); err != nil {
		t.Fatal(err)
	}
	h.submit(h.request("plain"))

	token := servicetls.RoleObserver
	call := servePrivate(t, h, &Principal{Name: "observer", Observer: true, Projects: []string{"tauceti"}}).call

	code, text, _ := call(token, "GET", "/v1/observation/requests?ids=patched,plain", nil)
	var batch ObservedRequests
	if err := json.Unmarshal([]byte(text), &batch); code != 200 || err != nil || len(batch.Requests) != 2 {
		t.Fatalf("%d %s", code, text)
	}
	for i, want := range []string{r.Patch, ""} {
		got := batch.Requests[i].Request
		if got.Repository != "https://github.com/TauCetiProject/TauCeti" || got.Patch != want {
			t.Fatalf("request %+v", got)
		}
	}

	code, text, _ = call(token, "GET", "/v1/observation/requests/patched/patch", nil)
	if code != 200 || !strings.Contains(text, "1 < 2 & true := by decide -- <b>") {
		t.Fatalf("patch view: %d %s", code, text)
	}
	var view ObservedPatch
	if err := strictDecode([]byte(text), &view); err != nil {
		t.Fatal(err)
	}
	if view.Version != ObservationVersion || view.Base != commitA || len(view.Files) != 3 || !slices.Equal(view.Deleted, []string{"TauCeti/Old.lean"}) {
		t.Fatalf("view %+v", view)
	}
	for i, want := range []string{"text", "binary", "large"} {
		f := view.Files[i]
		if f.Path != p.Files[i].Path || f.Mode != 0644 || f.Size != p.Files[i].Size || f.Content != want || (f.Text != nil) != (want == "text") {
			t.Fatalf("file %d: %+v", i, f)
		}
	}
	if *view.Files[0].Text != contents["TauCeti/Basic.lean"] || strings.Contains(text, r.Patch) || strings.Contains(text, p.Files[0].SHA256) {
		t.Fatalf("the view must carry the text and no digest: %s", text)
	}
	// No view for a build without a patch, an unknown request or a lost
	// patch object; other principals reach no observation route.
	if err := os.Remove(h.store.PatchPath("patched")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plain", "absent", "patched"} {
		if code, _, _ := call(token, "GET", "/v1/observation/requests/"+name+"/patch", nil); code != 404 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _, _ := call(servicetls.RoleCache, "GET", "/v1/observation/requests/patched/patch", nil); code != 403 {
		t.Errorf("publisher: %d", code)
	}
}

// The token of a principal with policy Patches (an agent) builds a patch in
// a build session, as a GitHub login does. It owns both, and the principal
// is the patch authority.
func TestPrincipalWithPatchesBuildsInASession(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	h.instances(map[string]string{"head": instance1})
	m.set(func(f *fake) { f.notHeld = map[string]bool{} })
	agent := h.agent
	agent.Patches = true
	if _, _, err := h.c.OpenSession(h.agent, "s1", "tauceti"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a token without Patches opened a session: %v", err)
	}
	if _, created, err := h.c.OpenSession(agent, "s1", "tauceti"); err != nil || !created {
		t.Fatalf("open: %t %v", created, err)
	}
	object := patchObject(t, commitA)
	sum := sha256.Sum256(object)
	r := h.request("agent-patch")
	r.Patch, r.Session = hex.EncodeToString(sum[:]), "s1"
	m.set(func(f *fake) { f.notHeld[r.Patch] = true })
	record, err := postPatch(t, h, agent, r, object)
	if err != nil {
		t.Fatal(err)
	}
	if a := string(record.Authority); !strings.Contains(a, `"principal":"agent"`) || !strings.Contains(a, `"principal_patch"`) {
		t.Fatalf("authority %s", a)
	}
	if record.Owner != "agent" || record.Request.Session != "s1" {
		t.Fatalf("owner %s, session %s", record.Owner, record.Request.Session)
	}
}
