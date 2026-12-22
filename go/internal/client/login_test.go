package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	testLoginID = strings.Repeat("L", 43)
	testToken   = "cuenca_gh_" + strings.Repeat("T", 43)
)

// authServer is a fake service with the /v1/auth route contract (go/docs/AUTH.md).
type authServer struct {
	*httptest.Server
	mu        sync.Mutex
	device    func(http.ResponseWriter)
	polls     []func(http.ResponseWriter)
	logout    []int
	requests  []string
	auth      []string
	pollCount int
}

func newAuthServer(t *testing.T) *authServer {
	s := &authServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		s.requests = append(s.requests, r.Method+" "+r.URL.Path)
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		jsonBody := func(want string) bool {
			if r.Header.Get("Content-Type") != "application/json" || r.ContentLength != int64(len(body)) ||
				string(body) != want || r.Header.Get("Authorization") != "" {
				t.Errorf("%s: body %q, headers %v", r.URL.Path, body, r.Header)
				return false
			}
			return true
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/auth/config":
			w.Write([]byte(`{"version":1,"provider":"github","enabled":true,"client_id":"Iv23","scopes":["cli"]}`))
		case "POST /v1/auth/device":
			if jsonBody(`{"scope":"cli","version":1}`) {
				s.device(w)
			}
		case "POST /v1/auth/device/poll":
			if jsonBody(`{"login_id":"` + testLoginID + `","version":1}`) {
				s.polls[s.pollCount](w)
				s.pollCount++
			}
		case "GET /v1/auth/session":
			if r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"version":1,"provider":"github","scope":"cli","owner":"github:user:583231",` +
				`"user":{"id":"583231","login":"octocat"},"projects":["rh"],"dashboard":false,"expires_at":1800043200}`))
		case "POST /v1/auth/logout":
			if r.ContentLength > 0 {
				t.Errorf("logout sent a body")
			}
			status := s.logout[0]
			s.logout = s.logout[1:]
			w.WriteHeader(status)
			w.Write([]byte(`{"version":1,"state":"logged_out"}`))
		default:
			if r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"state":"queued"}`))
		}
	}))
	t.Cleanup(s.Server.Close)
	s.device = func(w http.ResponseWriter) {
		fmt.Fprintf(w, `{"version":1,"state":"pending","login_id":%q,"user_code":"WDJB-MJHT",`+
			`"verification_uri":"https://github.com/login/device","expires_in":900,"interval":5}`, testLoginID)
	}
	return s
}

func complete(expires int64, scope string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		fmt.Fprintf(w, `{"version":1,"state":"complete","token_type":"Bearer","token":%q,"scope":%q,"expires_at":%d,`+
			`"owner":"github:user:583231","user":{"id":"583231","login":"octocat"}}`, testToken, scope, expires)
	}
}

