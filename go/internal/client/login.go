package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// The patterns and bounds of the identity service (internal/identity).
var (
	tokenPattern    = regexp.MustCompile(`^cuenca_gh_[A-Za-z0-9_-]{43}$`)
	loginIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	userCodePattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9-]{3,15}$`)
	userIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	loginPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
)

const (
	ownerPrefix      = "github:user:"
	maxDeviceSeconds = 1800
	maxLoginSeconds  = 7*86400 + 300
	maxLoginFile     = 4096
	defaultRetry     = 10
	// expiryWarning is the time left at which a command warns that the
	// login ends soon.
	expiryWarning = time.Hour
)

// The login errors. Each one has the exit code 4. A text that names a
// command names --url when the origin is set.
func notLoggedIn(origin Origin) error {
	return failWith(exitLogin, `not logged in; run "`+command(origin, "auth", "login")+`"`)
}

func loginExpired(origin Origin) error {
	return failWith(exitLogin, `the GitHub login expired; run "`+command(origin, "auth", "login")+`"`)
}

func loginRejected(origin Origin) error {
	return failWith(exitLogin, `the GitHub login expired or was revoked; run "`+command(origin, "auth", "login")+`"`)
}

func loginInvalid(origin Origin) error {
	return failWith(exitLogin, `invalid login file; run "`+command(origin, "auth", "login")+`"`)
}

var (
	errLoginFile  = failWith(exitLogin, "the login file must be a private regular file of this user")
	errLoginDir   = failWith(exitLogin, "the login directory must be a private directory of this user")
	errLoginReply = invalidReply("invalid login response")
)

// login is the stored result of auth login for one origin.
type login struct {
	Version   int    `json:"version"`
	Origin    string `json:"origin"`
	Token     string `json:"token"`
	Scope     string `json:"scope"`
	ExpiresAt int64  `json:"expires_at"`
	Owner     string `json:"owner"`
	User      struct {
		ID    string `json:"id"`
		Login string `json:"login"`
	} `json:"user"`
}

// privateOwned reports an entry of the effective user with no group or other
// permission bits.
func privateOwned(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0o077 == 0
}

// loginPath is CONFIG/cuenca/logins/<sha256 of the origin>.json. The cuenca
// and logins directories must be private real directories; the
// configuration directory above them may be reached through symlinks.
func (e *env) loginPath(origin Origin, create bool) (string, error) {
	base, err := e.configDir()
	if err != nil || !filepath.IsAbs(base) {
		return "", failWith(exitLogin, "no user configuration directory for the login")
	}
	if create {
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", fail("cannot create the login directory")
		}
	}
	path := base
	for _, name := range []string{"cuenca", "logins"} {
		path = filepath.Join(path, name)
		if create {
			if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", fail("cannot create the login directory")
			}
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", notLoggedIn(origin)
		}
		if err != nil || !info.IsDir() || !privateOwned(info) {
			return "", errLoginDir
		}
	}
	sum := sha256.Sum256([]byte(origin.String()))
	return filepath.Join(path, hex.EncodeToString(sum[:])+".json"), nil
}

// loadLogin reads the login of origin. It does not check expiry.
func (e *env) loadLogin(origin Origin) (*login, string, error) {
	path, err := e.loginPath(origin, false)
	if err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, path, notLoggedIn(origin)
	}
	if err != nil {
		return nil, path, errLoginFile
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !privateOwned(info) || info.Size() > maxLoginFile {
		return nil, path, errLoginFile
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLoginFile+1))
	if err != nil || len(data) > maxLoginFile {
		return nil, path, errLoginFile
	}
	var l login
	// The stored origin must equal the requested one: a token never goes to
	// another origin, even through a copied file.
	if json.Unmarshal(data, &l) != nil || l.Version != 1 || l.Origin != origin.String() ||
		!tokenPattern.MatchString(l.Token) || l.Scope != "cli" {
		return nil, path, loginInvalid(origin)
	}
	return &l, path, nil
}

// activeLogin is the stored login of origin, if it has not expired.
func (e *env) activeLogin(origin Origin) (*login, error) {
	l, _, err := e.loadLogin(origin)
	if err != nil {
		return nil, err
	}
	if l.ExpiresAt <= e.now().Unix() {
		return nil, loginExpired(origin)
	}
	return l, nil
}

// warnExpiry prints a warning on stderr when less than expiryWarning of the
// login is left.
func (e *env) warnExpiry(origin Origin, l *login) {
	left := time.Duration(l.ExpiresAt-e.now().Unix()) * time.Second
	if left > 0 && left < expiryWarning {
		fmt.Fprintf(e.stderr, "cuenca-client: warning: the GitHub login expires in %s; run %q to renew it\n",
			spanText(left), command(origin, "auth", "login"))
	}
}

// spanText is a duration for a person: "10h41m", "42m".
func spanText(d time.Duration) string {
	minutes := int64(max(d, 0) / time.Minute)
	if minutes >= 60 {
		return fmt.Sprintf("%dh%02dm", minutes/60, minutes%60)
	}
	return fmt.Sprintf("%dm", minutes)
}

func clampInterval(n int64) int64 {
	return max(1, min(60, n))
}

// verificationURI accepts only a bare https://github.com URL.
func verificationURI(value string) bool {
	if !printable(value, 256) || strings.ContainsAny(value, "?#") {
		return false
	}
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil && u.Opaque == ""
}

// auth runs auth login, status or logout and returns the exit code.
func (c *cli) auth(ctx context.Context, action string) (int, error) {
	var err error
	switch action {
	case "login":
		err = c.login(ctx)
	case "status":
		err = c.loginStatus(ctx)
	default:
		err = c.logout(ctx)
	}
	return exitCode(err), err
}

// login runs the brokered device flow. The service keeps the GitHub device
// code; the client sees only its login ID and never opens a browser.
func (c *cli) login(ctx context.Context) error {
	public := c.api(nil, false)
	raw, err := public.call(ctx, "GET", "/v1/auth/config", nil)
	if err != nil {
		return err
	}
	config, err := decodeObject(raw, "invalid login response")
	if err != nil {
		return err
	}
	scopes, _ := config["scopes"].([]any)
	offered := false
	for _, scope := range scopes {
		offered = offered || scope == "cli"
	}
	if version, _ := integer(config["version"]); version != 1 || config["enabled"] != true || !offered {
		return fail("GitHub login is not enabled on this service")
	}
	path, err := c.env.loginPath(c.origin, true)
	if err != nil {
		return err
	}
	// Starts share a small service limit, so a refused start is not retried.
	raw, err = public.callOnce(ctx, "POST", "/v1/auth/device", map[string]any{"version": 1, "scope": "cli"})
	if status := httpStatus(err); status == 429 || status == 503 {
		var h *HTTPFailure
		errors.As(err, &h)
		wait := int64(defaultRetry)
		if h.retryAfter > 0 {
			wait = clampInterval(h.retryAfter)
		}
		return failWith(exitUnavailable, fmt.Sprintf("GitHub login is busy; try again in %d seconds", wait))
	}
	if err != nil {
		return err
	}
	start, err := decodeObject(raw, "invalid login response")
	if err != nil {
		return err
	}
	loginID, _ := start["login_id"].(string)
	code, _ := start["user_code"].(string)
	uri, _ := start["verification_uri"].(string)
	version, _ := integer(start["version"])
	expires, expiresOK := integer(start["expires_in"])
	interval, intervalOK := integer(start["interval"])
	if version != 1 || start["state"] != "pending" || !loginIDPattern.MatchString(loginID) ||
		!userCodePattern.MatchString(code) || !verificationURI(uri) ||
		!expiresOK || expires < 1 || expires > maxDeviceSeconds || !intervalOK {
		return errLoginReply
	}
	fmt.Fprintf(c.env.stderr, "Open %s and enter the code %s\nWaiting for approval; the code expires in %d seconds. Press Ctrl-C to stop.\n",
		uri, code, expires)
	again := `run "` + command(c.origin, "auth", "login") + `" again`
	deadline := c.env.now().Add(time.Duration(expires) * time.Second)
	wait := clampInterval(interval)
	for {
		if err := c.env.sleep(ctx, time.Duration(wait)*time.Second); err != nil {
			return err
		}
		if !c.env.now().Before(deadline) {
			return failWith(exitLogin, "the code expired; "+again)
		}
		raw, err := public.callOnce(ctx, "POST", "/v1/auth/device/poll", map[string]any{"version": 1, "login_id": loginID})
		if err != nil {
			var h *HTTPFailure
			switch {
			case errors.As(err, &h) && h.Status == 404:
				return failWith(exitLogin, "the login is no longer pending; "+again)
			case transient(err):
				// A passing failure: poll again until the code expires.
				if errors.As(err, &h) && h.retryAfter > 0 {
					wait = clampInterval(h.retryAfter)
				}
				continue
			}
			return err
		}
		reply, err := decodeObject(raw, "invalid login response")
		if err != nil {
			return err
		}
		if version, _ := integer(reply["version"]); version != 1 {
			return errLoginReply
		}
		switch reply["state"] {
		case "pending":
			if n, ok := integer(reply["interval"]); ok {
				wait = clampInterval(n)
			}
		case "complete":
			return c.finishLogin(reply, path)
		case "denied":
			return failWith(exitLogin, "login denied: GitHub refused it or this account is not allowed")
		case "expired":
			return failWith(exitLogin, "the code expired; "+again)
		case "failed":
			return failWith(exitLogin, "the login failed; "+again)
		default:
			return errLoginReply
		}
	}
}

func (c *cli) finishLogin(reply map[string]any, path string) error {
	token, _ := reply["token"].(string)
	scope, _ := reply["scope"].(string)
	owner, _ := reply["owner"].(string)
	user := objectAt(reply, "user")
	id, _ := user["id"].(string)
	name, _ := user["login"].(string)
	expires, ok := integer(reply["expires_at"])
	now := c.env.now().Unix()
	// Never store a dashboard login or a token of another shape.
	if reply["token_type"] != "Bearer" || scope != "cli" || !tokenPattern.MatchString(token) ||
		!userIDPattern.MatchString(id) || !loginPattern.MatchString(name) || owner != ownerPrefix+id ||
		!ok || expires <= now || expires > now+maxLoginSeconds {
		return errLoginReply
	}
	l := login{Version: 1, Origin: c.origin.String(), Token: token, Scope: scope, ExpiresAt: expires, Owner: owner}
	l.User.ID, l.User.Login = id, name
	data, err := canonical(l)
	if err != nil {
		return errLoginReply
	}
	if err := writeAtomic(path, append(data, '\n'), ".login-"); err != nil {
		return fail("cannot store the login")
	}
	fmt.Fprintf(c.env.stderr, "Logged in as %s; the login expires in %s.\n",
		name, spanText(time.Duration(expires-now)*time.Second))
	return nil
}

// loginStatus prints the service's view of the login on stdout, with
// expires_in_seconds, and one line for a person on stderr.
func (c *cli) loginStatus(ctx context.Context) error {
	l, err := c.env.activeLogin(c.origin)
	if err != nil {
		return err
	}
	raw, err := c.api(staticToken(l.Token), true).call(ctx, "GET", "/v1/auth/session", nil)
	if err != nil {
		return err
	}
	reply, err := decodeObject(raw, "invalid login response")
	if err != nil {
		return err
	}
	if version, _ := integer(reply["version"]); version != 1 {
		return errLoginReply
	}
	expires, ok := integer(reply["expires_at"])
	if !ok {
		expires = l.ExpiresAt
	}
	left := max(expires-c.env.now().Unix(), 0)
	// The reply is an object: add the field before its last brace, so that
	// the service's key order stays.
	body := bytes.TrimSpace(raw)
	body = append(body[:len(body)-1:len(body)-1], fmt.Sprintf(`,"expires_in_seconds":%d}`, left)...)
	if err := printRaw(c.env.stdout, body); err != nil {
		return err
	}
	name := l.User.Login
	if login, ok := objectAt(reply, "user")["login"].(string); ok && loginPattern.MatchString(login) {
		name = login
	}
	fmt.Fprintf(c.env.stderr, "Logged in as %s; the login expires in %s\n", name, spanText(time.Duration(left)*time.Second))
	return nil
}

// logout revokes the login at the service, then deletes the file. If the
// service cannot confirm the revocation, the file stays for a retry.
func (c *cli) logout(ctx context.Context) error {
	l, path, err := c.env.loadLogin(c.origin)
	if exitCode(err) == exitLogin && strings.HasPrefix(message(err), "not logged in") {
		fmt.Fprintln(c.env.stderr, "Not logged in.")
		return nil
	}
	if err != nil {
		return err
	}
	if l.ExpiresAt > c.env.now().Unix() {
		_, err := c.api(staticToken(l.Token), true).call(ctx, "POST", "/v1/auth/logout", nil)
		if err != nil && exitCode(err) != exitLogin {
			return note(err, "; the login is kept", command(c.origin, "auth", "logout"))
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail("cannot remove the login file")
	}
	fmt.Fprintln(c.env.stderr, "Logged out.")
	return nil
}
