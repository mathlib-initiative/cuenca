package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// agentToken is the static token of the principal agent in contractAPI.
var agentToken = strings.Repeat("a", 32)

// contract calls the public handler in the test's goroutine.
type contract struct {
	t       *testing.T
	handler http.Handler
}

// contractAPI serves the public API of h. The bearer token "login-N" is the
// GitHub login of user N, with the projects tauceti and flt, through the
// test seam; agentToken is a static token of tauceti.
func contractAPI(t *testing.T, h *harness) contract {
	t.Helper()
	auth, err := identity.NewAuthenticator(testPolicy(t), identity.Credentials{Tokens: map[string]string{"agent": agentToken}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	api := &PublicAPI{Controller: h.c, Auth: auth}
	api.authenticate = func(ctx context.Context, authorization string) (identity.Caller, error) {
		if user, ok := strings.CutPrefix(authorization, "Bearer login-"); ok {
			return identity.Caller{Kind: identity.KindGitHubSession, Scope: identity.ScopeCLI, Principal: "agent", Owner: identity.OwnerPrefix + user,
				Projects: []string{"flt", "tauceti"}, User: &identity.GitHubUser{ID: user, Login: "user" + user}}, nil
		}
		return auth.Authenticate(ctx, authorization)
	}
	handler, err := api.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return contract{t, handler}
}

// call sends a JSON body (or none) and decodes the JSON reply.
func (c contract) call(token, method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	var encoded []byte
	if body != nil {
		encoded, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	return c.send(token, request)
}

func (c contract) send(token string, request *http.Request) (int, map[string]any) {
	c.t.Helper()
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	c.handler.ServeHTTP(recorder, request)
	reply := map[string]any{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
		c.t.Fatalf("%s %s: %d %q is not a JSON object", request.Method, request.URL, recorder.Code, recorder.Body)
	}
	return recorder.Code, reply
}

// patch sends a multipart patch submission.
func (c contract) patch(token string, r Request, object []byte) (int, map[string]any) {
	c.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormField("request")
	_ = json.NewEncoder(part).Encode(r)
	part, _ = form.CreateFormFile("patch", "patch.tar.zst")
	_, _ = part.Write(object)
	_ = form.Close()
	request := httptest.NewRequest("POST", "/v1/repo-builds", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	return c.send(token, request)
}

// refused checks a refusal: the status, the code word and the text.
func (c contract) refused(status int, code, text string, got int, reply map[string]any) {
	c.t.Helper()
	if got != status || reply["code"] != code || reply["error"] != text {
		c.t.Fatalf("want %d %s %q, got %d %v", status, code, text, got, reply)
	}
}

// result is the "result" object of a status reply.
func (c contract) result(token, id string) map[string]any {
	c.t.Helper()
	code, reply := c.call(token, "GET", "/v1/repo-builds/"+id, nil)
	result, ok := reply["result"].(map[string]any)
	if code != 200 || !ok {
		c.t.Fatalf("status of %s: %d %v", id, code, reply)
	}
	return result
}

// session is the session reply of GET /v1/sessions/{id}.
func (c contract) session(token, id string) map[string]any {
	c.t.Helper()
	code, reply := c.call(token, "GET", "/v1/sessions/"+id, nil)
	if code != 200 {
		c.t.Fatalf("session %s: %d %v", id, code, reply)
	}
	return reply
}

// sameTime reports whether a JSON value is the RFC 3339 text of t.
func sameTime(v any, t time.Time) bool {
	text, ok := v.(string)
	parsed, err := time.Parse(time.RFC3339, text)
	return ok && err == nil && parsed.Equal(t)
}

// sessionBuild is a JSON request of a session build without a patch.
func sessionBuild(h *harness, name, session string, supersede bool) Request {
	r := h.request(name)
	r.Session, r.Supersede = session, supersede
	return r
}

// endWith ends an attempt on the fake machine with a result that names the
// start of its head workspace.
func endWith(f *fake, attempt, state, failure, template, start string) {
	raw, _ := json.Marshal(buildrun.Result{ToolchainSHA256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", AttemptID: attempt, State: state, Failure: failure, Cleanup: true, RemoteJobs: 41,
		Template: template, TemplateStart: start})
	f.set(func(f *fake) { f.results[attempt] = raw })
}

// Each refusal of the public API has its status, its code word and a text
// with only the caller's own values (go/docs/REQUEST-API.md).
func TestPublicRefusals(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, policyConfig(t, testPolicy(t)), m1)
	c := contractAPI(t, h)
	user, other := "login-1", "login-2"

	code, reply := c.call("", "GET", "/v1/repo-builds/r1", nil)
	c.refused(401, "unauthorized", "unauthorized", code, reply)
	code, reply = c.call(agentToken, "GET", "/v1/nosuch", nil)
	c.refused(404, "not_found", "not found", code, reply)
	// Only the project's policy can select a frontend.
	override := struct {
		Request
		Frontend string `json:"frontend"`
	}{h.request("r1"), "default"}
	if code, _ := c.call(agentToken, "POST", "/v1/repo-builds", override); code != 400 {
		t.Fatalf("frontend override: HTTP %d", code)
	}
	short := h.request("r1")
	short.Commit = "abc"
	code, reply = c.call(agentToken, "POST", "/v1/repo-builds", short)
	c.refused(400, "invalid_request", "commit must be a full lowercase Git commit SHA", code, reply)
	unknown := h.request("r1")
	unknown.Project = "nope"
	code, reply = c.call(agentToken, "POST", "/v1/repo-builds", unknown)
	c.refused(400, "invalid_request", "unknown project nope", code, reply)
	flt := h.request("r1")
	flt.Project = "flt"
	code, reply = c.call(agentToken, "POST", "/v1/repo-builds", flt)
	c.refused(403, "forbidden", "project or commit is not allowed", code, reply)

	// A token gets login_required for a patch build and for a build session.
	object := patchObject(t, commitA)
	sum := sha256.Sum256(object)
	patched := h.request("p1")
	patched.Patch = hex.EncodeToString(sum[:])
	const login = "a patch build and a build session need a GitHub login or a token with the patches permission"
	code, reply = c.patch(agentToken, patched, object)
	c.refused(403, "login_required", login, code, reply)
	code, reply = c.call(agentToken, "POST", "/v1/sessions", map[string]string{"session_id": "s1", "project": "tauceti"})
	c.refused(403, "login_required", login, code, reply)
	code, reply = c.call(agentToken, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "s1", false))
	c.refused(403, "login_required", login, code, reply)
	wrong := patched
	wrong.Commit = strings.Repeat("1", 40)
	code, reply = c.patch(user, wrong, object)
	c.refused(400, "invalid_patch", "invalid patch: the patch's base is not the request's commit", code, reply)

	// Opening sessions.
	open := func(token, id, project string) (int, map[string]any) {
		return c.call(token, "POST", "/v1/sessions", map[string]string{"session_id": id, "project": project})
	}
	if code, reply := open(user, "s1", "tauceti"); code != 201 || reply["state"] != SessionOpen {
		t.Fatalf("open: %d %v", code, reply)
	}
	if code, _ := open(user, "s1", "tauceti"); code != 200 {
		t.Fatalf("open again: %d", code)
	}
	code, reply = open(user, "s2", "tauceti")
	c.refused(409, "session_limit", "you already have an open session of project tauceti: s1", code, reply)
	if reply["session_id"] != "s1" {
		t.Fatalf("session_limit names no session: %v", reply)
	}
	code, reply = open(other, "s1", "tauceti")
	c.refused(409, "session_name_in_use", "the session name s1 is not available; choose a new name", code, reply)
	code, reply = open(user, "s1", "flt")
	c.refused(400, "session_project", "session s1 is a session of project tauceti", code, reply)

	// Submissions to sessions. A session build needs no patch.
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "nosuch", false))
	c.refused(404, "session_unknown", "no session nosuch for this caller", code, reply)
	code, reply = c.call(other, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "s1", false))
	c.refused(404, "session_unknown", "no session s1 for this caller", code, reply)
	fltBuild := sessionBuild(h, "b1", "s1", false)
	fltBuild.Project = "flt"
	code, reply = c.call(user, "POST", "/v1/repo-builds", fltBuild)
	c.refused(400, "session_project", "session s1 is a session of project tauceti", code, reply)
	if code, reply := c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "s1", false)); code != 201 {
		t.Fatalf("a session build without a patch: %d %v", code, reply)
	}
	if code, reply := c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "s1", false)); code != 200 {
		t.Fatalf("the same session build again: %d %v", code, reply)
	}
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b2", "s1", false))
	c.refused(409, "session_busy", "session s1 has a build that has not ended (b1); submit with supersede to cancel it", code, reply)
	toolchains := h.c.config.Toolchains
	toolchains["leanprover/lean4:v4.35.0"] = toolchains[pin]
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b2", "s1", true))
	if code != 201 {
		t.Fatalf("session continues after toolchain change: %d %v", code, reply)
	}
	delete(toolchains, "leanprover/lean4:v4.35.0")

	// Requests of another caller and unknown names.
	code, reply = c.call(user, "GET", "/v1/repo-builds/nosuch", nil)
	c.refused(404, "not_found", "no request nosuch for this caller", code, reply)
	code, reply = c.call(other, "GET", "/v1/repo-builds/b1", nil)
	c.refused(404, "not_found", "no request b1 for this caller", code, reply)
	code, reply = c.call(other, "POST", "/v1/repo-builds", h.request("b1"))
	c.refused(409, "name_in_use", "request ID has different content or owner", code, reply)

	// An ended session: closed by its owner, then idle. While it closes,
	// a build of it and a new session of its project wait for the close.
	if code, reply := c.call(user, "DELETE", "/v1/sessions/s1", nil); code != 200 || reply["reason"] != "closed" {
		t.Fatalf("close: %d %v", code, reply)
	}
	if v := c.session(user, "s1"); v["state"] != SessionClosing {
		t.Fatalf("a session that closes: %v", v)
	}
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b3", "s1", false))
	c.refused(410, "session_closing", "session s1 is closing; open a new session in a few seconds", code, reply)
	if reply["session_id"] != "s1" {
		t.Fatalf("session_closing names no session: %v", reply)
	}
	code, reply = open(user, "s1", "tauceti")
	c.refused(410, "session_ended", "session s1 has ended (closed)", code, reply)
	recorder := httptest.NewRecorder()
	opening, _ := json.Marshal(map[string]any{"session_id": "s3", "project": "tauceti"})
	request := httptest.NewRequest("POST", "/v1/sessions", bytes.NewReader(opening))
	request.Header.Set("Authorization", "Bearer "+user)
	c.handler.ServeHTTP(recorder, request)
	if recorder.Code != 409 || recorder.Header().Get("Retry-After") != "5" ||
		!strings.Contains(recorder.Body.String(), `"code":"session_closing"`) ||
		!strings.Contains(recorder.Body.String(), `"error":"session s1 is closing; try again in a few seconds"`) {
		t.Fatalf("a new session while s1 closes: %d %v %s", recorder.Code, recorder.Header(), recorder.Body)
	}
	for i := 0; i < 6 && c.session(user, "s1")["state"] != SessionClosed; i++ {
		h.step()
	}
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b3", "s1", false))
	c.refused(410, "session_ended", "session s1 has ended (closed)", code, reply)
	if reply["session_id"] != "s1" {
		t.Fatalf("session_ended names no session: %v", reply)
	}
	if v := c.session(user, "s1"); v["state"] != SessionClosed || v["reason"] != "closed" {
		t.Fatalf("a closed session: %v", v)
	}
	if r := c.result(user, "b1"); r["state"] != StateCancelled || r["reason"] != CancelSessionClosed {
		t.Fatalf("the build of a closed session: %v", r)
	}
	if code, _ := open(user, "s3", "tauceti"); code != 201 {
		t.Fatalf("open s3: %d", code)
	}
	h.now = h.now.Add(SessionIdle + time.Minute)
	h.step()
	code, reply = c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b4", "s3", false))
	c.refused(410, "session_ended", "session s3 has ended (idle)", code, reply)
}

