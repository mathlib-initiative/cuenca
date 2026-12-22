package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/client"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

var clientBinary = flag.String("client-binary", "", "test a native cuenca-client executable against the public API")

// The release workflow exercises the packaged executable. Regular Go tests
// call the same entry point in process.
func runClient(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if *clientBinary == "" {
		return client.Main(ctx, args, stdout, stderr)
	}
	cmd := exec.CommandContext(ctx, *clientBinary, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode()
		}
		fmt.Fprintln(stderr, err)
		return -1
	}
	return 0
}

// clientEnv runs cuenca-client against the real public
// handler of a controller harness on a loopback HTTP server.
type clientEnv struct {
	t    *testing.T
	h    *harness
	head *fake
	url  string
	dir  string
	// agent is a token file of the static token of tauceti; login is a token
	// file that the test seam of contractAPI maps to a GitHub login.
	agent, login string
}

func newClientEnv(t *testing.T) *clientEnv {
	t.Helper()
	// No native cache: a build settles when it ends. One attempt.
	cfg := config()
	cfg.MaxAttempts = 1
	head := machine("head", envA)
	h := start(t, cfg, head)
	server := httptest.NewServer(contractAPI(t, h).handler)
	t.Cleanup(server.Close)
	// The client refuses a token path with a symbolic link (/var on macOS).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &clientEnv{t: t, h: h, head: head, url: server.URL, dir: dir}
	e.agent = e.tokenFile("agent", agentToken)
	// The seam maps "Bearer login-N" to user N; a token has 32 bytes or more.
	e.login = e.tokenFile("login", "login-"+strings.Repeat("1", 32))
	return e
}

