package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// statusJSON is a status reply of the controller with these result fields.
func statusJSON(id, fields string) string {
	return `{"request":{"request_id":"` + id + `"},"state":"x","result":{"version":1,"request_id":"` + id + `",` +
		fields + `},"controller":{}}`
}

// lines prefixes each line with "cuenca-client: " and replaces URL.
func lines(url string, text ...string) string {
	var b strings.Builder
	for _, line := range text {
		b.WriteString(strings.ReplaceAll(line, "URL", url) + "\n")
	}
	return b.String()
}

func TestHelp(t *testing.T) {
	h := newHarness(t)
	h.expect(0, "help")
	for _, want := range []string{"Workflows:", "Exit codes:", "  130  ", "submit-patch", "--retry-seconds"} {
		if !strings.Contains(h.stdout.String(), want) || h.stderr.Len() != 0 {
			t.Errorf("top help lacks %q", want)
		}
	}
	top := h.stdout.String()
	h.expect(0, "-h")
	if h.stdout.String() != top {
		t.Errorf("-h differs from help")
	}
	for _, args := range [][]string{{"help", "submit-patch"}, {"submit-patch", "--help"}, {"submit-patch", "rh", "-h"}} {
		h.expect(0, args...)
		for _, want := range []string{"Examples:", "2,000 files", "--session ID"} {
			if !strings.Contains(h.stdout.String(), want) {
				t.Errorf("%v lacks %q", args, want)
			}
		}
	}
	h.expect(0, "session", "--help")
	if !strings.Contains(h.stdout.String(), "session list") {
		t.Errorf("session help %q", h.stdout)
	}
	h.expect(2, "help", "nosuch")
	if h.stderr.String() != "cuenca-client: error: unknown command \"nosuch\"\nRun \"cuenca-client help\".\n" {
		t.Errorf("help nosuch stderr %q", h.stderr)
	}
}

func TestCommandLine(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	h.expect(2, "session", "open", "rh")
	if h.stderr.String() != "cuenca-client: error: session open needs PROJECT and ID\nRun \"cuenca-client session --help\".\n" {
		t.Errorf("session open stderr %q", h.stderr)
	}
	h.expect(2, "--token-file", token, "log", "rh-1", "--tail", "3", "--errors")
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Write([]byte(statusJSON("rh-1", `"state":"running","settled":false`)))
	}))
	defer server.Close()
	// A command-line origin overrides CUENCA_URL, including after the command.
	h.vars["CUENCA_URL"] = "invalid"
	h.expect(0, "status", "rh-1", "--url", server.URL, "--token-file", token)
	h.vars["CUENCA_URL"] = server.URL
	h.expect(0, "--token-file", token, "status", "rh-1")
	if len(paths) != 2 {
		t.Errorf("requests %v", paths)
	}
}

// buildServer serves status replies in order and repeats the last one. The
// log route serves log from the asked position.
type buildServer struct {
	*httptest.Server
	counter
	log string
}

