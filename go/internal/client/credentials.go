package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// tokenFile reads a private caller token at each request.
type tokenFile string

func (p tokenFile) token(context.Context) (string, error) {
	return readToken(string(p))
}

func (tokenFile) invalidate() bool {
	return false
}

const maxTokenFile = 4096

// readToken accepts a private regular file with no symlink in its path. Its
// errors have the exit code 4, as a missing login.
//
// An ancestor can still change between the walk and the open; closing that
// gap needs openat, which syscall does not export on darwin.
func readToken(path string) (string, error) {
	unreadable := failWith(exitLogin, "token file is unreadable")
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", unreadable
	}
	current := string(filepath.Separator)
	for part := range strings.SplitSeq(abs, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", unreadable
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", failWith(exitLogin, "token path must not contain symlinks")
		}
	}
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return "", failWith(exitLogin, "token path must not contain symlinks")
		}
		return "", unreadable
	}
	defer f.Close()
	bounded := failWith(exitLogin, "token must be a private bounded regular file")
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxTokenFile {
		return "", bounded
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return "", unreadable
	}
	if len(data) > maxTokenFile {
		return "", bounded
	}
	token := bytes.TrimSpace(data)
	if len(token) < 32 || !printable(string(token), maxTokenFile) {
		return "", failWith(exitLogin, "invalid caller token")
	}
	return string(token), nil
}

// printable reports 1 to max bytes, all visible ASCII.
func printable(s string, max int) bool {
	if len(s) < 1 || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

const (
	maxOIDCToken    = 16384
	maxOIDCResponse = 32768
	maxOIDCFields   = 32
)

var (
	runnerHost = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.actions\.githubusercontent\.com$`)
	jwtPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	errOIDC    = &Failure{msg: "GitHub Actions OIDC token refresh failed", network: true}
)

// oidcSupplier refreshes GitHub.com Actions identity tokens. The JWT expiry is
// a refresh hint, not authentication; the service verifies the signature. The
// runner credential goes to the runner endpoint only, with no proxy.
type oidcSupplier struct {
	host, target, credential string
	client                   *http.Client
	now                      func() time.Time

	mu        sync.Mutex
	value     string
	refreshAt time.Time
}

func newOIDC(audience string, e *env) (*oidcSupplier, error) {
	raw := e.getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	credential := e.getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if !printable(audience, 512) || !printable(raw, 8192) || !printable(credential, maxOIDCToken) {
		return nil, failWith(exitLogin, "GitHub Actions OIDC environment is unavailable or invalid")
	}
	notAllowed := failWith(exitLogin, "GitHub Actions OIDC endpoint is not allowed")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || strings.Contains(raw, "#") {
		return nil, notAllowed
	}
	host := strings.ToLower(u.Hostname())
	path := u.EscapedPath()
	if !runnerHost.MatchString(host) || (u.Port() != "" && u.Port() != "443") || !strings.HasPrefix(path, "/") {
		return nil, notAllowed
	}
	// Keep the runner's query as sent and append the audience; re-encoding
	// could reorder or change it.
	query := u.RawQuery
	if strings.Count(query, "&")+1 > maxOIDCFields {
		return nil, notAllowed
	}
	for part := range strings.SplitSeq(query, "&") {
		if part == "" {
			continue
		}
		key, _, _ := strings.Cut(part, "=")
		name, err := url.QueryUnescape(key)
		if err != nil || name == "audience" {
			return nil, notAllowed
		}
	}
	if query != "" {
		query += "&"
	}
	query += "audience=" + url.QueryEscape(audience)
	return &oidcSupplier{host: host, target: path + "?" + query, credential: credential,
		client: e.httpClient(nil, false), now: e.now}, nil
}

func (s *oidcSupplier) invalidate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value, s.refreshAt = "", time.Time{}
	return true
}

func (s *oidcSupplier) token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value != "" && s.now().Before(s.refreshAt) {
		return s.value, nil
	}
	value, expiry, err := s.request(ctx)
	if err != nil {
		return "", errOIDC
	}
	s.value = value
	s.refreshAt = time.Unix(expiry-60, 0)
	if later := s.now().Add(240 * time.Second); later.Before(s.refreshAt) {
		s.refreshAt = later
	}
	return value, nil
}

func (s *oidcSupplier) request(ctx context.Context) (string, int64, error) {
	invalid := errors.New("invalid")
	ctx, cancel := context.WithTimeout(ctx, oidcTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+s.host+s.target, nil)
	if err != nil {
		return "", 0, invalid
	}
	req.Header.Set("Authorization", "Bearer "+s.credential)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return "", 0, invalid
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxOIDCResponse {
		return "", 0, invalid
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOIDCResponse+1))
	if err != nil || len(data) > maxOIDCResponse || (resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength) {
		return "", 0, invalid
	}
	reply, err := decodeObject(data, "")
	if err != nil {
		return "", 0, invalid
	}
	value, _ := reply["value"].(string)
	if len(value) > maxOIDCToken || !jwtPattern.MatchString(value) {
		return "", 0, invalid
	}
	// Decode only the bounded payload to decide when to ask GitHub again.
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(value, ".")[1])
	if err != nil {
		return "", 0, invalid
	}
	claims, err := decodeObject(payload, "")
	if err != nil {
		return "", 0, invalid
	}
	expiry, ok := integer(claims["exp"])
	if !ok || expiry <= s.now().Unix() {
		return "", 0, invalid
	}
	return value, expiry, nil
}
