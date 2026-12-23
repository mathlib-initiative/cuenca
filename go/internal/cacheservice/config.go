// Package cacheservice is the cache service: the one owner of accepted
// native artifact availability, upload grants, completion, revision maps,
// the accepted-map selection of the installed profiles, the private read
// gateway, client cache exports and publication cleanup.
//
// It holds the bucket credential. It runs no compiler, schedules no request
// and reads no build host file: the controller gives it finalizations and
// their evidence, and host APIs describe and upload accepted artifacts.
package cacheservice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// ConfigVersion is the only supported configuration format.
const ConfigVersion = 2

var (
	namePattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	projectPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	scopePattern      = regexp.MustCompile(`^[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*$`)
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	instancePattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	rfc1918           = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}
)

// Config is the cache service configuration (cache.json). It holds no
// secret; every key and credential is in a file of its own.
type Config struct {
	Version int `json:"version"`
	// Listen is the read gateway address, which installed profiles pin
	// through their reader configuration; AllowCIDR is the private network
	// that may call it.
	Listen    string `json:"listen"`
	AllowCIDR string `json:"allow_cidr"`
	// Stores are named S3 destinations. Each project selects one.
	Stores map[string]StoreConfig `json:"stores"`
	// BuildRecordsStore keeps controller telemetry in a private store.
	BuildRecordsStore string `json:"build_records_store"`
	// State is this service's private state directory.
	State string `json:"state"`
	// Profiles is the installed native profile catalog, at the container
	// path that the profiles name (/config/native-lake-cache).
	Profiles string `json:"profiles"`
	// Identity is the cache service's key and certificate. The service
	// calls the controller and the hosts with it (role cache there), and
	// the export listener presents it.
	Identity servicetls.IdentityFiles `json:"identity"`
	// ExportListen is the loopback address of the export API, which serves
	// mutual TLS to the role controller only. ExportTrust is its trust file.
	ExportListen string `json:"export_listen"`
	ExportTrust  string `json:"export_trust"`
	// Controller is the controller's private API and its certificate.
	Controller Endpoint `json:"controller"`
	// Toolchains are the pinned toolchains of the heads, each with its
	// archive digest and cache key.
	Toolchains buildcontext.ToolchainTable `json:"toolchains"`
	Platform   string                      `json:"platform"`
	// Heads are the enrolled hosts that run native attempts and hold their
	// retained outputs. It may be empty.
	Heads []string `json:"heads"`
	// Hosts are the enrolled host APIs with their certificates.
	Hosts map[string]Host `json:"hosts"`
	// Projects are the native cache projects: their scope and revision policy.
	Projects map[string]Project `json:"projects"`
}

// Endpoint is an HTTPS API and the certificate (PEM) of its service.
type Endpoint struct {
	URL         string `json:"url"`
	Certificate string `json:"certificate"`
}

// IsHead reports whether an enrolled host is one of the heads.
func (c Config) IsHead(name string) bool { return slices.Contains(c.Heads, name) }

// Host is one enrolled host API, the certificate (PEM) of its host service
// and its installation identity.
type Host struct {
	URL         string `json:"url"`
	Certificate string `json:"certificate"`
	InstanceID  string `json:"instance_id"`
}

// StoreConfig is one S3 destination. Stores may share a credentials file.
type StoreConfig struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket"`
	CredentialsFile string `json:"credentials_file"`
	// Public enables public cache headers and requires revision maps.
	Public bool `json:"public,omitempty"`
}

// Project is one native cache project.
type Project struct {
	Store string `json:"store"`
	// Scope is the object scope: artifacts/<scope>/<hash>.art.
	Scope string `json:"scope"`
	// RevisionMaps publishes
	// revisions/<scope>[/pt/<platform>]/tc/<toolchain>/<commit>.jsonl for a request
	// with a commit; the scope is then OWNER/REPO.
	RevisionMaps bool `json:"revision_maps,omitempty"`
	// PlatformIndependent leaves the platform out of the revision key.
	PlatformIndependent bool `json:"platform_independent,omitempty"`
}

// Credentials is the explicit bucket key pair.
type Credentials struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// MaxConfigBytes bounds the configuration file. The file holds the
// certificate of each host inline (about 10 KiB for ML-DSA-87).
const MaxConfigBytes = 8 << 20