func newBuildServer(t *testing.T, log string, replies ...string) *buildServer {
	s := &buildServer{log: log}
	for _, reply := range replies {
		if code, err := strconv.Atoi(reply); err == nil {
			s.replies = append(s.replies, status(code))
		} else {
			s.replies = append(s.replies, ok(reply))
		}
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			from, _ := strconv.Atoi(r.URL.Query().Get("from"))
			w.Header().Set("Cuenca-Log-Attempt", "1")
			w.Header().Set("Cuenca-Log-Attempt", "1")
			w.Header().Set("Cuenca-Log-Start", strconv.Itoa(from))
			w.Header().Set("Cuenca-Log-Size", strconv.Itoa(len(s.log)))
			w.Write([]byte(s.log[min(from, len(s.log)):]))
			return
		}
		s.counter.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestWaitExitCodes(t *testing.T) {
	running := statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`)
	for _, c := range []struct {
		fields string
		code   int
		last   string
		next   string
	}{
		{`"state":"succeeded","attempts":1,"start":"live","workers":2,"remote_jobs":41`, 0,
			"rh-1: succeeded; attempt 1; start live; 2 workers; 41 remote jobs; exit 0", ""},
		{`"state":"failed","failure":"build","attempts":1,"start":"cold","workers":0,"remote_jobs":0`, 1,
			"rh-1: failed (build); attempt 1; start cold; 0 workers; 0 remote jobs; exit 1", "cuenca-client --url URL log rh-1 --errors"},
		{`"state":"failed","failure":"preparation","reason":"source","attempts":0`, 1,
			"rh-1: failed (preparation, source); exit 1", "cuenca-client --url URL log rh-1 --errors"},
		{`"state":"failed","failure":"infrastructure","retryable":true,"attempts":3`, 3,
			"rh-1: failed (infrastructure); attempt 3; retryable; exit 3", "submit again with a new request ID"},
		{`"state":"cancelled","reason":"superseded","attempts":1`, 3, "rh-1: cancelled (superseded); attempt 1; exit 3", ""},
		{`"state":"failed","failure":"novel","attempts":1`, 3, "rh-1: failed (novel); attempt 1; exit 3", ""},
	} {
		h := newHarness(t)
		token := h.tokenFile(strings.Repeat("t", 40))
		// A terminal state whose cache is not settled does not end the wait.
		last := statusJSON("rh-1", c.fields+`,"settled":true`)
		s := newBuildServer(t, "", running, statusJSON("rh-1", c.fields+`,"settled":false`), last)
		h.expect(c.code, "--url", s.URL, "--token-file", token, "wait", "rh-1")
		state, _, _ := strings.Cut(strings.SplitN(c.last, ": ", 2)[1], ";")
		state = strings.SplitN(state, " (", 2)[0]
		want := "[0m00s] running; attempt 1\n[0m02s] " + state + "; the cache is not settled\n[0m04s] " + c.last + "\n"
		if c.next != "" {
			want += lines(s.URL, "cuenca-client: next: "+c.next)
		}
		if h.stderr.String() != want {
			t.Errorf("%s: stderr\n%s\nwant\n%s", c.fields, h.stderr, want)
		}
		var printed strings.Builder
		if err := printRaw(&printed, []byte(last)); err != nil || h.stdout.String() != printed.String() {
			t.Errorf("%s: stdout %q", c.fields, h.stdout)
		}
	}
}

func TestWaitHasNoLimitByDefault(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	running := statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`)
	done := statusJSON("rh-1", `"state":"succeeded","attempts":1,"start":"live","workers":2,"remote_jobs":41,"settled":true`)
	polls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls++
		if polls == 1 {
			// The longest project deadline passes while the build runs.
			h.mu.Lock()
			h.clock = h.clock.Add(86400 * time.Second)
			h.mu.Unlock()
			w.Write([]byte(running))
			return
		}
		w.Write([]byte(done))
	}))
	t.Cleanup(s.Close)
	h.expect(0, "--url", s.URL, "--token-file", token, "wait", "rh-1")
	// With --timeout, the same wait stops at the client's limit.
	polls = 0
	h.expect(6, "--url", s.URL, "--token-file", token, "wait", "rh-1", "--timeout", "3600")
}

