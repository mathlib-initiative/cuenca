package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

const (
	mapSchema    = lakemap.Schema
	maxArtifacts = 500_000
	batchSize    = 16
	maxGrantURL  = 8192
	maxGrantLife = 300
	spaceReserve = 64 << 20
)

var (
	shaPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	objectRetry = map[int]bool{403: true, 408: true, 429: true, 500: true, 502: true, 503: true, 504: true}
	// renewWait is the pause before one renewed-grant retry.
	renewWait = 500 * time.Millisecond
)

// cacheOrigins is the set of allowed object-download origins, as host:port.
type cacheOrigins map[string]bool

func parseCacheOrigins(values []string) (cacheOrigins, error) {
	origins := cacheOrigins{}
	for _, value := range values {
		o, ok := parseOrigin(value)
		if !ok || o.Scheme != "https" {
			return nil, fail("cache origins must be explicit HTTPS origins")
		}
		origins[net.JoinHostPort(o.Hostname, strconv.Itoa(o.port()))] = true
	}
	return origins, nil
}

// check parses a grant URL once; the request uses this parsed URL.
func (o cacheOrigins) check(raw string) (*url.URL, error) {
	notConfigured := fail("cache grant origin is not configured; supply --cache-origin")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, notConfigured
	}
	port := 443
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			return nil, notConfigured
		}
	}
	if !o[net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.Itoa(port))] {
		return nil, notConfigured
	}
	return u, nil
}

type grant struct {
	name, lakeHash, sha256, url string
	bytes                       int64
}

// downloadCache downloads the complete accepted private map and its
// referenced artifacts, and checks each one against the accepted map.
func (c *cli) downloadCache(ctx context.Context, a *api, base, destination, expectedDigest, expectedRequest string) (object, error) {
	raw, err := a.call(ctx, "GET", base, nil)
	if err != nil {
		return nil, err
	}
	invalid := fail("invalid native cache export metadata")
	metadata, err := decodeObject(raw, "invalid native cache export metadata")
	if err != nil {
		return nil, err
	}
	digest, _ := metadata["accepted_map_sha256"].(string)
	version, versionOK := integer(metadata["version"])
	mapBytes, mapOK := integer(metadata["map_bytes"])
	count, countOK := integer(metadata["artifact_count"])
	if !versionOK || version != 1 || metadata["private_cache_only"] != true || !shaPattern.MatchString(digest) ||
		metadata["map_schema"] != mapSchema || !mapOK || mapBytes <= 0 || mapBytes > maxMap ||
		!countOK || count < 0 || count > maxArtifacts {
		return nil, invalid
	}
	if digest != expectedDigest || metadata["request_id"] != expectedRequest {
		return nil, fail("native cache export belongs to different request evidence")
	}
	if err := os.Mkdir(destination, 0o700); err != nil {
		return nil, errOutput
	}
	artifacts := filepath.Join(destination, "artifacts")
	if err := os.Mkdir(artifacts, 0o700); err != nil {
		return nil, errOutput
	}
	// Only verified mapping bytes get the outputs.jsonl name.
	mapping := filepath.Join(destination, "outputs.jsonl")
	temporary, err := os.CreateTemp(destination, ".download-*")
	if err != nil {
		return nil, errOutput
	}
	defer os.Remove(temporary.Name())
	hash := sha256.New()
	n, err := a.fetch(ctx, "GET", base+"/map", nil, maxMap, func() (io.Writer, error) {
		return io.MultiWriter(temporary, hash), nil
	})
	if err != nil {
		temporary.Close()
		return nil, err
	}
	if err := syncClose(temporary); err != nil {
		return nil, err
	}
	if n != mapBytes || hex.EncodeToString(hash.Sum(nil)) != digest {
		return nil, fail("native cache mapping bytes differ")
	}
	if err := os.Rename(temporary.Name(), mapping); err != nil {
		return nil, errOutput
	}
	names, err := readMapNames(mapping)
	if err != nil {
		return nil, err
	}
	if int64(len(names)) != count {
		return nil, fail("native cache export artifact set differs")
	}
	for _, name := range names {
		if len(name) > 255 {
			return nil, fail("native cache export artifact set differs")
		}
	}
	stored := map[string]any{}
	var total int64
	for offset := 0; offset < len(names); offset += batchSize {
		batch := names[offset:min(offset+batchSize, len(names))]
		grants, err := c.grants(ctx, a, base, batch, digest)
		if err != nil {
			return nil, err
		}
		var batchBytes uint64
		for _, g := range grants {
			batchBytes += uint64(g.bytes)
		}
		free, err := freeBytes(artifacts)
		if err != nil || free < batchBytes+spaceReserve {
			return nil, fail("insufficient local space for cache artifact batch")
		}
		pending := batch
		for attempt := 0; len(pending) > 0; attempt++ {
			// One batch bounds both open files and concurrent object requests.
			errs := make([]error, len(pending))
			var wg sync.WaitGroup
			for i, name := range pending {
				wg.Go(func() {
					errs[i] = c.fetchObject(ctx, grants[name], filepath.Join(artifacts, name))
				})
			}
			wg.Wait()
			var retry []string
			for i, name := range pending {
				err := errs[i]
				if err == nil {
					continue
				}
				status := httpStatus(err)
				if !isNetwork(err) && status == 0 {
					return nil, err
				}
				if attempt > 0 || (status != 0 && !objectRetry[status]) {
					return nil, failWith(exitUnavailable, "native cache download failed")
				}
				retry = append(retry, name)
			}
			if len(retry) == 0 {
				break
			}
			if err := c.env.sleep(ctx, renewWait); err != nil {
				return nil, err
			}
			renewed, err := c.grants(ctx, a, base, retry, digest)
			if err != nil {
				return nil, err
			}
			for _, name := range retry {
				g, next := grants[name], renewed[name]
				if next.name != g.name || next.bytes != g.bytes || next.sha256 != g.sha256 || next.lakeHash != g.lakeHash {
					return nil, fail("renewed cache grant describes different bytes")
				}
				grants[name] = next
			}
			pending = retry
		}
		for _, name := range batch {
			g := grants[name]
			stored[name] = map[string]any{"bytes": g.bytes, "sha256": g.sha256}
			total += g.bytes
		}
	}
	if err := syncDir(artifacts); err != nil {
		return nil, err
	}
	// Grants never enter retained files. Stock Lake can import outputs.jsonl
	// after these exact native filenames are present in LAKE_CACHE_DIR/artifacts.
	receipt := object{{"version", 1}, {"accepted_map_sha256", digest}, {"map_bytes", n}, {"private_cache_only", true},
		{"artifact_count", len(stored)}, {"artifact_bytes", total}}
	if err := writeCanonical(filepath.Join(destination, "manifest.json"), append(receipt, field{"artifacts", stored})); err != nil {
		return nil, err
	}
	return receipt, nil
}

