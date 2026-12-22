// Package cacheoutbox performs the native cache outbox operations of one
// worker host for the cache service (the host role cache). It locates preserved
// archives, uploads frozen accepted bytes to short-lived signed URLs, and
// reclaims a build whose publication the head acknowledged.
//
// The host owner fixes the upload destination and the installation identity.
// A request selects only items in this host's own outbox; it cannot name a
// filesystem root, a command or another destination. The host holds no bucket
// credential: a signed URL authorizes exactly one object.
package cacheoutbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// ConfigVersion is the only supported upload policy format.
const ConfigVersion = 1

// Match the deployment file budget and the installer check in publisher_config.py.
const configLimit = 1 << 20

var (
	shaPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	// endpointPattern is a lowercase DNS name with at least two labels. The
	// owner fixes the exact authority of the bucket provider.
	endpointPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)
	bucketPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	scopePattern    = regexp.MustCompile(`^[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*$`)
	instancePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Destination is one allowed HTTPS authority and bucket.
type Destination struct {
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
}

// Config is the host owner's upload policy (deploy/host/publisher_config.py).
// It names destination fields and the installation identity, never credentials.
type Config struct {
	Version      int           `json:"version"`
	CacheKey     string        `json:"-"`
	Destinations []Destination `json:"destinations"`
	InstanceID   string        `json:"instance_id"`
}

// LoadConfig reads a root-owned policy whose path no other user can replace.
func LoadConfig(path string) (Config, error) {
	if err := trustedFile(path); err != nil {
		return Config{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("publisher configuration unavailable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, configLimit+1))
	if err != nil || len(data) > configLimit {
		return Config{}, fmt.Errorf("publisher configuration unavailable or too large")
	}
	return ParseConfig(data)
}

// ParseConfig accepts exactly the current policy fields.
func ParseConfig(data []byte) (Config, error) {
	var c Config
	if err := decodeExact(data, &c, []string{"version", "destinations", "instance_id"}); err != nil {
		return Config{}, fmt.Errorf("invalid publisher configuration: %w", err)
	}
	var nested struct {
		Destinations []json.RawMessage `json:"destinations"`
	}
	if err := json.Unmarshal(data, &nested); err != nil {
		return Config{}, err
	}
	for _, raw := range nested.Destinations {
		if err := decodeExact(raw, new(Destination), []string{"endpoint", "bucket"}); err != nil {
			return Config{}, fmt.Errorf("invalid publisher destination: %w", err)
		}
	}
	return c, c.Validate()
}

// Validate checks the fixed destination and the installation identity.
func (c Config) Validate() error {
	if c.Version != ConfigVersion || c.CacheKey != "" && !buildcontext.CacheKeyValid(c.CacheKey) {
		return fmt.Errorf("invalid publisher configuration version or environment")
	}
	if !validInstance(c.InstanceID) {
		return fmt.Errorf("publisher configuration needs the host installation identity")
	}
	if len(c.Destinations) == 0 {
		return fmt.Errorf("publisher needs at least one destination")
	}
	previous := ""
	locations := map[string]bool{}
	for _, destination := range c.Destinations {
		if _, err := destination.endpointHost(); err != nil {
			return err
		}
		if !bucketPattern.MatchString(destination.Bucket) {
			return fmt.Errorf("invalid fixed upload bucket")
		}
		key := destination.Endpoint + "\x00" + destination.Bucket
		if key <= previous {
			return fmt.Errorf("publisher destinations must be sorted and unique")
		}
		previous = key
		endpoint, _ := url.Parse(destination.Endpoint)
		port := endpoint.Port()
		if port == "" {
			port = "443"
		}
		location := strings.ToLower(endpoint.Hostname()) + ":" + port + "/" + destination.Bucket
		if locations[location] {
			return fmt.Errorf("publisher destinations must name distinct locations")
		}
		locations[location] = true
	}
	return nil
}

// endpointHost is the exact URL authority of this destination.
func (c Destination) endpointHost() (string, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u == nil {
		return "", fmt.Errorf("invalid fixed upload authority")
	}
	port, perr := strconv.Atoi(u.Port())
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") || len(u.Hostname()) > 253 || !endpointPattern.MatchString(u.Hostname()) ||
		(u.Port() != "" && (perr != nil || port < 1 || port > 65535 || strconv.Itoa(port) != u.Port())) {
		return "", fmt.Errorf("invalid fixed upload authority")
	}
	return u.Host, nil
}

func validScope(scope string) bool {
	if len(scope) > 200 || !scopePattern.MatchString(scope) {
		return false
	}
	for part := range strings.SplitSeq(scope, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validInstance(id string) bool {
	return instancePattern.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

// trustedFile requires root ownership and no group or other write access on
// the file and every parent directory.
func trustedFile(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("publisher configuration path must be absolute and clean")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("publisher configuration path unavailable")
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || info.Mode().Perm()&0022 != 0 ||
			(current == path && !info.Mode().IsRegular()) || (current != path && !info.IsDir()) {
			return fmt.Errorf("publisher configuration path is not trusted")
		}
		if current == filepath.Dir(current) {
			return nil
		}
	}
}

// decodeExact decodes one JSON object that has every required field, no
// unknown field and nothing after it.
func decodeExact(data []byte, value any, required []string, optional ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return fmt.Errorf("not a JSON object")
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing field %s", name)
		}
	}
	// encoding/json matches names case-insensitively; the exact key set does not.
	for name := range fields {
		if !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return fmt.Errorf("unknown field")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("invalid field")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("trailing data")
	}
	return nil
}