func TestWaitTimeoutAndOutage(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	s := newBuildServer(t, "", statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`))
	h.expect(6, "--url", s.URL, "--token-file", token, "wait", "rh-1", "--timeout", "5")
	if h.stderr.String() != "[0m00s] running; attempt 1\n"+lines(s.URL, "cuenca-client: the client timeout passed; the build rh-1 continues",
		"cuenca-client: next: cuenca-client --url URL follow rh-1") {
		t.Errorf("timeout stderr %q", h.stderr)
	}
	// A poll accepts 300 seconds of continuous failure.
	s = newBuildServer(t, "", statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`), "503")
	start := h.now()
	h.expect(5, "--url", s.URL, "--token-file", token, "follow", "rh-1", "--quiet")
	if !strings.HasSuffix(h.stderr.String(), lines(s.URL, "cuenca-client: service answered HTTP 503; the build rh-1 continues",
		"cuenca-client: next: cuenca-client --url URL follow rh-1")) {
		t.Errorf("outage stderr %q", h.stderr)
	}
	if waited := h.now().Sub(start); waited < 300*time.Second || waited > 310*time.Second {
		t.Errorf("the outage ended the follow after %v", waited)
	}
}

func TestFollowPrintsTheLogAndStateLines(t *testing.T) {
	log := "first line\nsecond line\n"
	replies := []string{
		statusJSON("rh-1", `"state":"queued","blocked_reason":"waiting for a preparation place","attempts":0,"settled":false`),
		statusJSON("rh-1", `"state":"preparing","attempts":0,"settled":false`),
		statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`),
		statusJSON("rh-1", `"state":"succeeded","attempts":1,"novel":[1],"settled":true`),
	}
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	file := filepath.Join(h.dir, "result.json")
	s := newBuildServer(t, log, replies...)
	h.expect(0, "--url", s.URL, "--token-file", token, "follow", "rh-1", "--result-file", file)
	if h.stdout.String() != log {
		t.Errorf("stdout %q", h.stdout)
	}
	want := "[0m00s] queued (waiting for a preparation place)\n[0m02s] preparing\n[0m04s] running; attempt 1\n" +
		"[0m06s] rh-1: succeeded; attempt 1; exit 0\n"
	if h.stderr.String() != want {
		t.Errorf("stderr\n%s", h.stderr)
	}
	// The result file is the output of "result ID".
	h.expect(0, "--url", s.URL, "--token-file", token, "result", "rh-1")
	if got := readFile(t, file); got != h.stdout.String() || !strings.Contains(got, "\"novel\": [\n    1\n  ],") ||
		!strings.HasSuffix(got, "\"settled\": true,\n  \"exit_code\": 0\n}\n") {
		t.Errorf("result file %q, result output %q", got, h.stdout)
	}

	s = newBuildServer(t, log, replies...)
	h.expect(0, "--url", s.URL, "--token-file", token, "follow", "rh-1", "--quiet")
	if h.stdout.String() != log || h.stderr.Len() != 0 {
		t.Errorf("quiet: stdout %q, stderr %q", h.stdout, h.stderr)
	}
}

func TestFollowResetsForAShorterAttemptLog(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		attempt     int
	}{
		{"preparation to build", "preparing", 0},
		{"retry", "running", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			token := h.tokenFile(strings.Repeat("t", 40))
			oldLog, newLog := "output from the previous log\n", "new log\n"
			polls := 0
			var froms []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt, text := tc.attempt, oldLog
				if strings.HasSuffix(r.URL.Path, "/log") {
					if polls > 1 {
						attempt, text = attempt+1, newLog
					}
					from, _ := strconv.Atoi(r.URL.Query().Get("from"))
					froms = append(froms, from)
					w.Header().Set("Cuenca-Log-Attempt", strconv.Itoa(attempt))
					w.Header().Set("Cuenca-Log-Start", strconv.Itoa(from))
					w.Header().Set("Cuenca-Log-Size", strconv.Itoa(len(text)))
					// The server retains the requested position when it is past EOF.
					io.WriteString(w, text[min(from, len(text)):])
					return
				}
				polls++
				state := tc.state
				if polls > 1 {
					attempt, state = attempt+1, "running"
				}
				if polls > 2 {
					state = "succeeded"
				}
				io.WriteString(w, statusJSON("rh-1", fmt.Sprintf(`"state":%q,"attempts":%d,"settled":%t`, state, attempt, polls > 2)))
			}))
			defer server.Close()
			h.expect(0, "--url", server.URL, "--token-file", token, "follow", "rh-1")
			if h.stdout.String() != oldLog+newLog {
				t.Errorf("stdout %q", h.stdout)
			}
			want := fmt.Sprint([]int{0, len(oldLog), 0, len(newLog)})
			if fmt.Sprint(froms) != want {
				t.Errorf("ranges %v, want %s", froms, want)
			}
			if !strings.Contains(h.stderr.String(), fmt.Sprintf("log of attempt %d\n", tc.attempt+1)) {
				t.Errorf("stderr %q", h.stderr)
			}
		})
	}
}

func TestResultFile(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	file := filepath.Join(h.dir, "result.json")
	for _, c := range []struct {
		fields string
		code   int
		exit   any
	}{
		{`"state":"succeeded","settled":true`, 0, float64(0)},
		{`"state":"failed","failure":"build","settled":true`, 1, float64(1)},
		{`"state":"failed","failure":"outputs","settled":true`, 3, float64(3)},
		{`"state":"running","settled":false`, 6, nil},
	} {
		s := newBuildServer(t, "", statusJSON("rh-1", c.fields))
		h.expect(c.code, "--url", s.URL, "--token-file", token, "wait", "rh-1", "--timeout", "1", "--result-file", file)
		var result map[string]any
		if err := json.Unmarshal([]byte(readFile(t, file)), &result); err != nil || result["version"] != float64(1) ||
			result["request_id"] != "rh-1" || result["state"] == nil {
			t.Fatalf("%s: result file %v", c.fields, result)
		}
		if exit, ok := result["exit_code"]; !ok || exit != c.exit {
			t.Errorf("%s: exit_code %v", c.fields, exit)
		}
	}
	// An old file is gone when the submit fails before a status, and when
	// the command stops before its first request.
	s := newBuildServer(t, "", "400")
	h.expect(7, "--url", s.URL, "--token-file", token, "submit", "rh", testCommit, "--follow", "--result-file", file)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the old result file stays: %v", err)
	}
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.expect(4, "--url", s.URL, "wait", "rh-1", "--result-file", file)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the old result file stays without a login: %v", err)
	}
	// A directory, or a directory that does not exist, is a usage error.
	h.expect(2, "--url", s.URL, "--token-file", token, "wait", "rh-1", "--result-file", h.dir)
	if _, err := os.Stat(h.dir); err != nil || s.requests() != 1 {
		t.Errorf("--result-file DIR: %v, %d requests", err, s.requests())
	}
	h.expect(2, "--url", s.URL, "--token-file", token, "wait", "rh-1", "--result-file", filepath.Join(h.dir, "nosuch", "r.json"))
	// A write that fails at the end keeps the exit code of the build.
	dir := filepath.Join(h.dir, "results")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	failed := statusJSON("rh-1", `"state":"failed","failure":"build","settled":true`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		os.Chmod(dir, 0o500)
		io.WriteString(w, failed)
	}))
	defer server.Close()
	h.expect(1, "--url", server.URL, "--token-file", token, "wait", "rh-1", "--quiet", "--result-file", filepath.Join(dir, "r.json"))
	if !strings.Contains(h.stderr.String(), "cuenca-client: warning: cannot write the result file ") {
		t.Errorf("a failed write: stderr %q", h.stderr)
	}
}

// A submit that the service did not answer names the command that sends it
// again with the same request ID.
func TestSubmitNamesItsRepetition(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	s := newBuildServer(t, "", "503")
	h.expect(5, "--url", s.URL, "--token-file", token, "--retry-seconds", "0", "submit", "rh", testCommit, "--follow")
	id := regexp.MustCompile(`^request_id=(build-\d{8}-\d{6}-[0-9a-f]{6})\n`).FindStringSubmatch(h.stderr.String())
	want := "cuenca-client: next: cuenca-client --url " + s.URL + " --token-file " + token + " --retry-seconds 0 submit rh " + testCommit +
		" --follow --request-id "
	if id == nil || !strings.HasSuffix(h.stderr.String(), "\n"+want+id[1]+"\n") {
		t.Errorf("stderr %q", h.stderr)
	}
}

func TestSubmitMakesARequestID(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	s := newBuildServer(t, "", `{"state":"queued"}`)
	h.expect(0, "--url", s.URL, "--token-file", token, "submit", "rh", testCommit)
	id := regexp.MustCompile(`^request_id=(build-\d{8}-\d{6}-[0-9a-f]{6})\n`).FindStringSubmatch(h.stderr.String())
	if id == nil || !strings.Contains(s.bodies[0], `"request_id":"`+id[1]+`"`) {
		t.Errorf("stderr %q, body %q", h.stderr, s.bodies)
	}
}

// git runs Git in dir without the user's configuration.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSubmitPatchWithoutChanges(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	repo := filepath.Join(h.dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "A.lean"), []byte("def a := 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "A.lean")
	git(t, repo, "commit", "-qm", "base")
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	base := git(t, repo, "rev-parse", "HEAD")
	var kinds []string
	c := &counter{replies: []func(http.ResponseWriter, *http.Request){ok(statusJSON("s-build", `"state":"queued","settled":false`))}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kinds = append(kinds, r.Header.Get("Content-Type"))
		c.ServeHTTP(w, r)
	}))
	defer s.Close()
	args := []string{"--url", s.URL, "--token-file", token, "submit-patch", "tauceti", "--repo", repo}
	h.expect(7, args...)
	if h.stderr.String() != lines(s.URL, "cuenca-client: the checkout has no changes against the base "+base,
		"cuenca-client: next: cuenca-client --url URL submit tauceti "+base) || c.requests() != 0 {
		t.Errorf("without a session: stderr %q, %d requests", h.stderr, c.requests())
	}
	h.expect(0, append(args, "--session", "s-1", "--request-id", "s-build")...)
	want := `{"commit":"` + base + `","project":"tauceti","request_id":"s-build","session":"s-1","supersede":true,"targets":[]}`
	if c.requests() != 1 || c.bodies[0] != want || kinds[0] != "application/json" {
		t.Errorf("session submit %q %q", c.bodies, kinds)
	}
	if h.stderr.String() != "request_id=s-build\nrequest s-build: base "+base+", no local changes\n" {
		t.Errorf("session submit stderr %q", h.stderr)
	}
}

func TestLogTail(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	// A log of 3 MiB of numbered lines. The server ends each range at the
	// next 256 KiB segment, as the controller ends a range at a segment.
	var log strings.Builder
	for i := 0; log.Len() < 3<<20; i++ {
		fmt.Fprintf(&log, "line %d of the log\n", i)
	}
	text := log.String()
	const segment = 256 << 10
	var froms []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.Atoi(r.URL.Query().Get("from"))
		froms = append(froms, from)
		w.Header().Set("Cuenca-Log-Attempt", "1")
		w.Header().Set("Cuenca-Log-Start", strconv.Itoa(from))
		current := text
		if len(froms) > 1 {
			current += "another live line\n"
		}
		w.Header().Set("Cuenca-Log-Size", strconv.Itoa(len(current)))
		io.WriteString(w, current[from:min(len(current), (from/segment+1)*segment)])
	}))
	defer server.Close()
	h.expect(0, "--url", server.URL, "--token-file", token, "log", "rh-1", "--tail", "3")
	all := strings.SplitAfter(strings.TrimSuffix(text, "\n"), "\n")
	if want := strings.Join(all[len(all)-3:], "") + "\n"; h.stdout.String() != want {
		t.Errorf("stdout %q, want %q", h.stdout, want)
	}
	// One range from the start, then the last 1 MiB in five ranges.
	if len(froms) != 6 || froms[1] != len(text)-1<<20 {
		t.Errorf("ranges from %v", froms)
	}
}

// --errors prints only failed jobs; the state line still repeats after 60
// seconds without printed output.
func TestFollowErrorsKeepsTheHeartbeat(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	var replies []string
	for range 40 {
		replies = append(replies, statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`))
	}
	s := newBuildServer(t, "", append(replies, statusJSON("rh-1", `"state":"succeeded","attempts":1,"settled":true`))...)
	// The log grows by one line that the filter drops at each read.
	var mu sync.Mutex
	grow := s.Config.Handler
	s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/log") {
			mu.Lock()
			s.log += "✔ [1/9] Built A\n"
			mu.Unlock()
		}
		grow.ServeHTTP(w, r)
	})
	h.expect(0, "--url", s.URL, "--token-file", token, "follow", "rh-1", "--errors")
	if h.stdout.Len() != 0 || !strings.Contains(h.stderr.String(), "\n[1m00s] running; attempt 1\n") {
		t.Errorf("stdout %q, stderr %q", h.stdout, h.stderr)
	}
}

