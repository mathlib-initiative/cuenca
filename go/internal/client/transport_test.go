package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The client prints the controller's error text and status, chooses the
// exit code by the code word, and names the next step.
func TestRefusalsPrintTheTextAndTheNextStep(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	replies := map[string]string{
		"/v1/repo-builds/conflict": `409 {"error":"request ID has different content or owner","code":"name_in_use"}`,
		"/v1/repo-builds/tunnel":   `409 <html><body>Bad gateway</body></html>`,
		"/v1/repo-builds/control":  `400 {"error":"invalid\u001b[31m request\nnow","code":"invalid_request"}`,
		"/v1/sessions/s-ended":     `410 {"error":"session s-ended has ended (idle)","code":"session_ended","session_id":"s-ended"}`,
		"/v1/sessions/s-second":    `409 {"error":"you already have an open session of project tauceti: s-first","code":"session_limit","session_id":"s-first"}`,
		"/v1/sessions/s-token":     `403 {"error":"a patch build and a build session need a GitHub login or a token with the patches permission","code":"login_required"}`,
		"/v1/sessions/s-next":      `409 {"error":"session s-first is closing; try again in a few seconds","code":"session_closing","session_id":"s-first"}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.Method == "POST" && path == "/v1/sessions" {
			body, _ := io.ReadAll(r.Body)
			value, _ := decodeObject(body, "")
			path += "/" + value["session_id"].(string)
		}
		status, body, _ := strings.Cut(replies[path], " ")
		code, err := strconv.Atoi(status)
		if err != nil {
			code = 404
		}
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	defer server.Close()
	base := []string{"--url", server.URL, "--token-file", token}
	for _, c := range []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"status", "conflict"}, 7, "request ID has different content or owner (HTTP 409)\nnext: use a new --request-id"},
		{[]string{"status", "tunnel"}, 7, "service answered HTTP 409"},
		{[]string{"status", "control"}, 7, "invalid[31m requestnow (HTTP 400)"},
		{[]string{"session", "open", "tauceti", "s-ended"}, 7,
			"session s-ended has ended (idle) (HTTP 410)\nnext: cuenca-client --url URL session open tauceti NEW_ID"},
		{[]string{"session", "open", "tauceti", "s-second"}, 7,
			"you already have an open session of project tauceti: s-first (HTTP 409)\n" +
				"next: use --session s-first, or run: cuenca-client --url URL session close s-first"},
		{[]string{"session", "open", "tauceti", "s-next"}, 7,
			"session s-first is closing; try again in a few seconds (HTTP 409)\nnext: wait a few seconds, then run the same command again"},
		{[]string{"session", "open", "tauceti", "s-token"}, 4,
			"a patch build and a build session need a GitHub login or a token with the patches permission (HTTP 403)\n" +
				"next: cuenca-client --url URL auth login, then run the command without --token-file or --github-oidc; " +
				"an agent asks the operator for the patches permission of its token's principal"},
	} {
		h.expect(c.code, append(base, c.args...)...)
		want := "cuenca-client: " + strings.ReplaceAll(strings.ReplaceAll(c.stderr, "URL", server.URL), "\n", "\ncuenca-client: ") + "\n"
		if h.stderr.String() != want {
			t.Errorf("%v: stderr %q, want %q", c.args, h.stderr, want)
		}
	}
}

// counter serves replies in order, repeats the last one, and counts the
// requests and their bodies.
type counter struct {
	mu      sync.Mutex
	replies []func(http.ResponseWriter, *http.Request)
	bodies  []string
}

func (c *counter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	c.bodies = append(c.bodies, string(body))
	c.replies[min(len(c.bodies), len(c.replies))-1](w, r)
}

func (c *counter) requests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

func status(code int, header ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
	}
}

func ok(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }
}

// hangUp closes the connection without a reply: a network error.
func hangUp(w http.ResponseWriter, r *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func TestRetryPolicy(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	serve := func(replies ...func(http.ResponseWriter, *http.Request)) (*counter, []string) {
		c := &counter{replies: replies}
		server := httptest.NewServer(c)
		t.Cleanup(server.Close)
		return c, []string{"--url", server.URL, "--token-file", token}
	}
	running := ok(statusJSON("rh-1", `"state":"running","settled":false`))

	c, args := serve(status(530), status(530), running)
	h.expect(0, append(args, "status", "rh-1")...)
	if h.stderr.String() != "cuenca-client: service unavailable (HTTP 530); retry in 2 s\n"+
		"cuenca-client: service unavailable (HTTP 530); retry in 4 s\n" || c.requests() != 3 {
		t.Errorf("530 retries: stderr %q, %d requests", h.stderr, c.requests())
	}

	_, args = serve(status(503, "Retry-After", "7"), running)
	before := h.now()
	h.expect(0, append(args, "status", "rh-1")...)
	if waited := h.now().Sub(before).Seconds(); waited != 7 {
		t.Errorf("Retry-After 7: waited %v seconds", waited)
	}

	// A short Retry-After does not shorten the backoff, and the wait keeps
	// its random change.
	busy := status(503, "Retry-After", "1")
	c, args = serve(busy, busy, busy, busy, running)
	h.env.random = func() float64 { return 1 }
	h.expect(0, append(args, "status", "rh-1")...)
	h.env.random = func() float64 { return 0.5 }
	if h.stderr.String() != lines("", "cuenca-client: service unavailable (HTTP 503); retry in 2 s", "cuenca-client: service unavailable (HTTP 503); retry in 5 s",
		"cuenca-client: service unavailable (HTTP 503); retry in 10 s", "cuenca-client: service unavailable (HTTP 503); retry in 19 s") || c.requests() != 5 {
		t.Errorf("Retry-After 1: stderr %q, %d requests", h.stderr, c.requests())
	}

	// 2+4+8+16+30+30+30 seconds: the eighth try is the last in 120 seconds.
	c, args = serve(status(502))
	h.expect(5, append(args, "status", "rh-1")...)
	if c.requests() != 8 || !strings.HasSuffix(h.stderr.String(), "\ncuenca-client: service answered HTTP 502\n") {
		t.Errorf("502: %d requests, stderr %q", c.requests(), h.stderr)
	}
	c, args = serve(status(502))
	h.expect(5, append(args, "--retry-seconds", "0", "status", "rh-1")...)
	if c.requests() != 1 {
		t.Errorf("--retry-seconds 0: %d requests", c.requests())
	}
	c, args = serve(status(500))
	h.expect(5, append(args, "status", "rh-1")...)
	if c.requests() != 2 {
		t.Errorf("500: %d requests", c.requests())
	}
	c, args = serve(status(400))
	h.expect(7, append(args, "status", "rh-1")...)
	if c.requests() != 1 {
		t.Errorf("400: %d requests", c.requests())
	}

	// A submit sends the same bytes again after a network error.
	c, args = serve(hangUp, ok(statusJSON("rh-2", `"state":"queued","settled":false`)))
	h.expect(0, append(args, "submit", "rh", testCommit, "--request-id", "rh-2")...)
	if c.requests() != 2 || c.bodies[0] != c.bodies[1] || !strings.Contains(c.bodies[0], `"request_id":"rh-2"`) {
		t.Errorf("submit bodies %q", c.bodies)
	}
	if !strings.HasPrefix(h.stderr.String(), "request_id=rh-2\ncuenca-client: service unavailable (network error); retry in 2 s\n") {
		t.Errorf("submit stderr %q", h.stderr)
	}
}
