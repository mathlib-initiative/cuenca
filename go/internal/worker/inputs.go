package worker

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/inputdigest"
)

// The worker can verify existing workspace bytes, restore from the input
// cache, or receive a head upload or peer pull. All jobs of a build
// write into one Lake directory, so jobs that start together miss the same
// files. installInput makes the bytes of one descriptor present at its
// destination once for all requests that need them at the same time.
//
// A transfer in progress is a flight, keyed by destination path, digest and
// size, so a request joins only a transfer of its exact declared identity.
// The first request runs inline, checks the workspace if asked, tries the
// persistent cache and opens its own source only on a miss. The other
// requests wait for the leader. When the leader succeeds they report shared
// content. When it fails, one of them leads in turn with its own source. A
// flight exists only while its leader runs; the manager keeps no record of
// completed installations, so Precheck uses the separate verified
// inventory to decide whether a path is current. A different digest at the same
// path never joins: its installation is independent and the last atomic
// rename wins, as for any other write.

// inputShareWait bounds how long a request waits for another request's
// transfer. After it, a transfer request fills from its own source and a
// lookup reports a miss.
const inputShareWait = time.Minute

// inputOrigin says how a request obtained verified content.
type inputOrigin string

const (
	originWorkspace inputOrigin = "workspace"
	originReceived  inputOrigin = inputcache.OriginReceived // this request transferred the bytes
	originRestored  inputOrigin = inputcache.OriginRestored // this request restored them from the persistent cache
	originShared    inputOrigin = inputcache.OriginShared   // another request installed them during this request
)

var (
	errInputMiss      = errors.New("input not in the persistent cache")
	errLeaderAborted  = errors.New("shared transfer ended without a result")
	errShareWaitLimit = errors.New("shared transfer wait limit reached")
)

// inputSource opens the network bytes of one input. It runs only in the
// request that owns them. release frees the reader after installation.
type inputSource func(ctx context.Context) (body io.Reader, release func(), err error)

// transferKey identifies a transfer in progress. A verified input sets all
// fields; a transfer without a digest sets only dst, so the two never share.
type transferKey struct {
	dst    string
	sha256 string
	size   int64
}

// inputCounters record each origin's requests and logical bytes: the decoded
// descriptor sizes, not the compressed traffic on the wire.
type inputCounters struct {
	received, receivedBytes atomic.Int64
	restored, restoredBytes atomic.Int64
	shared, sharedBytes     atomic.Int64
}

func (c *inputCounters) add(origin inputOrigin, size int64) {
	switch origin {
	case originReceived:
		c.received.Add(1)
		c.receivedBytes.Add(size)
	case originRestored:
		c.restored.Add(1)
		c.restoredBytes.Add(size)
	case originShared:
		c.shared.Add(1)
		c.sharedBytes.Add(size)
	}
}

// installInput makes d present at its destination under the Lake directory.
// A nil source restores only: a cache miss releases the flight and returns
// errInputMiss, and a wait past the limit also returns errInputMiss. With a
// source, a wait past the limit fills independently from that source.
func (s *Server) installInput(ctx context.Context, d inputcache.Descriptor, source inputSource) (int64, inputOrigin, error) {
	return s.installOrVerify(ctx, d, source, false)
}

// Concurrent consumers share the first hash check as well as any transfer.
// Only lookups may satisfy a request from an existing workspace file.
func (s *Server) installOrVerify(ctx context.Context, d inputcache.Descriptor, source inputSource, checkWorkspace bool) (int64, inputOrigin, error) {
	if err := d.Validate(); err != nil {
		return 0, "", err
	}
	dst, err := resolveUnderLakeDir(s.cfg.LakeDir, d.Path)
	if err != nil {
		return 0, "", err
	}
	if _, err := s.inventory.reserve(dst); err != nil {
		return 0, "", err
	}
	var origin inputOrigin
	fill := func() (int64, error) {
		if checkWorkspace {
			known := s.inventory.get(dst).identity
			if (known != nil && *known == d) || inputdigest.Matches(ctx, s.artifactRoot, d) {
				s.inventory.installed(dst, &d)
				origin = originWorkspace
				return 0, nil
			}
		}
		n, o, err := s.fillInput(ctx, d, dst, source)
		if err == nil {
			s.inventory.installed(dst, &d)
		}
		origin = o
		return n, err
	}
	wait := s.inputShareWait
	if wait <= 0 {
		wait = inputShareWait
	}
	n, shared, err := s.shareTransfer(ctx, transferKey{dst, d.SHA256, d.Size}, wait, fill)
	if errors.Is(err, errShareWaitLimit) {
		if source == nil {
			return 0, "", errInputMiss
		}
		n, err = fill()
	} else if err == nil && shared {
		origin = originShared
	}
	if err != nil {
		return n, "", err
	}
	s.inputs.add(origin, d.Size)
	return n, origin, nil
}