// LoadConfig reads and validates a configuration file.
func LoadConfig(path string) (Config, error) {
	data, err := readOwned(path, MaxConfigBytes, false)
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := buildcontext.Decode(bytes.NewReader(data), &c); err != nil {
		return Config{}, fmt.Errorf("cache service configuration: %w", err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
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

func private4(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	for _, p := range rfc1918 {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// privateURL checks an http(s) URL of a loopback or RFC 1918 IPv4 address
// with an explicit port and no path, user, query or fragment.
func privateURL(raw string, scheme ...string) error {
	u, err := url.Parse(raw)
	if err != nil || !slices.Contains(scheme, u.Scheme) || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Port() == "" {
		return fmt.Errorf("%q must be a private URL with an explicit port", raw)
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || addr.String() != u.Hostname() || !(addr.IsLoopback() || private4(addr)) {
		return fmt.Errorf("%q must name a loopback or RFC 1918 address", raw)
	}
	return nil
}

// Validate checks the configuration without reading the files it names.
func (c Config) Validate() error {
	if c.Version != ConfigVersion {
		return fmt.Errorf("cache service configuration version must be %d", ConfigVersion)
	}
	host, port, err := net.SplitHostPort(c.Listen)
	listen, aerr := netip.ParseAddr(host)
	network, nerr := netip.ParsePrefix(c.AllowCIDR)
	number, perr := strconv.Atoi(port)
	if err != nil || aerr != nil || nerr != nil || perr != nil || !private4(listen) || !network.Addr().Is4() ||
		!private4(network.Addr()) || !network.Contains(listen) || number < 1024 || number > 65535 {
		return fmt.Errorf("the read gateway must listen on a private IPv4 address inside allow_cidr")
	}
	if len(c.Stores) == 0 {
		return fmt.Errorf("the cache service needs at least one store")
	}
	destinations := map[string]bool{}
	for name, store := range c.Stores {
		if !projectPattern.MatchString(name) || !objectstore.ValidBucket(store.Bucket) || !cleanAbsolute(store.CredentialsFile) {
			return fmt.Errorf("invalid cache store %q", name)
		}
		if !objectstore.ValidRegion(store.Region) {
			return fmt.Errorf("store %q: invalid signing region", name)
		}
		if err := objectstore.ValidEndpoint(store.Endpoint); err != nil {
			return fmt.Errorf("store %q: %w", name, err)
		}
		endpoint, _ := url.Parse(store.Endpoint)
		port := endpoint.Port()
		if port == "" {
			port = "443"
		} else {
			number, err := strconv.Atoi(port)
			if err != nil || number < 1 || number > 65535 {
				return fmt.Errorf("store %q: invalid endpoint port", name)
			}
			port = strconv.Itoa(number)
		}
		destination := net.JoinHostPort(strings.ToLower(endpoint.Hostname()), port) + "/" + store.Bucket
		if destinations[destination] {
			return fmt.Errorf("stores must have distinct endpoints and buckets")
		}
		destinations[destination] = true
	}
	if store, ok := c.Stores[c.BuildRecordsStore]; !ok || store.Public {
		return fmt.Errorf("build_records_store must name a private store")
	}
	for _, path := range []string{c.State, c.Profiles, c.Identity.Key, c.Identity.Certificate, c.ExportTrust} {
		if !cleanAbsolute(path) {
			return fmt.Errorf("cache service paths must be absolute and clean")
		}
	}
	if export, err := netip.ParseAddrPort(c.ExportListen); err != nil || !export.Addr().IsLoopback() || export.Port() < 1024 {
		return fmt.Errorf("the export API must listen on a loopback address with a port from 1024")
	}
	if err := privateURL(c.Controller.URL, "https"); err != nil {
		return fmt.Errorf("controller: %w", err)
	}
	if err := c.Toolchains.Validate(false); err != nil {
		return err
	}
	if !printable(c.Platform, 200) {
		return fmt.Errorf("invalid platform")
	}
	if len(c.Hosts) == 0 {
		return fmt.Errorf("the cache service needs at least one enrolled host")
	}
	if c.Heads == nil {
		return fmt.Errorf("heads must be a list; it may be empty")
	}
	for i, name := range c.Heads {
		if _, ok := c.Hosts[name]; !ok || slices.Contains(c.Heads[:i], name) {
			return fmt.Errorf("head %q must be an enrolled host, named once", name)
		}
	}
	for name, h := range c.Hosts {
		if !namePattern.MatchString(name) || !validInstance(h.InstanceID) {
			return fmt.Errorf("invalid enrolled host %q", name)
		}
		if err := privateURL(h.URL, "https"); err != nil || !strings.HasSuffix(strings.TrimSuffix(h.URL, "/"), ":8090") {
			return fmt.Errorf("host %q: the host API must use HTTPS, a private address and port 8090", name)
		}
	}
	if len(c.Projects) == 0 {
		return fmt.Errorf("the cache service needs at least one project")
	}
	scopes := map[string]string{}
	for name, p := range c.Projects {
		if !projectPattern.MatchString(name) || !validScope(p.Scope) {
			return fmt.Errorf("invalid cache project %q", name)
		}
		store, ok := c.Stores[p.Store]
		if !ok {
			return fmt.Errorf("project %q: store must name a configured store", name)
		}
		if store.Public && !p.RevisionMaps {
			return fmt.Errorf("project %q: a public store needs revision_maps", name)
		}
		if p.RevisionMaps && !repositoryPattern.MatchString(p.Scope) {
			return fmt.Errorf("project %q: revision maps need the OWNER/REPO scope", name)
		}
		if p.PlatformIndependent && !p.RevisionMaps {
			return fmt.Errorf("project %q: platform_independent applies only to revision maps", name)
		}
		key := strings.ToLower(p.Scope)
		if other, taken := scopes[key]; taken && c.Projects[other] != p {
			return fmt.Errorf("projects %q and %q need identical scope, store and revision settings", other, name)
		}
		scopes[key] = name
	}
	return nil
}

func printable(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func validInstance(id string) bool {
	return instancePattern.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

// readOwned reads a regular file of this user of at most limit bytes, without
// following a link. A secret must have no group or other permission; any
// other file must not be writable by group or others.
func readOwned(path string, limit int64, secret bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%s unavailable", filepath.Base(path))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	forbidden := os.FileMode(0o022)
	if secret {
		forbidden = 0o077
	}
	if !ok || !info.Mode().IsRegular() || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&forbidden != 0 || info.Size() > limit {
		return nil, fmt.Errorf("%s must be a bounded regular file of this user without group or other access", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("%s unavailable", filepath.Base(path))
	}
	return data, nil
}

// ReadCredentials reads the private bucket key pair.
func ReadCredentials(path string) (Credentials, error) {
	data, err := readOwned(path, 16384, true)
	if err != nil {
		return Credentials{}, err
	}
	var c Credentials
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil || !credentialPart(c.AccessKey) || !credentialPart(c.SecretKey) {
		return Credentials{}, fmt.Errorf("invalid bucket credentials")
	}
	return c, nil
}

func credentialPart(s string) bool {
	return s != "" && len(s) <= 1024 && strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 || r == ':' }) < 0
}
