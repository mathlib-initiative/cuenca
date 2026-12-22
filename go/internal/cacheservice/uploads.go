package cacheservice

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

const (
	maxArtifactBytes = cacheoutbox.MaxArtifactBytes
	// grantTTL is the lifetime of one upload grant, minted just before its call.
	grantTTL = 5 * time.Minute
	// hostConcurrency bounds simultaneous host calls of one ensure.
	hostConcurrency = 8
)

// Artifact is one native archive that an accepted map names, with the
// digests of its bytes in the head's store.
type Artifact struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	// MD5Base64 is empty for an artifact whose object the ledger records.
	MD5Base64 string `json:"md5_base64,omitempty"`
}

func (a Artifact) entry() Entry {
	return Entry{Hash: lakemap.LakeHash(a.Name), SHA256: a.SHA256, Bytes: a.Bytes}
}

// An uploader verifies and records artifacts for one project.
type uploader struct {
	repo     *repositoryCache
	ledger   *Ledger
	hosts    Hosts
	cacheKey string
	log      *slog.Logger
}

// Stats records artifact counts and elapsed time by upload phase.
type Stats struct {
	Artifacts, Known, Located, Uploaded, Reconciled, FromStore int
	Seconds                                                    map[string]float64
}

// ensure returns nil only when every artifact is in the ledger. It
//  1. classifies: a ledger entry with the same bytes is done; other bytes stop
//     the publication before any upload;
//  2. locates the others' outbox archives on the workers, at most eight hosts
//     at a time; an unreachable host is skipped for the rest of the call;
//  3. per host group (at most 128 files and 1 GiB), presigns just before the
//     call and accepts acknowledgments only for the granted names;
//  4. records a 2xx acknowledgment and, after HTTP 412, a full readback that
//     matches size, SHA-256 and MD5; each group reaches the ledger before
//     the next group starts;
//  5. with head set, uploads the rest from the head's store.
//
// A crash loses at most the unrecorded groups: a repeated conditional PUT
// answers 412 and the readback settles it.
func (u *uploader) ensure(ctx context.Context, artifacts []Artifact, workers []string, head string) (Stats, error) {
	stats := Stats{Seconds: map[string]float64{}}
	phase := func(name string, start time.Time) { stats.Seconds[name] += time.Since(start).Seconds() }
	start := time.Now()
	byHash := map[string]Artifact{}
	for _, a := range artifacts {
		if !lakemap.ValidArtifactName(a.Name) || !shaPattern.MatchString(a.SHA256) || a.Bytes <= 0 || a.Bytes > maxArtifactBytes ||
			(a.MD5Base64 != "" && !validMD5(a.MD5Base64)) {
			return stats, fmt.Errorf("invalid artifact descriptor %q", a.Name)
		}
		hash := lakemap.LakeHash(a.Name)
		if prior, ok := byHash[hash]; ok {
			if prior.SHA256 != a.SHA256 || prior.Bytes != a.Bytes {
				return stats, fmt.Errorf("one Lake hash names different artifact contents: %s", hash)
			}
			// Prefer the archive name, which outboxes hold.
			if !strings.HasSuffix(prior.Name, ".ltar") && strings.HasSuffix(a.Name, ".ltar") {
				byHash[hash] = a
			}
			continue
		}
		byHash[hash] = a
	}
	stats.Artifacts = len(byHash)
	var pending []Artifact
	var shared []Entry
	for _, hash := range sortedKeys(byHash) {
		a := byHash[hash]
		if e, ok := u.ledger.Lookup(hash); ok {
			if e.SHA256 != a.SHA256 || e.Bytes != a.Bytes {
				return stats, fmt.Errorf("%w: %s", ErrLedgerConflict, hash)
			}
			stats.Known++
			continue
		}
		if a.MD5Base64 == "" {
			return stats, fmt.Errorf("artifact %s is not known and has no MD5", a.Name)
		}
		// The head described this project's bytes. A matching entry from
		// the same destination avoids another conditional PUT and readback.
		if verified, ok := u.repo.lookup(hash); ok {
			entry := verified.entry(hash)
			if entry.SHA256 != a.SHA256 || entry.Bytes != a.Bytes {
				return stats, fmt.Errorf("%w: %s", ErrLedgerConflict, hash)
			}
			shared = append(shared, entry)
			stats.Known++
			continue
		}
		pending = append(pending, a)
	}
	if len(shared) != 0 {
		if err := u.ledger.Record(shared); err != nil {
			return stats, err
		}
	}
	phase("classify", start)
	if len(pending) == 0 {
		return stats, nil
	}
	unavailable := map[string]bool{}
	for begin := 0; begin < len(pending); begin += cacheoutbox.LocateLimit {
		batch := pending[begin:min(begin+cacheoutbox.LocateLimit, len(pending))]
		assigned, err := u.locate(ctx, batch, workers, unavailable, &stats)
		if err != nil {
			return stats, err
		}
		var groups []hostGroup
		for _, worker := range workers {
			for _, group := range groupArtifacts(assigned[worker]) {
				groups = append(groups, hostGroup{host: worker, artifacts: group})
			}
		}
		t := time.Now()
		// A failed worker group stays for the head's store below.
		_ = u.uploadGroups(ctx, groups, false, unavailable, &stats)
		phase("upload", t)
		if err := ctx.Err(); err != nil {
			return stats, err
		}
	}
	var rest []Artifact
	for _, a := range pending {
		if _, ok := u.ledger.Lookup(lakemap.LakeHash(a.Name)); !ok {
			rest = append(rest, a)
		}
	}
	if len(rest) > 0 && head != "" {
		t := time.Now()
		var groups []hostGroup
		for _, group := range groupArtifacts(rest) {
			groups = append(groups, hostGroup{host: head, artifacts: group})
		}
		if failed := u.uploadGroups(ctx, groups, true, map[string]bool{}, &stats); failed != nil {
			phase("store", t)
			return stats, failed
		}
		phase("store", t)
		stats.FromStore = len(rest)
	}
	for _, a := range pending {
		if _, ok := u.ledger.Lookup(lakemap.LakeHash(a.Name)); !ok {
			return stats, fmt.Errorf("%w: %d artifacts", ErrNotAvailable, countMissing(u.ledger, pending))
		}
	}
	return stats, nil
}

