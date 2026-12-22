package cacheservice

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

const (
	// readTTL is the lifetime of one read grant.
	readTTL = 5 * time.Minute
	// maxExportReads bounds one read batch (controller.MaxExportReads).
	maxExportReads = 16
	// maxInFlight bounds concurrent requests of the listener.
	maxInFlight = 32
)

// Handler serves the private network:
//
//	GET  /artifacts/<scope>/<hash>.art                   read gateway: 302 to a signed read of a ledger object
//	GET  /profiles/<cache key>/<project>/profile.json    the installed profile of a project, with an ETag of its SHA-256
//	GET  /profiles/<cache key>/<project>/<sha256>.jsonl  one content-addressed map of that project's catalog
//
// Every caller must be inside allow_cidr. The gateway needs no credential:
// the installed profiles pin its address, and it only redirects to objects
// that this service verified. The profile routes let every head keep a
// replica of the catalog (deploy/host/profile_sync.py); they serve only files
// that this service checks, and no secret. No request path or signed URL is
// logged.
func (s *Service) Handler() (http.Handler, error) {
	network, err := netip.ParsePrefix(s.config.AllowCIDR)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /artifacts/", s.gateway)
	mux.HandleFunc("GET /profiles/{cache_key}/{project}/{file}", s.profileFile)
	return bounded(mux, func(addr netip.Addr) bool { return network.Contains(addr) }), nil
}

// ExportHandler serves the export API on the loopback export listener:
//
//	GET  /v1/publications/{attempt}                 export metadata of a published request
//	GET  /v1/publications/{attempt}/map             its accepted map
//	POST /v1/publications/{attempt}/read            read grants for at most 16 artifacts of that map
//	GET  /v1/retries/{attempt}                      the retry map of an interrupted attempt (retry.go)
//
// Only a loopback caller with the role controller reaches it (role gives the
// role of a request, servicetls.Receiver.RequestRole); another caller gets
// 403. Each call names the record's request ID and accepted map digest as
// query values.
func (s *Service) ExportHandler(role func(*http.Request) string) http.Handler {
	mux := http.NewServeMux()
	exported := func(f func(http.ResponseWriter, *http.Request, *exportJournal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if role(r) != servicetls.RoleController {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			// The journal is read and its accepted map opened under the lock;
			// the answer streams from the open file after it, so a slow reader
			// never holds up a journal removal. An open file survives removal.
			s.journalMu.RLock()
			j, err := s.openExport(r.PathValue("attempt"), r.URL.Query().Get("request_id"), r.URL.Query().Get("accepted_map_sha256"))
			s.journalMu.RUnlock()
			if err != nil {
				exportError(w, err)
				return
			}
			defer j.accepted.Close()
			f(w, r, j)
		}
	}
	mux.HandleFunc("GET /v1/publications/{attempt}", exported(s.exportMetadata))
	mux.HandleFunc("GET /v1/publications/{attempt}/map", exported(s.exportMap))
	mux.HandleFunc("POST /v1/publications/{attempt}/read", exported(s.exportReads))
	mux.HandleFunc("GET /v1/retries/{attempt}", s.exportRetry(role))
	return bounded(mux, netip.Addr.IsLoopback)
}

// bounded serves a caller whose address passes allow, and at most
// maxInFlight requests at once.
func bounded(next http.Handler, allow func(netip.Addr) bool) http.Handler {
	slots := make(chan struct{}, maxInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		addr, aerr := netip.ParseAddr(host)
		if err != nil || aerr != nil || !allow(addr.Unmap()) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Server is the listener of the read gateway with fixed bounds.
func (s *Service) Server(handler http.Handler) *http.Server {
	return &http.Server{Addr: s.config.Listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 5 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, ErrorLog: nil}
}

// ExportServer is the export listener: mutual TLS of the receiver and HTTP/1.1
// only, on the loopback address ExportListen, with the same bounds. Serve it
// with ListenAndServeTLS("", "").
func (s *Service) ExportServer(receiver *servicetls.Receiver) *http.Server {
	server := s.Server(s.ExportHandler(receiver.RequestRole))
	server.Addr, server.TLSConfig, server.Protocols = s.config.ExportListen, receiver.TLSConfig(), new(http.Protocols)
	return server
}

// gateway redirects a known object of a project scope to a signed read.
func (s *Service) gateway(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/artifacts/")
	slash := strings.LastIndexByte(path, '/')
	if r.URL.RawQuery != "" || slash < 0 || !strings.HasSuffix(path, ".art") {
		http.NotFound(w, r)
		return
	}
	scope, file := path[:slash], path[slash+1:]
	hash := strings.TrimSuffix(file, ".art")
	repo := s.repositories[scope]
	if repo == nil {
		http.NotFound(w, r)
		return
	}
	if _, ok := repo.lookup(hash); !ok {
		http.NotFound(w, r)
		return
	}
	url, err := repo.store.PresignGet(r.Context(), repo.artifactKey(hash), readTTL)
	if err != nil {
		http.Error(w, "cache unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Location", url)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusFound)
}

type exportJournal struct {
	dir     string
	job     authority
	plan    plan
	ack     ack
	project string
	// accepted is the open accepted map; the caller closes it.
	accepted *os.File
}

var (
	errExportRefused = errors.New("artifact is outside this request cache")
	errExportGone    = errors.New("no published cache")
)

func exportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errExportRefused):
		http.Error(w, "refused", http.StatusBadRequest)
	case errors.Is(err, errExportGone):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "cache export unavailable", http.StatusServiceUnavailable)
	}
}