// grants asks the service for download grants of one batch and validates each.
func (c *cli) grants(ctx context.Context, a *api, base string, batch []string, digest string) (map[string]grant, error) {
	raw, err := a.call(ctx, "POST", base+"/read", map[string]any{"artifacts": batch})
	if err != nil {
		return nil, err
	}
	reply, err := decodeObject(raw, "invalid native cache download batch")
	if err != nil {
		return nil, err
	}
	items, ok := reply["artifacts"].([]any)
	if version, _ := integer(reply["version"]); version != 1 || reply["accepted_map_sha256"] != digest || !ok || len(items) != len(batch) {
		return nil, fail("native cache download batch differs")
	}
	wanted := map[string]bool{}
	for _, name := range batch {
		wanted[name] = true
	}
	invalid := fail("invalid native cache download grant")
	selected := map[string]grant{}
	for _, item := range items {
		value, ok := item.(map[string]any)
		if !ok {
			return nil, invalid
		}
		name, _ := value["name"].(string)
		hash, _ := value["lake_hash"].(string)
		sum, _ := value["sha256"].(string)
		link, linkOK := value["url"].(string)
		size, sizeOK := integer(value["bytes"])
		life, lifeOK := integer(value["expires_in"])
		if !wanted[name] || selected[name].name != "" || value["method"] != "GET" ||
			hash != strings.SplitN(name, ".", 2)[0] || !sizeOK || size <= 0 || size > maxArtifact ||
			!shaPattern.MatchString(sum) || !linkOK || len(link) > maxGrantURL || !lifeOK || life <= 0 || life > maxGrantLife {
			return nil, invalid
		}
		selected[name] = grant{name: name, lakeHash: hash, sha256: sum, url: link, bytes: size}
	}
	return selected, nil
}

// fetchObject renames only complete verified bytes into place. The grant is
// the only download credential; the API token never goes to object storage.
func (c *cli) fetchObject(ctx context.Context, g grant, destination string) error {
	dir := filepath.Dir(destination)
	free, err := freeBytes(dir)
	if err != nil || free < uint64(g.bytes)+spaceReserve {
		return fail("insufficient local space for cache artifact")
	}
	u, err := c.cacheOrigins.check(g.url)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return errOutput
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	ctx, s, stop := withStall(ctx, objectStall)
	defer stop()
	req := (&http.Request{Method: http.MethodGet, URL: u, Host: u.Host,
		Header: http.Header{"User-Agent": {userAgent}}}).WithContext(ctx)
	resp, err := c.objects.Do(req)
	if err != nil {
		return unavailable()
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &HTTPFailure{Status: resp.StatusCode}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != g.bytes {
		return fail("cache artifact response length differs")
	}
	hash := sha256.New()
	n, err := copyBounded(io.MultiWriter(temporary, hash), stallReader{resp.Body, s}, g.bytes)
	switch err {
	case errOverLimit:
		return fail("cache artifact exceeds declared size")
	case errRead:
		return unavailable()
	case errWrite:
		return errOutput
	}
	if n != g.bytes {
		return &Failure{msg: "cache artifact response is incomplete", network: true}
	}
	if hex.EncodeToString(hash.Sum(nil)) != g.sha256 {
		return fail("cache artifact bytes differ")
	}
	if err := syncClose(temporary); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), destination); err != nil {
		return errOutput
	}
	return nil
}

// readMapNames reads a standard Lake mapping (package lakemap, the one owner
// of the format) and returns the sorted artifact names that it references.
func readMapNames(path string) ([]string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errOutput
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fail("expected an unredirected regular mapping file")
	}
	if info.Size() > maxMap {
		return nil, fail("cache mapping exceeds its size bound")
	}
	m, err := lakemap.Read(f, maxMap)
	if errors.Is(err, lakemap.ErrInvalid) {
		return nil, fail("invalid native cache mapping")
	}
	if err != nil {
		return nil, errOutput
	}
	names, err := m.ArtifactNames()
	if err != nil {
		return nil, fail("invalid native cache mapping")
	}
	return names, nil
}