func (e *clientEnv) tokenFile(name, token string) string {
	e.t.Helper()
	path := filepath.Join(e.dir, name+".token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return path
}

// args are the client's arguments with the origin, the token file and no
// retries.
func (e *clientEnv) args(token string, args ...string) []string {
	return append([]string{"--url", e.url, "--token-file", token, "--retry-seconds", "0"}, args...)
}

// run runs one client command and returns its exit code, stdout and stderr.
func (e *clientEnv) run(token string, args ...string) (int, string, string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := runClient(ctx, e.args(token, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// expect runs a command and checks its exit code.
func (e *clientEnv) expect(code int, token string, args ...string) (string, string) {
	e.t.Helper()
	got, stdout, stderr := e.run(token, args...)
	if got != code {
		e.t.Fatalf("cuenca-client %s: exit %d, want %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), got, code, stdout, stderr)
	}
	return stdout, stderr
}

// command is a client command line as the client prints it in a "next:"
// line for this origin.
func (e *clientEnv) command(args ...string) string {
	return "cuenca-client --url " + e.url + " " + strings.Join(args, " ")
}

// running steps the controller until the build has an attempt.
func (e *clientEnv) running(id string) {
	e.t.Helper()
	for i := 0; i < 6 && e.h.get(id).Current() == nil && !e.h.get(id).Terminal(); i++ {
		e.h.step()
	}
	if e.h.get(id).Current() == nil {
		e.t.Fatalf("%s has no attempt: %+v", id, e.h.get(id))
	}
}

// finish steps the controller until the build is terminal.
func (e *clientEnv) finish(id string) {
	e.t.Helper()
	for i := 0; i < 6 && !e.h.get(id).Terminal(); i++ {
		e.h.step()
	}
	if !e.h.get(id).Terminal() {
		e.t.Fatalf("%s did not end: %+v", id, e.h.get(id))
	}
}

// build submits a commit build through the client and lets the fake
// machine end its attempt with end.
func (e *clientEnv) build(id string, end func(attempt string)) {
	e.t.Helper()
	e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", id)
	e.running(id)
	end(id + "-a1")
	e.finish(id)
}

// lockedBuffer is a writer that a test reads while a command writes it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// clientGit runs Git in dir without the user's configuration.
func clientGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// decode decodes a JSON object that a command printed or wrote.
func decode(t *testing.T, what, text string) map[string]any {
	t.Helper()
	v := map[string]any{}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%s is not a JSON object: %v\n%s", what, err, text)
	}
	return v
}

func hasLine(text, line string) bool {
	return slices.Contains(strings.Split(text, "\n"), line)
}

// The client against the real public handler. Each case checks what a user of
// the client sees: the exit code, the stderr lines, stdout and the result file.
func TestClientAgainstPublicAPI(t *testing.T) {
	// The client must not read a stored login or the user's Git settings.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("CUENCA_URL", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	t.Run("submit without a request ID", func(t *testing.T) {
		e := newClientEnv(t)
		_, stderr := e.expect(0, e.agent, "submit", "tauceti", commitA)
		m := regexp.MustCompile(`^request_id=(build-\d{8}-\d{6}-[0-9a-f]{6})\n`).FindStringSubmatch(stderr)
		if m == nil {
			t.Fatalf("stderr does not start with request_id=: %q", stderr)
		}
		stdout, stderr := e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", m[1])
		if !strings.HasPrefix(stderr, "request_id="+m[1]+"\n") || decode(t, "the second submit", stdout)["result"].(map[string]any)["request_id"] != m[1] {
			t.Fatalf("the second submit: stdout %s, stderr %q", stdout, stderr)
		}
	})

	t.Run("wait gives the exit code of the build", func(t *testing.T) {
		e := newClientEnv(t)
		e.build("ok", func(a string) { endWith(e.head, a, StateSucceeded, "", "t1", "live") })
		stdout, stderr := e.expect(0, e.agent, "wait", "ok", "--timeout", "20")
		if decode(t, "the status", stdout)["state"] != StateSucceeded || !strings.Contains(stderr, "] ok: succeeded; attempt 1; start live") {
			t.Fatalf("succeeded: stdout %s, stderr %q", stdout, stderr)
		}

		e.build("bad", func(a string) { endWith(e.head, a, StateFailed, buildrun.FailureBuild, "t1", "live") })
		_, stderr = e.expect(1, e.agent, "wait", "bad", "--timeout", "20")
		if !strings.Contains(stderr, "] bad: failed (build);") || !hasLine(stderr, "cuenca-client: next: "+e.command("log", "bad", "--errors")) {
			t.Fatalf("failed build: stderr %q", stderr)
		}

		e.build("lost", func(a string) { e.head.end(a, StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonLost) })
		file := filepath.Join(e.dir, "lost.json")
		_, stderr = e.expect(3, e.agent, "wait", "lost", "--timeout", "20", "--result-file", file)
		if !hasLine(stderr, "cuenca-client: next: submit again with a new request ID") {
			t.Fatalf("infrastructure failure: stderr %q", stderr)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if r := decode(t, "the result file", string(data)); r["retryable"] != true || r["failure"] != "infrastructure" || r["exit_code"] != 3.0 {
			t.Fatalf("the result file of an infrastructure failure: %s", data)
		}

		e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", "gone")
		e.running("gone")
		e.expect(0, e.agent, "cancel", "gone")
		e.finish("gone")
		_, stderr = e.expect(3, e.agent, "wait", "gone", "--timeout", "20")
		if !strings.Contains(stderr, "] gone: cancelled;") {
			t.Fatalf("cancelled: stderr %q", stderr)
		}
	})

	t.Run("wait timeout of a queued build", func(t *testing.T) {
		e := newClientEnv(t)
		e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", "queued")
		_, stderr := e.expect(6, e.agent, "wait", "queued", "--timeout", "1")
		if !strings.Contains(stderr, "] queued\n") || !hasLine(stderr, "cuenca-client: next: "+e.command("follow", "queued")) {
			t.Fatalf("stderr %q", stderr)
		}
	})

	t.Run("result", func(t *testing.T) {
		e := newClientEnv(t)
		e.build("bad", func(a string) { endWith(e.head, a, StateFailed, buildrun.FailureBuild, "t1", "live") })
		stdout, _ := e.expect(0, e.agent, "result", "bad")
		r := decode(t, "the result", stdout)
		keys := []string{"accepted_artifacts", "attempts", "blocked_reason", "build_seconds", "cache", "code", "commit", "ended", "error", "exit_code", "failure", "patch",
			"project", "queued_seconds", "reason", "remote_jobs", "request_id", "retryable", "session", "settled", "start", "start_miss",
			"state", "submitted", "toolchain", "version", "workers"}
		var got []string
		for key := range r {
			got = append(got, key)
		}
		slices.Sort(got)
		if !slices.Equal(got, keys) {
			t.Fatalf("result keys %v, want %v", got, keys)
		}
		if r["version"] != 1.0 || r["request_id"] != "bad" || r["state"] != StateFailed || r["failure"] != "build" || r["settled"] != true ||
			r["start"] != "live" || r["remote_jobs"] != 41.0 || r["exit_code"] != 1.0 {
			t.Fatalf("result %s", stdout)
		}
	})

	t.Run("follow with a result file", func(t *testing.T) {
		e := newClientEnv(t)
		e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", "live")
		e.running("live")
		file := filepath.Join(e.dir, "live.json")
		var stdout, stderr lockedBuffer
		done := make(chan int, 1)
		go func() {
			done <- runClient(t.Context(), e.args(e.agent, "follow", "live", "--result-file", file, "--timeout", "60"), &stdout, &stderr)
		}()
		// The build ends after the client showed it running.
		deadline := time.Now().Add(20 * time.Second)
		for !strings.Contains(stderr.String(), "running; attempt 1") {
			if time.Now().After(deadline) {
				t.Fatalf("no state line: stderr %q", stderr.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
		endWith(e.head, "live-a1", StateSucceeded, "", "t1", "live")
		e.finish("live")
		var code int
		select {
		case code = <-done:
		case <-time.After(30 * time.Second):
			t.Fatalf("follow did not end: stderr %q", stderr.String())
		}
		if code != 0 || stdout.String() != "log of live-a1\n" {
			t.Fatalf("follow: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
		}
		state := regexp.MustCompile(`(?m)^\[\d+m\d\ds\] running; attempt 1$`)
		last := regexp.MustCompile(`(?m)^\[\d+m\d\ds\] live: succeeded; attempt 1; start live; 0 workers; 41 remote jobs; exit 0$`)
		if !state.MatchString(stderr.String()) || !last.MatchString(stderr.String()) {
			t.Fatalf("follow: state lines on stderr %q", stderr.String())
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		result, _ := e.expect(0, e.agent, "result", "live")
		if string(data) != result {
			t.Fatalf("the result file is not the result output:\nfile:   %s\nresult: %s", data, result)
		}
	})

	t.Run("a token opens no session", func(t *testing.T) {
		e := newClientEnv(t)
		_, stderr := e.expect(4, e.agent, "session", "open", "tauceti", "s1")
		want := "cuenca-client: a patch build and a build session need a GitHub login or a token with the patches permission (HTTP 403)\n" +
			"cuenca-client: next: " + e.command("auth", "login") + ", then run the command without --token-file or --github-oidc; " +
			"an agent asks the operator for the patches permission of its token's principal\n"
		if stderr != want {
			t.Fatalf("stderr %q, want %q", stderr, want)
		}
	})

	t.Run("a session of a login", func(t *testing.T) {
		e := newClientEnv(t)
		stdout, stderr := e.expect(0, e.login, "session", "open", "tauceti", "s1")
		if decode(t, "the session", stdout)["state"] != SessionOpen || !strings.HasPrefix(stderr, "session s1 (tauceti): opened;") {
			t.Fatalf("open: stdout %s, stderr %q", stdout, stderr)
		}
		if _, stderr := e.expect(0, e.login, "session", "open", "tauceti", "s1"); !strings.HasPrefix(stderr, "session s1 (tauceti): is already open;") {
			t.Fatalf("open again: stderr %q", stderr)
		}
		_, stderr = e.expect(7, e.login, "session", "open", "tauceti", "s2")
		want := "cuenca-client: you already have an open session of project tauceti: s1 (HTTP 409)\n" +
			"cuenca-client: next: use --session s1, or run: " + e.command("session", "close", "s1") + "\n"
		if stderr != want {
			t.Fatalf("a second session: stderr %q, want %q", stderr, want)
		}
		stdout, stderr = e.expect(0, e.login, "session", "list")
		sessions, _ := decode(t, "the list", stdout)["sessions"].([]any)
		if len(sessions) != 1 || sessions[0].(map[string]any)["session_id"] != "s1" || !strings.HasPrefix(stderr, "session s1 (tauceti): open;") {
			t.Fatalf("list: stdout %s, stderr %q", stdout, stderr)
		}

		// A session build of a checkout without local changes sends no patch.
		repo := filepath.Join(e.dir, "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		clientGit(t, repo, "init", "-q")
		if err := os.WriteFile(filepath.Join(repo, "A.lean"), []byte("def a := 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		clientGit(t, repo, "add", "A.lean")
		clientGit(t, repo, "commit", "-qm", "base")
		clientGit(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
		base := clientGit(t, repo, "rev-parse", "HEAD")
		stdout, stderr = e.expect(0, e.login, "submit-patch", "tauceti", "--session", "s1", "--repo", repo, "--request-id", "edit-1")
		r, _ := decode(t, "the submit", stdout)["result"].(map[string]any)
		if r["request_id"] != "edit-1" || r["session"] != "s1" || r["patch"] != false || r["commit"] != base ||
			!strings.HasPrefix(stderr, "request_id=edit-1\nrequest edit-1: base "+base+", no local changes\n") {
			t.Fatalf("a session build without a patch: stdout %s, stderr %q", stdout, stderr)
		}

		if _, stderr := e.expect(0, e.login, "session", "close", "s1"); !strings.HasPrefix(stderr, "session s1 (tauceti): ") {
			t.Fatalf("close: stderr %q", stderr)
		}
		// While s1 closes, its builds and a new session of tauceti wait. The
		// next steps do not point back to s1.
		_, stderr = e.expect(7, e.login, "submit-patch", "tauceti", "--session", "s1", "--repo", repo, "--request-id", "edit-2")
		if !hasLine(stderr, "cuenca-client: session s1 is closing; open a new session in a few seconds (HTTP 410)") ||
			!hasLine(stderr, "cuenca-client: next: wait a few seconds, then run: "+e.command("session", "open", "tauceti", "NEW_ID")) {
			t.Fatalf("a submit to a closing session: stderr %q", stderr)
		}
		_, stderr = e.expect(7, e.login, "session", "open", "tauceti", "s2")
		want = "cuenca-client: session s1 is closing; try again in a few seconds (HTTP 409)\n" +
			"cuenca-client: next: wait a few seconds, then run the same command again\n"
		if stderr != want {
			t.Fatalf("a new session while s1 closes: stderr %q, want %q", stderr, want)
		}
		for range 6 {
			if v, err := e.h.c.store.LoadSession("s1"); err == nil && v.State == SessionClosed {
				break
			}
			e.h.step()
		}
		_, stderr = e.expect(7, e.login, "submit-patch", "tauceti", "--session", "s1", "--repo", repo, "--request-id", "edit-2")
		if !hasLine(stderr, "cuenca-client: session s1 has ended (closed) (HTTP 410)") ||
			!hasLine(stderr, "cuenca-client: next: "+e.command("session", "open", "tauceti", "NEW_ID")) {
			t.Fatalf("a submit to a closed session: stderr %q", stderr)
		}
		if _, stderr := e.expect(0, e.login, "session", "open", "tauceti", "s2"); !strings.HasPrefix(stderr, "session s2 (tauceti): opened;") {
			t.Fatalf("open after the close: stderr %q", stderr)
		}
	})

	t.Run("a submit that the service did not take", func(t *testing.T) {
		e := newClientEnv(t)
		e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", "first")
		// The queue is full: the service answers 429, and the client has no
		// retry budget.
		e.h.c.config.MaxQueued = 1
		_, stderr := e.expect(5, e.agent, "submit", "tauceti", commitA)
		id := regexp.MustCompile(`^request_id=(build-\d{8}-\d{6}-[0-9a-f]{6})\n`).FindStringSubmatch(stderr)
		if id == nil {
			t.Fatalf("stderr does not start with request_id=: %q", stderr)
		}
		next := "cuenca-client " + strings.Join(e.args(e.agent, "submit", "tauceti", commitA), " ") + " --request-id " + id[1]
		if !hasLine(stderr, "cuenca-client: the service takes no request at the moment (HTTP 429)") ||
			!hasLine(stderr, "cuenca-client: next: "+next) {
			t.Fatalf("a full queue: stderr %q", stderr)
		}
		// The next step sends the same request again; now the service takes it.
		e.h.c.config.MaxQueued = 10
		var stdout, out bytes.Buffer
		if code := runClient(t.Context(), strings.Fields(next)[1:], &stdout, &out); code != 0 ||
			decode(t, "the submit", stdout.String())["result"].(map[string]any)["request_id"] != id[1] {
			t.Fatalf("the next step: exit %d, stdout %s, stderr %q", code, stdout.String(), out.String())
		}

		// The service does not answer at all.
		down := httptest.NewServer(nil)
		down.Close()
		args := []string{"--url", down.URL, "--token-file", e.agent, "--retry-seconds", "0", "submit", "tauceti", commitA, "--request-id", "down-1"}
		stdout.Reset()
		out.Reset()
		if code := runClient(t.Context(), args, &stdout, &out); code != 5 ||
			!hasLine(out.String(), "cuenca-client: service unavailable") ||
			!hasLine(out.String(), "cuenca-client: next: cuenca-client "+strings.Join(args, " ")) {
			t.Fatalf("a service that is down: exit %d, stderr %q", code, out.String())
		}
	})

	t.Run("the result error of a failure", func(t *testing.T) {
		e := newClientEnv(t)
		// A machine's text stays in the record; the result has a fixed text.
		e.build("lost", func(a string) { e.head.end(a, StateFailed, buildrun.FailureInfrastructure, buildrun.ReasonLost) })
		stdout, _ := e.expect(0, e.agent, "result", "lost")
		if r := decode(t, "the result", stdout); r["error"] != "the build lost a machine that it used" || e.h.get("lost").Error == r["error"] {
			t.Fatalf("an infrastructure failure: result %s, record error %q", stdout, e.h.get("lost").Error)
		}
		// The text of a source failure describes the caller's commit.
		e.head.set(func(f *fake) {
			f.prepareResult = &preparation.Result{State: preparation.Failed, Reason: preparation.ReasonSource, Message: "not a pinned commit"}
		})
		e.expect(0, e.agent, "submit", "tauceti", commitA, "--request-id", "source")
		e.finish("source")
		stdout, _ = e.expect(1, e.agent, "wait", "source", "--timeout", "20")
		if r := decode(t, "the status", stdout)["result"].(map[string]any); r["error"] != "not a pinned commit" {
			t.Fatalf("a source failure: %s", stdout)
		}
	})

	t.Run("status of an unknown build", func(t *testing.T) {
		e := newClientEnv(t)
		_, stderr := e.expect(7, e.agent, "status", "nosuch-1")
		if stderr != "cuenca-client: no request nosuch-1 for this caller (HTTP 404)\n" {
			t.Fatalf("stderr %q", stderr)
		}
	})
}