// ErrNotAvailable means no reachable outbox or head had the artifacts.
var ErrNotAvailable = errors.New("artifacts are not yet available")

func countMissing(l *Ledger, artifacts []Artifact) int {
	n := 0
	for _, a := range artifacts {
		if _, ok := l.Lookup(lakemap.LakeHash(a.Name)); !ok {
			n++
		}
	}
	return n
}

func validMD5(s string) bool {
	sum, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil && len(sum) == md5.Size
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// locate asks the available workers, at most hostConcurrency at a time, for
// the outbox archives of the batch and assigns each found archive to the
// first worker in fleet order.
func (u *uploader) locate(ctx context.Context, batch []Artifact, workers []string, unavailable map[string]bool, stats *Stats) (map[string][]Artifact, error) {
	start := time.Now()
	defer func() { stats.Seconds["locate"] += time.Since(start).Seconds() }()
	items := map[string]LocateItem{}
	byName := map[string]Artifact{}
	for _, a := range batch {
		// Outboxes hold native packs only, as <sha256>.ltar.
		name := lakemap.LakeHash(a.Name) + ".ltar"
		if strings.HasSuffix(a.Name, ".ltar") {
			items[name] = LocateItem{Bytes: a.Bytes, SHA256: a.SHA256}
			byName[name] = a
		}
	}
	assigned := map[string][]Artifact{}
	if len(items) == 0 {
		return assigned, nil
	}
	var asked []string
	for _, w := range workers {
		if !unavailable[w] {
			asked = append(asked, w)
		}
	}
	answers := make([]map[string]bool, len(asked))
	var wg sync.WaitGroup
	limit := make(chan struct{}, hostConcurrency)
	for i, w := range asked {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			found, err := u.hosts.Locate(ctx, w, u.cacheKey, items)
			if err != nil {
				u.log.Warn("native cache locator unavailable", "host", w)
				return
			}
			answers[i] = found
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for i, w := range asked {
		if answers[i] == nil {
			unavailable[w] = true
			continue
		}
		for _, name := range sortedKeys(items) {
			if answers[i][name] && !taken[name] {
				taken[name] = true
				assigned[w] = append(assigned[w], byName[name])
				stats.Located++
			}
		}
	}
	return assigned, nil
}

type hostGroup struct {
	host      string
	artifacts []Artifact
}

// groupArtifacts bounds each group at the host's upload limits.
func groupArtifacts(artifacts []Artifact) [][]Artifact {
	var groups [][]Artifact
	var group []Artifact
	var size int64
	for _, a := range artifacts {
		if len(group) > 0 && (len(group) == cacheoutbox.UploadLimit || size+a.Bytes > cacheoutbox.UploadBytes) {
			groups = append(groups, group)
			group, size = nil, 0
		}
		group = append(group, a)
		size += a.Bytes
	}
	if len(group) > 0 {
		groups = append(groups, group)
	}
	return groups
}

// uploadGroups runs the groups, at most one call per host and hostConcurrency
// calls at a time. A failed host is marked unavailable; its remaining groups
// are skipped. It returns the first failure.
func (u *uploader) uploadGroups(ctx context.Context, groups []hostGroup, store bool, unavailable map[string]bool, stats *Stats) error {
	byHost := map[string][]hostGroup{}
	var order []string
	for _, g := range groups {
		if _, ok := byHost[g.host]; !ok {
			order = append(order, g.host)
		}
		byHost[g.host] = append(byHost[g.host], g)
	}
	var mu sync.Mutex
	var first error
	var wg sync.WaitGroup
	limit := make(chan struct{}, hostConcurrency)
	for _, host := range order {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			for _, g := range byHost[host] {
				uploaded, reconciled, err := u.uploadGroup(ctx, g, store)
				mu.Lock()
				stats.Uploaded += uploaded
				stats.Reconciled += reconciled
				if err != nil {
					unavailable[host] = true
					if first == nil {
						first = err
					}
					mu.Unlock()
					u.log.Warn("native cache upload deferred", "host", host, "error", err.Error())
					return
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return first
}

func ticketID(key string, a Artifact) string {
	sum := sha256.Sum256([]byte(key + "\n" + a.SHA256 + "\n" + fmt.Sprint(a.Bytes)))
	return hex.EncodeToString(sum[:])
}

// uploadGroup presigns one group, sends it and records the verified objects.
func (u *uploader) uploadGroup(ctx context.Context, g hostGroup, store bool) (int, int, error) {
	grants := map[string]cacheoutbox.Grant{}
	byName := map[string]Artifact{}
	for _, a := range g.artifacts {
		hash := lakemap.LakeHash(a.Name)
		name := hash + ".ltar"
		if store {
			name = a.Name
		}
		key := u.repo.artifactKey(hash)
		described := objectstore.Artifact{Bytes: a.Bytes, SHA256: a.SHA256, MD5Base64: a.MD5Base64}
		url, err := u.repo.store.PresignPut(ctx, key, described, grantTTL)
		if err != nil {
			return 0, 0, err
		}
		grants[name] = cacheoutbox.Grant{TicketID: ticketID(key, a), Status: "prepared", Method: http.MethodPut, URL: url,
			Headers: objectstore.UploadHeaders(described, u.repo.public), ExpiresIn: int(grantTTL / time.Second),
			Artifact: cacheoutbox.Artifact{LakeHash: hash, Bytes: a.Bytes, SHA256: a.SHA256, MD5Base64: a.MD5Base64}}
		byName[name] = a
	}
	acks, err := u.hosts.Upload(ctx, g.host, u.cacheKey, store, grants)
	if err != nil {
		return 0, 0, err
	}
	if len(acks) != len(grants) {
		return 0, 0, fmt.Errorf("host %s acknowledged another set of uploads", g.host)
	}
	// A failed readback excludes only that object. A malformed acknowledgment
	// still invalidates the entire response before we record anything.
	var readbackErr error
	var verified []Entry
	uploaded, reconciled := 0, 0
	for name, grant := range grants {
		ack, ok := acks[name]
		if !ok || ack.TicketID != grant.TicketID || ack.Status != "needs-verification" ||
			!(ack.HTTPStatus >= 200 && ack.HTTPStatus < 300 || ack.HTTPStatus == http.StatusPreconditionFailed) {
			return 0, 0, fmt.Errorf("host %s upload acknowledgment differs", g.host)
		}
		a := byName[name]
		if ack.HTTPStatus == http.StatusPreconditionFailed {
			// An existing object proves nothing about its bytes: read it back.
			if err := u.readback(ctx, u.repo.artifactKey(lakemap.LakeHash(a.Name)), a); err != nil {
				if readbackErr == nil {
					readbackErr = err
				}
				continue
			}
			reconciled++
		} else {
			uploaded++
		}
		verified = append(verified, a.entry())
	}
	if err := u.ledger.Record(verified); err != nil {
		return 0, 0, err
	}
	return uploaded, reconciled, readbackErr
}

// readback downloads an existing object and requires its size, SHA-256 and MD5.
func (u *uploader) readback(ctx context.Context, key string, a Artifact) error {
	body, object, err := u.repo.store.Get(ctx, key, "")
	if err != nil {
		return fmt.Errorf("existing object verification failed: %w", err)
	}
	defer body.Close()
	sha, sum := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(sha, sum), io.LimitReader(body, a.Bytes+1))
	if err != nil {
		return fmt.Errorf("existing object read failed: %w", err)
	}
	if n != a.Bytes || (object.Size != 0 && object.Size != a.Bytes) ||
		hex.EncodeToString(sha.Sum(nil)) != a.SHA256 || base64.StdEncoding.EncodeToString(sum.Sum(nil)) != a.MD5Base64 {
		return fmt.Errorf("%w: the existing object %s has other bytes", ErrLedgerConflict, key)
	}
	return nil
}