// The result object: each documented key is present, and its values follow
// the record from the queue to a settled cache.
func TestPublicResult(t *testing.T) {
	cfg := policyConfig(t, testPolicy(t))
	p := cfg.Projects["tauceti"]
	p.NativeCache = true
	cfg.Projects["tauceti"] = p
	cfg.MaxUnpublishedAttempts, cfg.CachePublicationWaitSeconds, cfg.MaxAttempts = 1, 1, 1
	head := machine("head", envA)
	h := start(t, cfg, head)
	c := contractAPI(t, h)
	keys := []string{"accepted_artifacts", "attempts", "blocked_reason", "build_seconds", "cache", "code", "commit", "ended", "error", "failure", "patch", "project",
		"queued_seconds", "reason", "remote_jobs", "request_id", "retryable", "session", "settled", "start", "start_miss", "state",
		"submitted", "toolchain", "version", "workers"}
	for _, name := range []string{"one", "two"} {
		if code, reply := c.call(agentToken, "POST", "/v1/repo-builds", h.request(name)); code != 201 {
			t.Fatalf("submit %s: %d %v", name, code, reply)
		}
	}
	r := c.result(agentToken, "one")
	got := []string{}
	for key := range r {
		got = append(got, key)
	}
	slices.Sort(got)
	if !slices.Equal(got, keys) {
		t.Fatalf("result keys %v", got)
	}
	if r["version"] != 1.0 || r["request_id"] != "one" || r["project"] != "tauceti" || r["commit"] != commitA || r["patch"] != false ||
		r["state"] != StateQueued || r["attempts"] != 0.0 || r["settled"] != false || !sameTime(r["submitted"], h.now) {
		t.Fatalf("a queued request: %v", r)
	}
	for _, key := range []string{"session", "failure", "reason", "code", "toolchain", "error", "blocked_reason", "start", "start_miss", "workers", "remote_jobs", "ended",
		"queued_seconds", "build_seconds", "cache", "accepted_artifacts"} {
		if r[key] != nil {
			t.Fatalf("a queued request has %s: %v", key, r)
		}
	}

	h.now = h.now.Add(7 * time.Second)
	h.step()
	r = c.result(agentToken, "one")
	if r["state"] != StateRunning || r["attempts"] != 1.0 || r["workers"] != 0.0 || r["queued_seconds"] != 7.0 || r["build_seconds"] != nil || r["start"] != nil {
		t.Fatalf("a running request: %v", r)
	}
	if r := c.result(agentToken, "two"); r["state"] != StateQueued || r["blocked_reason"] != BlockedCacheBackpressure {
		t.Fatalf("a blocked request: %v", r)
	}

	// The build succeeds; the cache publication is pending, then published.
	h.now = h.now.Add(time.Minute)
	nativeEnd(head, "one-a1", true)
	h.step()
	h.now = h.now.Add(time.Second)
	h.step()
	r = c.result(agentToken, "one")
	record := h.get("one")
	a := record.Attempts[0]
	if r["state"] != StateSucceeded || r["cache"] != "pending" || r["settled"] != false || r["start"] != "cold" || r["remote_jobs"] != 0.0 ||
		r["build_seconds"] != a.Ended.Sub(a.Started).Seconds() || !sameTime(r["ended"], record.Ended) || r["accepted_artifacts"] != nil {
		t.Fatalf("a succeeded build with a pending cache: %v", r)
	}
	// A published map without artifacts shows 0, not null.
	ack, none := acknowledgment(record.Cache, "published"), 0
	ack.AcceptedArtifacts = &none
	if _, err := h.c.AckCache(publisher(h), "one", ack); err != nil {
		t.Fatal(err)
	}
	if r := c.result(agentToken, "one"); r["cache"] != "published" || r["settled"] != true || r["accepted_artifacts"] != 0.0 {
		t.Fatalf("a published cache: %v", r)
	}

	// Failures: the build, the infrastructure, the source. Each ends
	// settled, with or without retryable. The start follows the result.
	cfg = config()
	cfg.MaxAttempts = 1
	head = machine("head", envA)
	h = start(t, cfg, head)
	c = contractAPI(t, h)
	run := func(name string, end func(attempt string)) map[string]any {
		t.Helper()
		if code, reply := c.call(agentToken, "POST", "/v1/repo-builds", h.request(name)); code != 201 {
			t.Fatalf("submit %s: %d %v", name, code, reply)
		}
		for i := 0; i < 6 && h.get(name).Current() == nil && !h.get(name).Terminal(); i++ {
			h.step()
		}
		if end != nil {
			end(name + "-a1")
		}
		for i := 0; i < 6 && !h.get(name).Terminal(); i++ {
			h.step()
		}
		return c.result(agentToken, name)
	}
	r = run("build", func(a string) { endWith(head, a, StateFailed, buildrun.FailureBuild, "t1", "live") })
	if r["state"] != StateFailed || r["failure"] != "build" || r["reason"] != nil || r["retryable"] != false || r["settled"] != true ||
		r["start"] != "live" || r["remote_jobs"] != 41.0 || r["error"] != "Lake reported errors in the sources; the build log has them" {
		t.Fatalf("a failed build: %v", r)
	}
	r = run("lost", func(a string) { head.end(a, StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonLost) })
	// The machine's text stays in the record; the result has a fixed text.
	if r["state"] != StateFailed || r["failure"] != "infrastructure" || r["reason"] != "lost" || r["retryable"] != true ||
		r["error"] != "the build lost a machine that it used" || h.get("lost").Error != "build error" || r["settled"] != true {
		t.Fatalf("an infrastructure failure: %v", r)
	}
	r = run("snap", func(a string) { endWith(head, a, StateSucceeded, "", "t2", "snapshot") })
	if r["state"] != StateSucceeded || r["start"] != "snapshot" || r["settled"] != true {
		t.Fatalf("a build from a snapshot: %v", r)
	}
	head.set(func(f *fake) {
		f.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonSource, Message: "not a pinned\ncommit"}
	})
	r = run("source", nil)
	if r["state"] != StateFailed || r["failure"] != FailurePreparation || r["reason"] != "source" || r["retryable"] != false || r["attempts"] != 0.0 || r["settled"] != true ||
		r["error"] != "not a pinned commit" {
		t.Fatalf("a commit that is not a pinned source: %v", r)
	}
}