// fillInput restores d or receives it from source. The caller records its identity.
func (s *Server) fillInput(ctx context.Context, d inputcache.Descriptor, dst string, source inputSource) (int64, inputOrigin, error) {
	ok, err := s.inputCache.RestoreIn(ctx, d, s.artifactRoot, d.Path)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		s.log.Warn("input cache miss after restore error", "path", d.Path, "error", err)
	}
	if ok {
		return 0, originRestored, nil
	}
	if source == nil {
		return 0, "", errInputMiss
	}
	body, release, err := source(ctx)
	if err != nil {
		return 0, "", err
	}
	defer release()
	n, stored, err := s.inputCache.ReceiveIn(ctx, d, s.artifactRoot, d.Path, body)
	if stored {
		s.inputCacheStores.Add(1)
	}
	if err != nil {
		return n, "", err
	}
	return n, originReceived, nil
}

// shareTransfer runs lead once for the callers that use key at the same time.
// The leader runs inline, so its source and context stay those of its own
// request. A waiter returns when the leader succeeds, its own context ends or
// wait elapses (wait <= 0 waits without limit). A waiter whose leader failed
// tries again and can lead. A leader's panic or failure releases the flight.
// shared reports a result produced by another caller.
func (s *Server) shareTransfer(ctx context.Context, key transferKey, wait time.Duration, lead func() (int64, error)) (n int64, shared bool, err error) {
	var limit <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		limit = timer.C
	}
	for {
		s.pullsMu.Lock()
		flight := s.pulls[key]
		if flight == nil {
			flight = &pull{done: make(chan struct{})}
			if s.pulls == nil {
				s.pulls = map[transferKey]*pull{}
			}
			s.pulls[key] = flight
			s.pullsMu.Unlock()
			n, err = s.leadTransfer(key, flight, lead)
			return n, false, err
		}
		s.pullsMu.Unlock()
		s.pullsShared.Add(1)
		select {
		case <-flight.done:
			if flight.err == nil {
				return 0, true, nil
			}
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case <-limit:
			return 0, false, errShareWaitLimit
		}
	}
}

// leadTransfer runs lead and always releases the flight, also on a panic.
func (s *Server) leadTransfer(key transferKey, flight *pull, lead func() (int64, error)) (n int64, err error) {
	err = errLeaderAborted
	defer func() {
		flight.err = err
		s.pullsMu.Lock()
		delete(s.pulls, key)
		s.pullsMu.Unlock()
		close(flight.done)
	}()
	return lead()
}

// An accepted peer and the head both supply the single immutable value
// chosen for this path. Share their transfers even without a digest.
func (s *Server) receiveAccepted(ctx context.Context, dst string, source inputSource) (int64, bool, error) {
	if _, err := s.inventory.reserve(dst); err != nil {
		return 0, false, err
	}
	return s.shareTransfer(ctx, transferKey{dst: dst}, 0, func() (int64, error) {
		rel, err := filepath.Rel(s.cfg.LakeDir, dst)
		if err != nil {
			return 0, err
		}
		body, release, err := source(ctx)
		if err != nil {
			return 0, err
		}
		defer release()
		n, err := inputcache.InstallIn(ctx, s.artifactRoot, rel, body)
		if err == nil {
			s.inventory.installed(dst, nil)
		}
		return n, err
	})
}
