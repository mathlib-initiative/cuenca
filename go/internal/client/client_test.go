package client

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// harness runs the client with a fake clock, a private configuration
// directory and host names mapped to test servers.
type harness struct {
	t              *testing.T
	env            *env
	stdout, stderr *bytes.Buffer
	dir            string

	mu    sync.Mutex
	clock time.Time
	vars  map[string]string
	hosts map[string]string
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, dir: realDir(t), clock: time.Unix(1_800_000_000, 0),
		vars: map[string]string{}, hosts: map[string]string{}}
	h.env = &env{
		getenv:    func(key string) string { return h.vars[key] },
		configDir: func() (string, error) { return filepath.Join(h.dir, "config"), nil },
		now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.clock
		},
		sleep: func(ctx context.Context, d time.Duration) error {
			h.mu.Lock()
			h.clock = h.clock.Add(d)
			h.mu.Unlock()
			return ctx.Err()
		},
		// The middle of the range: each backoff wait is exact.
		random: func() float64 { return 0.5 },
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			if target, ok := h.hosts[host]; ok {
				addr = target
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	return h
}

func (h *harness) now() time.Time { return h.env.now() }

func (h *harness) run(args ...string) int {
	h.stdout, h.stderr = new(bytes.Buffer), new(bytes.Buffer)
	h.env.stdout, h.env.stderr = h.stdout, h.stderr
	return run(context.Background(), args, h.env)
}

func (h *harness) expect(code int, args ...string) {
	h.t.Helper()
	if got := h.run(args...); got != code {
		h.t.Fatalf("%v: exit %d, want %d; stderr %q", args, got, code, h.stderr)
	}
}

func (h *harness) tokenFile(token string) string {
	path := filepath.Join(h.dir, "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	return path
}

// testCertificate is a self-signed server certificate for names.
func testCertificate(t *testing.T, names ...string) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "cuenca test"}}
	template.DNSNames = names
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	template.IsCA, template.BasicConstraintsValid = true, true
	template.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, parsed
}

// tlsServer serves handler for names, which the harness maps to the server.
func (h *harness) tlsServer(handler http.Handler, names ...string) *httptest.Server {
	certificate, parsed := testCertificate(h.t, names...)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	h.t.Cleanup(server.Close)
	if h.env.rootCAs == nil {
		h.env.rootCAs = x509.NewCertPool()
	}
	h.env.rootCAs.AddCert(parsed)
	for _, name := range names {
		h.hosts[name] = server.Listener.Addr().String()
	}
	return server
}

func TestParseOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Cuenca.Example":      "https://cuenca.example",
		"https://cuenca.example:443/": "https://cuenca.example",
		"HTTPS://cuenca.example:8443": "https://cuenca.example:8443",
		"http://127.0.0.1:8080":       "http://127.0.0.1:8080",
		"http://[::1]:80":             "http://[::1]",
	} {
		o, ok := parseOrigin(raw)
		if !ok || o.String() != want {
			t.Errorf("parseOrigin(%q) = %q, %v; want %q", raw, o.String(), ok, want)
		}
	}
	for _, raw := range []string{"https://user@cuenca.example", "https://cuenca.example/v1", "https://cuenca.example?x",
		"https://cuenca.example#x", "ftp://cuenca.example", "https://", "cuenca.example", "https://cuenca.example:0",
		"https://cuenca.example:99999"} {
		if _, ok := parseOrigin(raw); ok {
			t.Errorf("parseOrigin(%q) accepted", raw)
		}
	}
}