// openExport reads a confirmed published journal and binds it to the
// controller's record: the request and its accepted map digest.
func (s *Service) openExport(attempt, request, accepted string) (*exportJournal, error) {
	if !namePattern.MatchString(attempt) || !namePattern.MatchString(request) || !shaPattern.MatchString(accepted) {
		return nil, errExportGone
	}
	dir := s.journal(attempt)
	j := &exportJournal{dir: dir}
	if readJSON(filepath.Join(dir, "job.json"), 1<<20, &j.job) != nil || !exists(filepath.Join(dir, "done")) ||
		readJSON(filepath.Join(dir, "ack.json"), 1<<16, &j.ack) != nil || readJSON(filepath.Join(dir, "plan.json"), 64<<20, &j.plan) != nil {
		return nil, errExportGone
	}
	if j.job.RequestID != request || j.job.Attempt != attempt || j.ack.Status != "published" ||
		j.ack.AcceptedMapSHA256 != accepted || j.plan.AcceptedMapSHA256 != accepted {
		return nil, errExportGone
	}
	if _, ok := s.ledgers[j.job.Project]; !ok {
		return nil, errExportGone
	}
	j.project = j.job.Project
	f, err := os.OpenFile(filepath.Join(dir, "accepted.jsonl"), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errExportGone
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() != j.plan.AcceptedMapBytes {
		f.Close()
		return nil, fmt.Errorf("accepted map changed")
	}
	j.accepted = f
	return j, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encodeJSON(v))
}

// exportMetadata is the client's cache metadata (go/internal/client/cache.go).
func (s *Service) exportMetadata(w http.ResponseWriter, _ *http.Request, j *exportJournal) {
	writeJSON(w, map[string]any{"version": 1, "request_id": j.job.RequestID, "attempt": j.job.Attempt,
		"source_sha256": j.job.SourceSHA256, "cache_key": j.job.CacheKey, "toolchain": j.job.Toolchain,
		"platform": j.plan.Platform, "accepted_map_sha256": j.ack.AcceptedMapSHA256, "map_bytes": j.plan.AcceptedMapBytes,
		"artifact_count": j.plan.AcceptedArtifacts, "map_schema": lakemap.Schema, "private_cache_only": true})
}

func (s *Service) exportMap(w http.ResponseWriter, _ *http.Request, j *exportJournal) {
	size := j.plan.AcceptedMapBytes
	w.Header().Set("Content-Type", "application/vnd.reservoir.outputs+json-lines")
	w.Header().Set("Content-Length", fmt.Sprint(size))
	_, _ = io.Copy(w, io.NewSectionReader(j.accepted, 0, size))
}