// The session reply counts the builds and gives the idle limit only while no
// build of the session runs. The list shows only the caller's sessions and
// does not move the idle limit. A superseded build ends as cancelled with
// the reason superseded.
func TestPublicSessions(t *testing.T) {
	m1 := machine("m1", envA)
	h := start(t, policyConfig(t, testPolicy(t)), m1)
	c := contractAPI(t, h)
	user, other := "login-1", "login-2"
	opened := h.now.UTC()
	for _, open := range [][2]string{{user, "s1"}, {other, "s9"}} {
		if code, reply := c.call(open[0], "POST", "/v1/sessions", map[string]string{"session_id": open[1], "project": "tauceti"}); code != 201 {
			t.Fatalf("open %s: %d %v", open[1], code, reply)
		}
	}
	idle := func(v map[string]any) any { return v["idle_expires_at"] }
	if v := c.session(user, "s1"); v["builds"] != 0.0 || v["request"] != nil || !sameTime(idle(v), opened.Add(SessionIdle)) {
		t.Fatalf("a new session: %v", v)
	}

	if code, reply := c.call(user, "POST", "/v1/repo-builds", sessionBuild(h, "b1", "s1", false)); code != 201 {
		t.Fatalf("submit: %d %v", code, reply)
	}
	h.step()
	if v := c.session(user, "s1"); v["builds"] != 1.0 || v["request"] != "b1" || v["request_state"] != StateRunning || idle(v) != nil {
		t.Fatalf("a session with a running build: %v", v)
	}
	h.now = h.now.Add(5 * time.Minute)
	ended := h.now.UTC()
	m1.end("b1-a1", StateFailed, buildrun.FailureBuild, "")
	h.step()

	// The list: only the caller's sessions, and no call.
	list := func(token string) []any {
		t.Helper()
		code, reply := c.call(token, "GET", "/v1/sessions", nil)
		sessions, ok := reply["sessions"].([]any)
		if code != 200 || !ok {
			t.Fatalf("list: %d %v", code, reply)
		}
		return sessions
	}
	h.now = h.now.Add(time.Minute)
	sessions := list(user)
	if len(sessions) != 1 {
		t.Fatalf("the list of user 1: %v", sessions)
	}
	v := sessions[0].(map[string]any)
	if v["session_id"] != "s1" || v["request_state"] != StateFailed || !sameTime(idle(v), ended.Add(SessionIdle)) || !sameTime(v["used"], opened) {
		t.Fatalf("the listed session: %v", v)
	}
	if sessions := list(other); len(sessions) != 1 || sessions[0].(map[string]any)["session_id"] != "s9" {
		t.Fatalf("the list of user 2: %v", sessions)
	}
	if sessions := list(agentToken); len(sessions) != 0 {
		t.Fatalf("the list of a token: %v", sessions)
	}
	if stored, err := h.store.LoadSession("s1"); err != nil || !stored.Used.Equal(opened) {
		t.Fatalf("the list moved the idle limit: %+v %v", stored, err)
	}
	// A status is a call: the idle limit moves.
	if v := c.session(user, "s1"); !sameTime(idle(v), h.now.Add(SessionIdle)) {
		t.Fatalf("the session after a status: %v", v)
	}

	// b3 supersedes b2.
	for _, b := range []Request{sessionBuild(h, "b2", "s1", false), sessionBuild(h, "b3", "s1", true)} {
		if code, reply := c.call(user, "POST", "/v1/repo-builds", b); code != 201 {
			t.Fatalf("submit %s: %d %v", b.RequestID, code, reply)
		}
		h.step()
	}
	for i := 0; i < 6 && c.result(user, "b2")["state"] != StateCancelled; i++ {
		h.step()
	}
	if r := c.result(user, "b2"); r["state"] != StateCancelled || r["reason"] != CancelSuperseded || r["session"] != "s1" || r["settled"] != true {
		t.Fatalf("a superseded build: %v", r)
	}
	if v := c.session(user, "s1"); v["builds"] != 3.0 || v["request"] != "b3" {
		t.Fatalf("the session after three builds: %v", v)
	}
	// The owner's cancellation has no reason.
	if code, reply := c.call(user, "POST", "/v1/repo-builds/b3/cancel", nil); code != 200 {
		t.Fatalf("cancel: %d %v", code, reply)
	}
	for i := 0; i < 6 && c.result(user, "b3")["state"] != StateCancelled; i++ {
		h.step()
	}
	if r := c.result(user, "b3"); r["state"] != StateCancelled || r["reason"] != nil {
		t.Fatalf("a build that its owner cancelled: %v", r)
	}
}
