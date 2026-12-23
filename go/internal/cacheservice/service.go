package cacheservice

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

// StateVersion is the format of the state directory:
//
//	version                                 "1"
//	projects/<project>/objects.jsonl        the project's ledger
//	publications/<attempt>/job.json         frozen finalization authority and host identities
//	publications/<attempt>/accepted.jsonl   the request's accepted map (client export)
//	publications/<attempt>/delta.jsonl      rows the build added to its baseline
//	publications/<attempt>/plan.json        sealed plan; its digest is publication_sha256
//	publications/<attempt>/revision.json    receipt of the revision map
//	publications/<attempt>/ack.json         the acknowledgment, written after the profile advance
//	publications/<attempt>/done             the controller confirmed the acknowledgment
//	publications/<attempt>/released.json    per-host outbox release progress
//
// An attempt name is never reused, so it keys its journal.
const StateVersion = "1"

const (
	// releaseInterval separates two release and retention passes.
	releaseInterval = 15 * time.Second
	// idleDelay is the pause after a pass that found nothing to do.
	idleDelay = 2 * time.Second
)

// Service is one cache service process: the only owner of its state.
type Service struct {
	config           Config
	buildRecordStore objectstore.Store
	controller       Controller
	hosts            Hosts
	ledgers          map[string]*Ledger
	repositories     map[string]*repositoryCache
	log              *slog.Logger
	journals         string

	// Resume after the last page even when publication must be retried.
	finalizeAfter uint64
	releaseAt     time.Time
	// recordsAt is the earliest start of the next build record copy pass.
	recordsAt time.Time
	// releaseFrom is the journal where the next release pass starts;
	// releaseHosts is, per journal, the index of the host where its next
	// release starts. Both are in memory only.
	releaseFrom  string
	releaseHosts map[string]int
	early        *earlyState
	// retries keeps the retry rows of running publishing requests (retry.go).
	retries *retryState
	// names caches the artifact name sets of the last exported maps.
	names namesCache
	// journalMu orders journal reads of the export API with removals.
	journalMu sync.RWMutex
	// catalog is the result of the last pruneCatalog, and accepted the
	// bytes of the selected private maps by project and cache key.
	catalog  CatalogStatus
	accepted map[string]map[string]int64
}