type grant struct {
	Name      string `json:"name"`
	LakeHash  string `json:"lake_hash"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Method    string `json:"method"`
	URL       string `json:"url"`
	ExpiresIn int    `json:"expires_in"`
}

// exportReads signs reads of named artifacts of the accepted map. Each name
// must be in the map, and its object in the project's ledger.
func (s *Service) exportReads(w http.ResponseWriter, r *http.Request, j *exportJournal) {
	var body struct {
		Artifacts []string `json:"artifacts"`
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
	if err != nil || len(data) > 16<<10 || strictJSON(data, &body) != nil || len(body.Artifacts) == 0 || len(body.Artifacts) > maxExportReads {
		exportError(w, errExportRefused)
		return
	}
	names, err := s.names.get(j)
	if err != nil {
		exportError(w, err)
		return
	}
	seen := map[string]bool{}
	ledger := s.ledgers[j.project]
	repo := s.repository(j.project)
	grants := []grant{}
	for _, name := range body.Artifacts {
		if seen[name] || !lakemap.ValidArtifactName(name) || !names[name] {
			exportError(w, errExportRefused)
			return
		}
		seen[name] = true
		hash := lakemap.LakeHash(name)
		e, ok := ledger.Lookup(hash)
		if !ok {
			exportError(w, fmt.Errorf("accepted artifact is not available"))
			return
		}
		url, err := repo.store.PresignGet(r.Context(), repo.artifactKey(hash), readTTL)
		if err != nil {
			exportError(w, err)
			return
		}
		grants = append(grants, grant{Name: name, LakeHash: hash, Bytes: e.Bytes, SHA256: e.SHA256, Method: http.MethodGet,
			URL: url, ExpiresIn: int(readTTL / time.Second)})
	}
	writeJSON(w, map[string]any{"version": 1, "accepted_map_sha256": j.ack.AcceptedMapSHA256, "artifacts": grants})
}

// namesCache keeps the artifact name sets of the two most recent exported
// maps, so a client's many read batches parse the map once.
type namesCache struct {
	mu      sync.Mutex
	entries []namesEntry
}

type namesEntry struct {
	key   string
	names map[string]bool
}

func (c *namesCache) get(j *exportJournal) (map[string]bool, error) {
	key := j.dir + "\n" + j.ack.AcceptedMapSHA256
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.entries {
		if e.key == key {
			c.entries = append(append([]namesEntry{e}, c.entries[:i]...), c.entries[i+1:]...)
			return e.names, nil
		}
	}
	data, err := io.ReadAll(io.NewSectionReader(j.accepted, 0, j.plan.AcceptedMapBytes))
	if err != nil || digest(data) != j.ack.AcceptedMapSHA256 {
		return nil, fmt.Errorf("accepted map changed")
	}
	m, err := lakemap.Read(bytes.NewReader(data), lakemap.MaxBytes)
	if err != nil {
		return nil, err
	}
	list, err := m.ArtifactNames()
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(list))
	for _, n := range list {
		names[n] = true
	}
	c.entries = append([]namesEntry{{key: key, names: names}}, c.entries...)
	if len(c.entries) > 2 {
		c.entries = c.entries[:2]
	}
	return names, nil
}

var mapFilePattern = regexp.MustCompile(`^[0-9a-f]{64}\.jsonl$`)

// profileFile serves the installed profile of a configured project, or one
// map of its catalog directory whose content matches its name. Any other
// name is 404.
func (s *Service) profileFile(w http.ResponseWriter, r *http.Request) {
	project, file := r.PathValue("project"), r.PathValue("file")
	_, installed := s.config.Toolchains.ForCacheKey(r.PathValue("cache_key"))
	if _, ok := s.config.Projects[project]; !ok || !installed || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	var data []byte
	var sha string
	switch {
	case file == "profile.json":
		current, err := s.loadInstalled(project, r.PathValue("cache_key"))
		if err != nil {
			http.Error(w, "profile unavailable", http.StatusServiceUnavailable)
			return
		}
		data, sha = current.raw, current.sha
	case mapFilePattern.MatchString(file):
		sha = strings.TrimSuffix(file, ".jsonl")
		var err error
		if data, err = pinned(filepath.Join(s.config.Profiles, r.PathValue("cache_key"), project, file), sha, lakemap.MaxBytes); err != nil {
			http.NotFound(w, r)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	tag := `"` + sha + `"`
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