func TestRequiresClusterBeforeCredentials(t *testing.T) {
	h := newHarness(t)
	h.env.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("attempted a connection without a cluster")
		return nil, nil
	}
	for _, args := range [][]string{
		{"auth", "login"},
		{"--token-file", "missing", "status", "rh-1"},
		{"--github-oidc", "--audience", "example", "submit", "rh", testCommit},
	} {
		h.expect(exitUsage, args...)
		if msg := h.stderr.String(); !strings.Contains(msg, "set CUENCA_URL or pass --url") {
			t.Errorf("missing guidance for %v: %s", args, msg)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	for _, args := range [][]string{
		{"--url", "", "status", "rh-1"},
		{"--url", "https://c.example", "--token-file", token, "status", "rh-1", "extra"},
		{"--url", "https://c.example", "--token-file", token, "status", "-rh"},
		{"--url", "https://c.example", "--token-file", token, "status", "RH_1"},
		{"--url", "https://c.example", "--token-file", token, "restore", "rh-1", "--directory", "."},
		{"--url", "https://c.example", "--token-file", token, "--github-oidc", "--audience", "a", "status", "rh-1"},
		{"--url", "https://c.example", "--token-file", token, "--audience", "a", "status", "rh-1"},
		{"--url", "http://c.example", "--token-file", token, "status", "rh-1"},
		{"--url", "http://127.0.0.1:1", "--github-oidc", "--audience", "a", "status", "rh-1"},
		{"--url", "https://c.example/path", "--token-file", token, "status", "rh-1"},
		{"--url", "https://c.example", "--token-file", token, "collect", "rh-1", "--output", "x", "--cache"},
		{"--url", "https://c.example", "--token-file", token, "wait", "rh-1", "--timeout", "-1"},
		{"--url", "https://c.example", "--token-file", token, "wait", "rh-1", "--progress"},
		{"--url", "https://c.example", "--token-file", token, "auth", "login"},
		{"--url", "https://c.example", "auth", "whoami"},
		{"--url", "https://c.example", "frobnicate"},
	} {
		h.expect(2, args...)
		if !strings.HasPrefix(h.stderr.String(), "cuenca-client: error: ") || h.stdout.Len() != 0 {
			t.Errorf("%v: stderr %q", args, h.stderr)
		}
	}
	h.expect(0, "--version")
	if h.stdout.String() != "cuenca-client development\n" {
		t.Errorf("version output %q", h.stdout)
	}
	h.expect(0, "status", "--version")
	if h.stdout.String() != "cuenca-client development\n" {
		t.Errorf("version after the command %q", h.stdout)
	}
}

func TestTransportRefusesRedirectsAndBounds(t *testing.T) {
	h := newHarness(t)
	secret := strings.Repeat("s", 40)
	token := h.tokenFile(secret)
	var elsewhere int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/repo-builds/redirect":
			http.Redirect(w, r, other.URL+"/v1/repo-builds/redirect?token="+secret, http.StatusFound)
		case "/v1/repo-builds/declared":
			w.Header().Set("Content-Length", "2000000")
			w.Write([]byte("{}"))
		case "/v1/repo-builds/long":
			w.Write(bytes.Repeat([]byte(" "), maxJSON))
			w.(http.Flusher).Flush()
			w.Write([]byte("{}"))
		case "/v1/repo-builds/short":
			w.Header().Set("Content-Length", "100")
			w.Write([]byte(`{"state":`))
		}
	}))
	defer server.Close()
	for id, want := range map[string]string{
		"redirect": "7 service answered HTTP 302",
		"declared": "5 controller response has an invalid length",
		"long":     "5 controller response exceeds bound",
		"short":    "5 service unavailable",
	} {
		code := h.run("--url", server.URL, "--token-file", token, "--retry-seconds", "0", "status", id)
		if got := fmt.Sprintf("%d %s", code, strings.TrimPrefix(h.stderr.String(), "cuenca-client: ")); got != want+"\n" {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
	if elsewhere != 0 {
		t.Errorf("the client followed a redirect")
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	h.expect(5, "--url", closed.URL, "--token-file", token, "--retry-seconds", "0", "status", "rh-1")
	if text := h.stderr.String(); text != "cuenca-client: service unavailable\n" || strings.Contains(text, secret) {
		t.Errorf("network failure stderr %q", text)
	}
}

func TestReadToken(t *testing.T) {
	dir := realDir(t)
	token := strings.Repeat("k", 40)
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("good", "  "+token+"\n", 0o600)
	if got, err := readToken(good); err != nil || got != token {
		t.Fatalf("readToken = %q, %v", got, err)
	}
	if err := os.Symlink(good, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "parent")); err != nil {
		t.Fatal(err)
	}
	bounded := "token must be a private bounded regular file"
	symlinks := "token path must not contain symlinks"
	for _, c := range []struct{ path, want string }{
		{write("group", token, 0o640), bounded},
		{write("large", strings.Repeat("k", 5000), 0o600), bounded},
		{dir, bounded},
		{write("short", "abc", 0o600), "invalid caller token"},
		{write("space", token[:20]+" "+token[20:], 0o600), "invalid caller token"},
		{filepath.Join(dir, "link"), symlinks},
		{filepath.Join(dir, "parent", "good"), symlinks},
	} {
		if _, err := readToken(c.path); err == nil || message(err) != c.want {
			t.Errorf("readToken(%s) error %v, want %q", filepath.Base(c.path), err, c.want)
		}
	}
}

func jwt(exp int64, serial int) string {
	part := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return part(`{"alg":"none"}`) + "." + part(fmt.Sprintf(`{"exp":%d,"n":%d}`, exp, serial)) + ".c2ln"
}

func TestGitHubOIDCRefreshesOnceAfter401(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var queries, runnerAuth, apiAuth []string
	h.tlsServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Host == "pipelines.actions.githubusercontent.com" {
			queries = append(queries, r.URL.RawQuery)
			runnerAuth = append(runnerAuth, r.Header.Get("Authorization"))
			fmt.Fprintf(w, `{"value":%q}`, jwt(h.now().Unix()+600, len(queries)))
			return
		}
		apiAuth = append(apiAuth, r.Header.Get("Authorization"))
		if r.URL.Path == "/v1/repo-builds/rh-1" && len(apiAuth) == 1 || r.URL.Path == "/v1/repo-builds/rh-2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"state":"queued"}`))
	}), "pipelines.actions.githubusercontent.com", "cuenca.test")
	h.vars["ACTIONS_ID_TOKEN_REQUEST_URL"] = "https://pipelines.actions.githubusercontent.com/token?api-version=2.0&b=%2F"
	h.vars["ACTIONS_ID_TOKEN_REQUEST_TOKEN"] = "runner-credential"
	args := []string{"--url", "https://cuenca.test", "--github-oidc", "--audience", "https://cuenca.test"}
	h.expect(0, append(args, "status", "rh-1")...)
	if len(queries) != 2 || len(apiAuth) != 2 || apiAuth[1] != "Bearer "+jwt(h.now().Unix()+600, 2) || apiAuth[0] == apiAuth[1] {
		t.Fatalf("token requests %v, API authorization %v", queries, apiAuth)
	}
	for i := range queries {
		if queries[i] != "api-version=2.0&b=%2F&audience=https%3A%2F%2Fcuenca.test" || runnerAuth[i] != "Bearer runner-credential" {
			t.Errorf("runner request %d: query %q, authorization %q", i, queries[i], runnerAuth[i])
		}
	}
	// A second 401 is final: one refresh, one retry.
	h.expect(4, append(args, "status", "rh-2")...)
	if h.stderr.String() != "cuenca-client: service answered HTTP 401\ncuenca-client: next: cuenca-client --url https://cuenca.test auth login\n" || len(apiAuth) != 4 {
		t.Errorf("stderr %q after %d API requests", h.stderr, len(apiAuth))
	}
	for _, endpoint := range []string{
		"https://evil.example.com/token",
		"https://pipelines.actions.githubusercontent.com/token?audience=other",
		"https://pipelines.actions.githubusercontent.com:8443/token",
		"http://pipelines.actions.githubusercontent.com/token",
	} {
		h.vars["ACTIONS_ID_TOKEN_REQUEST_URL"] = endpoint
		h.expect(4, append(args, "status", "rh-1")...)
		if h.stderr.String() != "cuenca-client: GitHub Actions OIDC endpoint is not allowed\n" {
			t.Errorf("%s: stderr %q", endpoint, h.stderr)
		}
	}
}

// The session commands take the session ID as the request ID, and
// submit-patch takes a session.
func TestParseSessionCommands(t *testing.T) {
	for _, c := range []struct {
		args    []string
		id      string
		session string
		ok      bool
	}{
		{[]string{"session", "open", "tauceti", "s-1"}, "s-1", "", true},
		{[]string{"session", "status", "s-1"}, "s-1", "", true},
		{[]string{"session", "close", "s-1"}, "s-1", "", true},
		{[]string{"session", "open", "s-1"}, "", "", false},
		{[]string{"session", "list"}, "", "", true},
		{[]string{"session", "stop", "s-1"}, "", "", false},
		{[]string{"submit-patch", "tauceti", "--session", "s-1"}, "", "s-1", true},
		{[]string{"submit-patch", "tauceti", "--session", "Not A Name"}, "", "", false},
	} {
		o, err := parse(c.args, func(string) string { return "" })
		if (err == nil) != c.ok {
			t.Errorf("%v: %v", c.args, err)
			continue
		}
		if err == nil && (o.requestID != c.id || o.session != c.session) {
			t.Errorf("%v: request %q session %q", c.args, o.requestID, o.session)
		}
	}
}