func reply(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func (h *harness) loginFile(origin string) string {
	sum := sha256.Sum256([]byte(origin))
	return filepath.Join(h.dir, "config", "cuenca", "logins", hex.EncodeToString(sum[:])+".json")
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestLoginStoresAnOriginBoundLogin(t *testing.T) {
	h := newHarness(t)
	server := newAuthServer(t)
	expires := h.now().Unix() + 43200
	server.polls = []func(http.ResponseWriter){
		reply(200, `{"version":1,"state":"pending","interval":7,"expires_in":880}`),
		reply(503, `{"version":1,"error":"GitHub login is temporarily unavailable","interval":10}`),
		// A passing failure of a tunnel does not stop the login.
		reply(502, `<html>Bad gateway</html>`),
		complete(expires, "cli"),
	}
	start := h.now()
	h.expect(0, "--url", server.URL, "auth", "login")
	if !strings.Contains(h.stderr.String(), "https://github.com/login/device") || !strings.Contains(h.stderr.String(), "WDJB-MJHT") ||
		!strings.Contains(h.stderr.String(), "Press Ctrl-C to stop.\n") ||
		strings.Contains(h.stderr.String(), testToken) || strings.Contains(h.stdout.String(), testToken) {
		t.Errorf("login output %q %q", h.stdout, h.stderr)
	}
	if waited := h.now().Sub(start).Seconds(); waited != 5+7+10+10 {
		t.Errorf("login waited %v seconds", waited)
	}
	path := h.loginFile(server.URL)
	if mode(t, path) != 0o600 || mode(t, filepath.Dir(path)) != 0o700 || mode(t, filepath.Dir(filepath.Dir(path))) != 0o700 {
		t.Errorf("login modes %v %v", mode(t, path), mode(t, filepath.Dir(path)))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"expires_at":%d,"origin":%q,"owner":"github:user:583231","scope":"cli","token":%q,`+
		`"user":{"id":"583231","login":"octocat"},"version":1}`+"\n", expires, server.URL, testToken)
	if string(data) != want {
		t.Errorf("login file %s", data)
	}

	// Build commands use the login without a credential flag.
	h.expect(0, "--url", server.URL, "status", "rh-1")
	if last := server.auth[len(server.auth)-1]; last != "Bearer "+testToken {
		t.Errorf("status authorization %q", last)
	}
	h.expect(0, "--url", server.URL, "auth", "status")
	var status map[string]any
	if json.Unmarshal(h.stdout.Bytes(), &status) != nil || status["owner"] != "github:user:583231" ||
		status["expires_in_seconds"] != float64(1800043200-h.now().Unix()) {
		t.Errorf("auth status output %q", h.stdout)
	}
	if h.stderr.String() != "Logged in as octocat; the login expires in 11h59m\n" {
		t.Errorf("auth status stderr %q", h.stderr)
	}
	h.expect(2, "--url", server.URL, "submit", "rh", "abc123", "--request-id", "rh-2")

	// A login is bound to its origin, even through a copied file.
	other := newAuthServer(t)
	h.expect(4, "--url", other.URL, "status", "rh-1")
	if h.stderr.String() != `cuenca-client: not logged in; run "cuenca-client --url `+other.URL+` auth login"`+"\n" {
		t.Errorf("other origin stderr %q", h.stderr)
	}
	if err := os.WriteFile(h.loginFile(other.URL), data, 0o600); err != nil {
		t.Fatal(err)
	}
	h.expect(4, "--url", other.URL, "status", "rh-1")
	if !strings.HasPrefix(h.stderr.String(), "cuenca-client: invalid login file; run") || len(other.requests) != 0 {
		t.Errorf("copied login stderr %q, requests %v", h.stderr, other.requests)
	}

	// Logout keeps the file until the service confirms the revocation.
	server.logout = []int{400, 200}
	h.expect(7, "--url", server.URL, "auth", "logout")
	if _, err := os.Stat(path); err != nil {
		t.Errorf("a refused logout removed the login: %v", err)
	}
	h.expect(0, "--url", server.URL, "auth", "logout")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("logout kept the login: %v", err)
	}
	h.expect(4, "--url", server.URL, "auth", "status")
}

func TestLoginRefusals(t *testing.T) {
	busy := func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		reply(429, `{"version":1,"error":"too many login requests","interval":7}`)(w)
	}
	foreign := func(w http.ResponseWriter) {
		fmt.Fprintf(w, `{"version":1,"state":"pending","login_id":%q,"user_code":"WDJB-MJHT",`+
			`"verification_uri":"https://github.com.evil.example/login/device","expires_in":900,"interval":5}`, testLoginID)
	}
	for _, c := range []struct {
		name   string
		device func(http.ResponseWriter)
		poll   func(http.ResponseWriter)
		want   string
		code   int
	}{
		{name: "busy start", device: busy, want: "GitHub login is busy; try again in 7 seconds", code: 5},
		{name: "foreign verification URI", device: foreign, want: "invalid login response", code: 5},
		{name: "dashboard scope", poll: complete(1_800_043_200, "dashboard"), want: "invalid login response", code: 5},
		{name: "denied", poll: reply(200, `{"version":1,"state":"denied"}`),
			want: "login denied: GitHub refused it or this account is not allowed", code: 4},
		{name: "unknown login", poll: reply(404, `{"version":1,"error":"unknown login"}`),
			want: `the login is no longer pending; run "cuenca-client --url URL auth login" again`, code: 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			server := newAuthServer(t)
			if c.device != nil {
				server.device = c.device
			}
			server.polls = []func(http.ResponseWriter){c.poll}
			h.expect(c.code, "--url", server.URL, "auth", "login")
			want := strings.ReplaceAll(c.want, "URL", server.URL)
			if h.stderr.String() != "cuenca-client: "+want+"\n" && !strings.HasSuffix(h.stderr.String(), "\ncuenca-client: "+want+"\n") {
				t.Errorf("stderr %q", h.stderr)
			}
			if strings.Contains(h.stderr.String(), "evil") {
				t.Errorf("printed an unvalidated verification URI")
			}
			if c.device != nil && server.pollCount != 0 {
				t.Errorf("polled after a refused start")
			}
			if starts := strings.Count(strings.Join(server.requests, "\n"), "POST /v1/auth/device\n"); starts > 1 {
				t.Errorf("%d login starts", starts)
			}
			if _, err := os.Stat(h.loginFile(server.URL)); !os.IsNotExist(err) {
				t.Errorf("a refused login stored a login")
			}
		})
	}
}

func TestLoginChecksBeforeUse(t *testing.T) {
	h := newHarness(t)
	server := newAuthServer(t)
	origin, _ := parseOrigin(server.URL)
	path, err := h.env.loginPath(origin, true)
	if err != nil {
		t.Fatal(err)
	}
	store := func(token string, expires int64, perm os.FileMode) {
		data := fmt.Sprintf(`{"version":1,"origin":%q,"token":%q,"scope":"cli","expires_at":%d,`+
			`"owner":"github:user:1","user":{"id":"1","login":"a"}}`, server.URL, token, expires)
		if err := os.WriteFile(path, []byte(data), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
	}
	login := `"cuenca-client --url ` + server.URL + ` auth login"`
	store(testToken, h.now().Unix()-1, 0o600)
	h.expect(4, "--url", server.URL, "status", "rh-1")
	if h.stderr.String() != "cuenca-client: the GitHub login expired; run "+login+"\n" {
		t.Errorf("expired login stderr %q", h.stderr)
	}
	store(testToken, h.now().Unix()+600, 0o644)
	h.expect(4, "--url", server.URL, "status", "rh-1")
	if h.stderr.String() != "cuenca-client: the login file must be a private regular file of this user\n" {
		t.Errorf("readable login stderr %q", h.stderr)
	}
	if len(server.requests) != 0 {
		t.Fatalf("requests with an unusable login: %v", server.requests)
	}
	// A warning when less than one hour is left, and none with more.
	for _, c := range []struct {
		left int64
		warn string
	}{{61 * 60, ""}, {59 * 60, "cuenca-client: warning: the GitHub login expires in 59m; run " + login + " to renew it\n"}} {
		store(testToken, h.now().Unix()+c.left, 0o600)
		h.expect(0, "--url", server.URL, "status", "rh-1")
		if h.stderr.String() != c.warn {
			t.Errorf("%d s left: stderr %q", c.left, h.stderr)
		}
	}
	// A revoked login gets a fixed message and no retry.
	store("cuenca_gh_"+strings.Repeat("R", 43), h.now().Unix()+7200, 0o600)
	requests := len(server.requests)
	h.expect(4, "--url", server.URL, "status", "rh-1")
	if h.stderr.String() != "cuenca-client: the GitHub login expired or was revoked; run "+login+"\n" || len(server.requests) != requests+1 {
		t.Errorf("revoked login stderr %q, requests %v", h.stderr, server.requests)
	}
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	h.expect(4, "--url", server.URL, "status", "rh-1")
	if h.stderr.String() != "cuenca-client: the login directory must be a private directory of this user\n" {
		t.Errorf("shared directory stderr %q", h.stderr)
	}
	h.expect(4, "--url", server.URL, "auth", "status")
}