// New opens the state directory and every project's ledger. LoadConfig
// validated config.
func New(config Config, stores map[string]objectstore.Store, ctrl Controller, hosts Hosts, log *slog.Logger) (*Service, error) {
	for name := range config.Stores {
		if stores[name] == nil {
			return nil, fmt.Errorf("store %q is unavailable", name)
		}
	}
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(config.State, 0o700); err != nil {
		return nil, err
	}
	versionPath := filepath.Join(config.State, "version")
	if data, err := os.ReadFile(versionPath); err == nil {
		if strings.TrimSpace(string(data)) != StateVersion {
			return nil, fmt.Errorf("cache service state has format %q, not %s", strings.TrimSpace(string(data)), StateVersion)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(versionPath, []byte(StateVersion+"\n"), 0o600); err != nil {
			return nil, err
		}
	} else {
		return nil, err
	}
	s := &Service{
		config:           config,
		controller:       ctrl,
		hosts:            hosts,
		log:              log,
		buildRecordStore: stores[config.BuildRecordsStore],
		repositories:     make(map[string]*repositoryCache),
		ledgers:          make(map[string]*Ledger),
		journals:         filepath.Join(config.State, "publications"),
		early:            newEarlyState(),
		retries:          newRetryState(),
	}
	if err := os.MkdirAll(s.journals, 0o700); err != nil {
		return nil, err
	}
	for name, project := range config.Projects {
		dir := filepath.Join(config.State, "projects", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			s.Close()
			return nil, err
		}
		ledger, err := OpenLedger(filepath.Join(dir, "objects.jsonl"), s.ledgerHeader(project))
		if err != nil {
			s.Close()
			return nil, err
		}
		s.ledgers[name] = ledger
		repo := s.repositories[project.Scope]
		if repo == nil {
			repo = &repositoryCache{scope: project.Scope, store: stores[project.Store], public: config.Stores[project.Store].Public}
			s.repositories[project.Scope] = repo
		}
		repo.ledgers = append(repo.ledgers, ledger)
	}
	return s, nil
}

func (s *Service) ledgerHeader(p Project) LedgerHeader {
	store := s.config.Stores[p.Store]
	return LedgerHeader{Version: ledgerVersion, Endpoint: strings.TrimSuffix(store.Endpoint, "/"), Bucket: store.Bucket, Scope: p.Scope}
}

func (s *Service) repository(project string) *repositoryCache {
	return s.repositories[s.config.Projects[project].Scope]
}

// Open builds a service with the real store, controller and host clients.
// The clients present identity, the cache service's key and certificate.
func Open(config Config, identity tls.Certificate, log *slog.Logger) (*Service, error) {
	stores := map[string]objectstore.Store{}
	for name, destination := range config.Stores {
		credentials, err := ReadCredentials(destination.CredentialsFile)
		if err != nil {
			return nil, err
		}
		store, err := objectstore.New(objectstore.Config{Endpoint: destination.Endpoint, Region: destination.Region, Bucket: destination.Bucket,
			AccessKey: credentials.AccessKey, SecretKey: credentials.SecretKey, Public: destination.Public})
		if err != nil {
			return nil, err
		}
		stores[name] = store
	}
	return New(config, stores, NewControllerClient(identity, config.Controller), NewHostClient(identity, config.Hosts), log)
}

// Close closes the ledgers.
func (s *Service) Close() {
	for _, l := range s.ledgers {
		_ = l.Close()
	}
}

func (s *Service) uploader(project, key string) *uploader {
	return &uploader{repo: s.repository(project), ledger: s.ledgers[project], hosts: s.hosts, cacheKey: key, log: s.log}
}

// Once runs one pass: one page of pending finalizations; the release and
// retention pass, the removal of old catalog maps and the status report at
// most every releaseInterval; and, when no finalization
// waits, one bounded early upload batch. It reports whether work remains
// that should run without a pause.
func (s *Service) Once(ctx context.Context) bool {
	page, err := s.controller.Finalizations(ctx, s.finalizeAfter)
	if err != nil {
		s.log.Warn("cache finalizations unavailable", "error", err.Error())
	}
	for _, job := range page.Jobs {
		if ctx.Err() != nil {
			return false
		}
		if _, err := s.finalize(ctx, job); err != nil {
			s.log.Error("native cache finalization failed: "+safeError(err), "request", job.RequestID, "attempt", job.Attempt)
			s.failed(ctx, job, err)
		}
	}
	if !time.Now().Before(s.releaseAt) {
		s.releasePass(ctx)
		s.pruneRetries(ctx, time.Now())
		s.pruneCatalog(time.Now())
		s.report(ctx)
		// Counted from the end, so slow passes never run back to back.
		s.releaseAt = time.Now().Add(releaseInterval)
	}
	if !time.Now().Before(s.recordsAt) {
		s.copyBuildRecords(ctx)
		s.recordsAt = time.Now().Add(buildRecordInterval)
	}
	if err != nil {
		return false
	}
	s.finalizeAfter = page.Next
	if page.Next != 0 {
		return true
	}
	if len(page.Jobs) == 0 {
		progress, err := s.earlyOnce(ctx)
		if err != nil {
			s.log.Warn("native cache early upload deferred", "error", safeError(err))
		}
		return progress
	}
	return false
}

// Serve runs passes until ctx ends.
func (s *Service) Serve(ctx context.Context) {
	for ctx.Err() == nil {
		if s.Once(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(idleDelay):
		}
	}
}

// safeError bounds an error text; no error of this package carries a URL or
// a credential, and the bound keeps an acknowledgment small.
func safeError(err error) string {
	text := err.Error()
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}
