package cacheoutbox

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxGrantSeconds = 900
	putAttempts     = 3
	drainLimit      = 64 * 1024
	frozenPrefix    = ".frozen-"
)

var retryDelays = []time.Duration{250 * time.Millisecond, time.Second}

// Artifact is the accepted native pack descriptor of a grant.
type Artifact struct {
	LakeHash  string `json:"lake_hash"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	MD5Base64 string `json:"md5_base64"`
}

// Grant is one signed conditional PUT for one accepted artifact
// (cacheservice Uploads).
type Grant struct {
	TicketID  string            `json:"ticket_id"`
	Status    string            `json:"status"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	Artifact  Artifact          `json:"artifact"`
	ExpiresIn int               `json:"expires_in"`
}

// Acknowledgment reports a completed PUT. HTTP 412 means that an object
// already exists; the cache service must verify it, not trust it.
type Acknowledgment struct {
	TicketID   string `json:"ticket_id"`
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status"`
}

func (g Grant) expectedHeaders() map[string]string {
	headers := map[string]string{
		"Content-Type":      "application/octet-stream",
		"Content-Length":    strconv.FormatInt(g.Artifact.Bytes, 10),
		"Content-MD5":       g.Artifact.MD5Base64,
		"If-None-Match":     "*",
		"x-amz-meta-sha256": g.Artifact.SHA256,
	}
	if _, ok := g.Headers["Cache-Control"]; ok {
		headers["Cache-Control"] = "public, max-age=31536000, immutable"
	}
	return headers
}

// grant decodes one upload item of the outbox and binds it to its archive
// name and to the fixed destination of this host.
func (o *Outbox) grant(name string, raw json.RawMessage) (Grant, error) {
	if !archiveName.MatchString(name) {
		return Grant{}, invalid("invalid upload descriptor")
	}
	return o.checkGrant(name, strings.TrimSuffix(name, ".ltar"), raw)
}

// checkGrant decodes one upload item whose artifact has the Lake hash
// lakeHash and binds it to the fixed destination of this host.
func (o *Outbox) checkGrant(name, lakeHash string, raw json.RawMessage) (Grant, error) {
	var item struct {
		Grant json.RawMessage `json:"grant"`
	}
	var g Grant
	if decodeExact(raw, &item, []string{"grant"}) != nil ||
		decodeExact(item.Grant, &g, []string{"ticket_id", "status", "method", "url", "headers", "artifact", "expires_in"}) != nil {
		return Grant{}, invalid("invalid upload descriptor")
	}
	// The grant's key set is exact, so this selects its one artifact object.
	var nested struct {
		Artifact json.RawMessage `json:"artifact"`
	}
	if json.Unmarshal(item.Grant, &nested) != nil ||
		decodeExact(nested.Artifact, new(Artifact), []string{"lake_hash", "bytes", "sha256", "md5_base64"}) != nil {
		return Grant{}, invalid("invalid native pack descriptor")
	}
	a := g.Artifact
	md5sum, err := base64.StdEncoding.Strict().DecodeString(a.MD5Base64)
	if a.LakeHash != lakeHash || !validArtifact(a.SHA256, a.Bytes) ||
		err != nil || len(md5sum) != md5.Size || base64.StdEncoding.EncodeToString(md5sum) != a.MD5Base64 {
		return Grant{}, invalid("upload descriptor differs from its archive")
	}
	if g.Status != "prepared" || g.Method != http.MethodPut || !shaPattern.MatchString(g.TicketID) ||
		g.ExpiresIn < 1 || g.ExpiresIn > maxGrantSeconds || !maps.Equal(g.Headers, g.expectedHeaders()) {
		return Grant{}, invalid("invalid upload grant")
	}
	if !o.allowedURL(g.URL, a.LakeHash) {
		return Grant{}, invalid("upload destination differs from fixed bucket")
	}
	return g, nil
}

// allowedURL accepts only configured authority/bucket pairs and artifact keys
// with a valid scope. The query carries the signature.
func (o *Outbox) allowedURL(raw, lakeHash string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		u.RawPath != "" || u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#") {
		return false
	}
	for _, destination := range o.config.Destinations {
		host, _ := destination.endpointHost()
		if u.Host != host {
			continue
		}
		prefix := "/" + destination.Bucket + "/artifacts/"
		suffix := "/" + lakeHash + ".art"
		scope, ok := strings.CutPrefix(u.Path, prefix)
		if !ok {
			continue
		}
		scope, ok = strings.CutSuffix(scope, suffix)
		if ok && validScope(scope) {
			return true
		}
	}
	return false
}