func TestWaitRetrySeconds(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	s := newBuildServer(t, "", statusJSON("rh-1", `"state":"running","attempts":1,"settled":false`), "503")
	start := h.now()
	h.expect(5, "--url", s.URL, "--token-file", token, "--retry-seconds", "10", "wait", "rh-1", "--quiet")
	if waited := h.now().Sub(start); waited < 10*time.Second || waited > 20*time.Second {
		t.Errorf("--retry-seconds 10: the outage ended the wait after %v", waited)
	}
}

func TestSessionLines(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	at := func(d time.Duration) string { return h.now().Add(d).UTC().Format(time.RFC3339) }
	open := fmt.Sprintf(`{"session_id":"s-1","project":"tauceti","state":"open","request":"patch-1","request_state":"succeeded",`+
		`"builds":3,"opened":%q,"used":%q,"idle_expires_at":%q,"expires_at":%q}`, at(-50*time.Minute), at(-6*time.Minute),
		at(24*time.Minute), at(7*time.Hour+10*time.Minute))
	closed := `{"session_id":"s-0","project":"tauceti","state":"closed","reason":"idle","request":"patch-0","request_state":"failed","builds":1}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/sessions":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, open)
		case "GET /v1/sessions/s-1":
			io.WriteString(w, open)
		case "GET /v1/sessions":
			io.WriteString(w, `{"sessions":[`+open+`,`+closed+`]}`)
		}
	}))
	defer server.Close()
	base := []string{"--url", server.URL, "--token-file", token}
	line := "session s-1 (tauceti): open; idle limit in 24m; lifetime limit in 7h10m; 3 builds; last build patch-1 succeeded\n"
	h.expect(0, append(base, "session", "status", "s-1")...)
	if h.stderr.String() != line || !json.Valid(h.stdout.Bytes()) {
		t.Errorf("status: stdout %q, stderr %q", h.stdout, h.stderr)
	}
	h.expect(0, append(base, "session", "list")...)
	if h.stderr.String() != line+"session s-0 (tauceti): closed (idle); 1 builds; last build patch-0 failed\n" || !json.Valid(h.stdout.Bytes()) {
		t.Errorf("list: stdout %q, stderr %q", h.stdout, h.stderr)
	}
	h.expect(0, append(base, "session", "open", "tauceti", "s-1")...)
	if !strings.HasPrefix(h.stderr.String(), "session s-1 (tauceti): opened; idle limit in 24m;") {
		t.Errorf("open: stderr %q", h.stderr)
	}
}

func TestLogReadsTheRunningAttemptWithoutPolling(t *testing.T) {
	for _, errorsOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(errorsOnly), func(t *testing.T) {
			h := newHarness(t)
			token := h.tokenFile(strings.Repeat("t", 40))
			text := "✖ [1/2] Building Demo.Bad\nerror: live failure\n"
			split := strings.Index(text, "error:")
			var froms []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/log") || !r.URL.Query().Has("from") {
					t.Error("log must read live ranges only")
					w.WriteHeader(404)
					return
				}
				from, _ := strconv.Atoi(r.URL.Query().Get("from"))
				froms = append(froms, from)
				w.Header().Set("Cuenca-Log-Attempt", "1")
				w.Header().Set("Cuenca-Log-Start", strconv.Itoa(from))
				w.Header().Set("Cuenca-Log-Size", strconv.Itoa(len(text)))
				end := len(text)
				if from == 0 {
					end = split
				}
				io.WriteString(w, text[from:end])
			}))
			defer server.Close()
			args := []string{"--url", server.URL, "--token-file", token, "log", "rh-1"}
			if errorsOnly {
				args = append(args, "--errors")
			}
			h.expect(0, args...)
			if h.stdout.String() != text || len(froms) != 2 || froms[1] != split {
				t.Fatalf("log %q, ranges %v", h.stdout, froms)
			}
		})
	}
}

func TestLogSnapshotEndsWithoutMixingAttempts(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		attempt, start, size int
		second, want         string
		code                 int
	}{
		{"growing", 1, 4, 12, "two\nnew\n", "one\ntwo\n", 0},
		{"new attempt", 2, 0, 4, "new\n", "one\n", 0},
		{"backwards", 1, 0, 8, "one\ntwo\n", "one\n", 5},
		{"empty range", 1, 4, 8, "", "one\n", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			token := h.tokenFile(strings.Repeat("t", 40))
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				attempt, start, size, body := 1, 0, 8, "one\n"
				if requests > 1 {
					attempt, start, size, body = tc.attempt, tc.start, tc.size, tc.second
				}
				w.Header().Set("Cuenca-Log-Attempt", strconv.Itoa(attempt))
				w.Header().Set("Cuenca-Log-Start", strconv.Itoa(start))
				w.Header().Set("Cuenca-Log-Size", strconv.Itoa(size))
				io.WriteString(w, body)
			}))
			defer server.Close()
			h.expect(tc.code, "--url", server.URL, "--token-file", token, "log", "rh-1")
			if h.stdout.String() != tc.want || requests != 2 {
				t.Fatalf("log %q in %d requests", h.stdout, requests)
			}
		})
	}
}

// A terminal shows the control characters of a log; a file or a pipe gets the
// exact bytes.
func TestLogOnATerminal(t *testing.T) {
	const line = "error: \x1b]0;title\x07 \u2716 \u009b31m hidden\x08\r over\tend\n"
	const visible = "error: ^[]0;title^G \u2716 \ufffd31m hidden^H^M over\tend\n"
	failed := statusJSON("rh-1", `"state":"failed","failure":"build","attempts":1,"start":"cold","workers":0,"remote_jobs":0,"settled":true`)
	for _, args := range [][]string{{"log", "rh-1"}, {"log", "rh-1", "--tail", "1"}, {"log", "rh-1", "--errors"}, {"follow", "rh-1"}, {"follow", "rh-1", "--errors"}} {
		for terminal, want := range map[bool]string{false: line, true: visible} {
			h := newHarness(t)
			h.env.terminal = terminal
			token := h.tokenFile(strings.Repeat("t", 40))
			s := newBuildServer(t, line, failed)
			h.run(append([]string{"--url", s.URL, "--token-file", token}, args...)...)
			if got := h.stdout.String(); got != want {
				t.Errorf("%v, terminal %t: %q, want %q", args, terminal, got, want)
			}
		}
	}
	// A character that two reads split stays one character.
	var out strings.Builder
	w := &visibleWriter{w: &out}
	for _, b := range []byte("\u2716 \u009b") {
		if _, err := w.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if out.String() != "\u2716 \ufffd" {
		t.Errorf("split characters: %q", out.String())
	}
}