func (o *Outbox) upload(ctx context.Context, items map[string]json.RawMessage) (map[string]Acknowledgment, error) {
	if len(items) == 0 || len(items) > UploadLimit {
		return nil, invalid("upload needs 1-128 items")
	}
	grants := make(map[string]Grant, len(items))
	var total int64
	for name, raw := range items {
		g, err := o.grant(name, raw)
		if err != nil {
			return nil, err
		}
		grants[name] = g
		if total += g.Artifact.Bytes; total > UploadBytes {
			return nil, invalid("upload bytes exceed bound")
		}
	}
	dir, err := o.openOutbox(false)
	if err != nil {
		return nil, fmt.Errorf("cache outbox unavailable")
	}
	defer unix.Close(dir)
	return o.uploadGrants(ctx, dir, grants, func(_ string, g Grant) string { return g.Artifact.SHA256 + ".ltar" })
}

// uploadOne freezes the archive into an anonymous scratch file, checks the
// frozen bytes against the accepted size, SHA-256 and MD5, then sends only
// those bytes. A later change of the outbox file cannot reach the request.
func (o *Outbox) uploadOne(ctx context.Context, dir int, file string, scratch int, g Grant) (Acknowledgment, error) {
	a := g.Artifact
	fd, err := unix.Openat(dir, file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return Acknowledgment{}, fmt.Errorf("upload artifact path is redirected or unavailable")
	}
	source := os.NewFile(uintptr(fd), file)
	defer source.Close()
	info, err := source.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != a.Bytes {
		return Acknowledgment{}, fmt.Errorf("upload artifact size or type differs")
	}
	frozen, err := freeze(scratch)
	if err != nil {
		return Acknowledgment{}, fmt.Errorf("upload scratch unavailable")
	}
	defer frozen.Close()
	sha, sum := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(frozen, sha, sum), io.LimitReader(contextReader{ctx, source}, a.Bytes+1))
	if err != nil {
		return Acknowledgment{}, fmt.Errorf("upload artifact could not be frozen")
	}
	if n != a.Bytes || hex.EncodeToString(sha.Sum(nil)) != a.SHA256 || base64.StdEncoding.EncodeToString(sum.Sum(nil)) != a.MD5Base64 {
		return Acknowledgment{}, fmt.Errorf("upload artifact digest differs")
	}
	status, err := o.put(ctx, g, frozen)
	if err != nil {
		return Acknowledgment{}, err
	}
	if status != http.StatusPreconditionFailed && (status < 200 || status > 299) {
		return Acknowledgment{}, fmt.Errorf("cache artifact upload returned HTTP %d", status)
	}
	return Acknowledgment{TicketID: g.TicketID, Status: "needs-verification", HTTPStatus: status}, nil
}

// freeze creates a scratch file and unlinks its name at once; the bytes
// disappear when the file closes, also after cancellation.
func freeze(scratch int) (*os.File, error) {
	name := frozenPrefix + rand.Text()
	fd, err := unix.Openat(scratch, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Unlinkat(scratch, name, 0); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// purge removes named frozen files of an interrupted process. Only this
// owner writes the scratch directory.
func purge(scratch int) error {
	var names []string
	err := readDirectory(scratch, 4096, func(name string) error {
		if strings.HasPrefix(name, frozenPrefix) {
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := unix.Unlinkat(scratch, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

var retryStatus = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}

// put sends the frozen bytes with the signed headers. It retries network
// errors, 429 and selected 5xx responses from the start of the frozen file.
// If-None-Match makes a repeat safe: a lost success returns 412. It never
// follows a redirect, uses no proxy and never retries a certificate failure.
func (o *Outbox) put(ctx context.Context, g Grant, frozen *os.File) (int, error) {
	size := g.Artifact.Bytes
	for attempt := range putAttempts {
		last := attempt+1 == putAttempts
		body := func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(frozen, 0, size)), nil }
		reader, _ := body()
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, g.URL, reader)
		if err != nil {
			return 0, fmt.Errorf("invalid upload request")
		}
		request.ContentLength, request.GetBody = size, body
		for name, value := range g.Headers {
			if name != "Content-Length" {
				request.Header.Set(name, value)
			}
		}
		response, err := o.client.Do(request)
		if err != nil {
			// url.Error contains the signed URL: report only the class.
			if ctx.Err() != nil {
				return 0, fmt.Errorf("cache artifact upload cancelled")
			}
			var certificate *tls.CertificateVerificationError
			if errors.As(err, &certificate) || last {
				return 0, fmt.Errorf("cache artifact upload failed")
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, drainLimit))
			response.Body.Close()
			if !retryStatus[response.StatusCode] || last {
				return response.StatusCode, nil
			}
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("cache artifact upload cancelled")
		case <-time.After(o.delays[attempt]):
		}
	}
	return 0, fmt.Errorf("cache artifact upload failed")
}

// newClient is the standard library transport with fixed bounds: no proxy,
// no redirect, no compression negotiation, verified TLS.
func newClient() *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			IdleConnTimeout:       time.Minute,
			MaxIdleConns:          UploadConcurrency,
			MaxIdleConnsPerHost:   UploadConcurrency,
			MaxConnsPerHost:       UploadConcurrency,
			DisableCompression:    true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
