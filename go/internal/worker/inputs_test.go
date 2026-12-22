package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/zstdpool"
)

// gatedSource is an input source that blocks until released.
type gatedSource struct {
	content        string
	entered        chan struct{}
	release        chan struct{}
	panics         bool
	calls          atomic.Int32
	enter, unblock sync.Once
}

func newGatedSource(content string) *gatedSource {
	return &gatedSource{content: content, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gatedSource) open(ctx context.Context) (io.Reader, func(), error) {
	g.calls.Add(1)
	g.enter.Do(func() { close(g.entered) })
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if g.panics {
		panic("source failed")
	}
	return strings.NewReader(g.content), func() {}, nil
}

func (g *gatedSource) free() { g.unblock.Do(func() { close(g.release) }) }

func readySource(content string, calls *atomic.Int32) inputSource {
	return func(context.Context) (io.Reader, func(), error) {
		calls.Add(1)
		return strings.NewReader(content), func() {}, nil
	}
}

type installed struct {
	n      int64
	origin inputOrigin
	err    error
}

func installAsync(s *Server, ctx context.Context, d inputcache.Descriptor, source inputSource) <-chan installed {
	out := make(chan installed, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				out <- installed{err: errors.New("panic")}
			}
		}()
		n, origin, err := s.installInput(ctx, d, source)
		out <- installed{n, origin, err}
	}()
	return out
}

func awaitInstall(t *testing.T, ch <-chan installed) installed {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("installation did not return")
		return installed{}
	}
}

func flightsLeft(s *Server) int {
	s.pullsMu.Lock()
	defer s.pullsMu.Unlock()
	return len(s.pulls)
}

// A failed, cancelled or panicking leader releases its flight. The waiter
// then leads with its own source and installs the right bytes.
func TestSharedInputWaiterTakesOverFromFailedLeader(t *testing.T) {
	for _, mode := range []string{"mismatch", "cancel", "panic"} {
		t.Run(mode, func(t *testing.T) {
			s := inputCacheWorker(t, "input-share-"+mode, testWorkerInputCache(t))
			d := testInputIdentity("Leader.olean", "verified")
			leader := newGatedSource("verified")
			switch mode {
			case "mismatch":
				leader.content = "tampered"
			case "panic":
				leader.panics = true
			}
			leaderCtx, cancelLeader := context.WithCancel(t.Context())
			defer cancelLeader()
			lead := installAsync(s, leaderCtx, d, leader.open)
			<-leader.entered
			var calls atomic.Int32
			wait := installAsync(s, t.Context(), d, readySource("verified", &calls))
			waitFor(t, func() bool { return s.pullsShared.Load() == 1 })
			if mode == "cancel" {
				cancelLeader()
			} else {
				leader.free()
			}
			if r := awaitInstall(t, lead); r.err == nil {
				t.Fatalf("leader succeeded: %+v", r)
			}
			r := awaitInstall(t, wait)
			if r.err != nil || r.origin != originReceived || calls.Load() != 1 {
				t.Fatalf("waiter: %+v, source calls %d", r, calls.Load())
			}
			cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "verified")
			if flightsLeft(s) != 0 {
				t.Fatal("a flight outlived its leader")
			}
		})
	}
}

// A waiter whose own request ends returns without disturbing the leader.
func TestSharedInputWaiterCancelLeavesLeader(t *testing.T) {
	s := inputCacheWorker(t, "input-share-waiter", testWorkerInputCache(t))
	d := testInputIdentity("Waiter.olean", "verified")
	leader := newGatedSource("verified")
	lead := installAsync(s, t.Context(), d, leader.open)
	<-leader.entered
	waiterCtx, cancelWaiter := context.WithCancel(t.Context())
	var calls atomic.Int32
	wait := installAsync(s, waiterCtx, d, readySource("verified", &calls))
	waitFor(t, func() bool { return s.pullsShared.Load() == 1 })
	cancelWaiter()
	if r := awaitInstall(t, wait); !errors.Is(r.err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("cancelled waiter: %+v, source calls %d", r, calls.Load())
	}
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("leader: %+v", r)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "verified")
}

// Past the wait limit a transfer fills from its own source while the leader
// still runs, and a restore-only lookup reports a miss.
func TestSharedInputWaitLimit(t *testing.T) {
	s := inputCacheWorker(t, "input-share-limit", testWorkerInputCache(t))
	s.inputShareWait = 20 * time.Millisecond
	d := testInputIdentity("Slow.olean", "verified")
	leader := newGatedSource("verified")
	defer leader.free()
	lead := installAsync(s, t.Context(), d, leader.open)
	<-leader.entered
	var calls atomic.Int32
	if r := awaitInstall(t, installAsync(s, t.Context(), d, readySource("verified", &calls))); r.err != nil || r.origin != originReceived || calls.Load() != 1 {
		t.Fatalf("fallback transfer: %+v, source calls %d", r, calls.Load())
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "verified")
	if r := awaitInstall(t, installAsync(s, t.Context(), d, nil)); !errors.Is(r.err, errInputMiss) {
		t.Fatalf("lookup past the limit: %+v", r)
	}
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil {
		t.Fatalf("leader: %+v", r)
	}
}

// Without a store, waiters share a live transfer, but a later request
// transfers again: the manager keeps no record of completed installations.
// With a store, a later request restores without opening its source.
func TestSharedInputLaterRequests(t *testing.T) {
	for _, withStore := range []bool{false, true} {
		t.Run(strconv.FormatBool(withStore), func(t *testing.T) {
			var store *inputcache.Store
			if withStore {
				store = testWorkerInputCache(t)
			}
			s := inputCacheWorker(t, "input-share-later-"+strconv.FormatBool(withStore), store)
			d := testInputIdentity("Later.olean", "verified")
			leader := newGatedSource("verified")
			lead := installAsync(s, t.Context(), d, leader.open)
			<-leader.entered
			var calls atomic.Int32
			wait := installAsync(s, t.Context(), d, readySource("verified", &calls))
			waitFor(t, func() bool { return s.pullsShared.Load() == 1 })
			leader.free()
			if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
				t.Fatalf("leader: %+v", r)
			}
			if r := awaitInstall(t, wait); r.err != nil || r.origin != originShared || r.n != 0 || calls.Load() != 0 {
				t.Fatalf("waiter: %+v, source calls %d", r, calls.Load())
			}
			want := originReceived
			if withStore {
				want = originRestored
			}
			if r := awaitInstall(t, installAsync(s, t.Context(), d, readySource("verified", &calls))); r.err != nil || r.origin != want {
				t.Fatalf("later request: %+v, want %s", r, want)
			}
			if got := s.inputs.shared.Load(); got != 1 {
				t.Errorf("shared count %d, want 1", got)
			}
		})
	}
}

// Another digest at the same path never joins; the last rename wins.
func TestSharedInputDifferentDigestNeverJoins(t *testing.T) {
	s := inputCacheWorker(t, "input-share-digest", testWorkerInputCache(t))
	first := testInputIdentity("Same.olean", "compiled-one")
	second := testInputIdentity(first.Path, "compiled-two")
	leader := newGatedSource("compiled-one")
	lead := installAsync(s, t.Context(), first, leader.open)
	<-leader.entered
	var calls atomic.Int32
	if r := awaitInstall(t, installAsync(s, t.Context(), second, readySource("compiled-two", &calls))); r.err != nil || r.origin != originReceived {
		t.Fatalf("other digest: %+v", r)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, first.Path), "compiled-two")
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("first digest: %+v", r)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, first.Path), "compiled-one")
	if s.pullsShared.Load() != 0 {
		t.Fatal("a different digest joined a transfer")
	}
}

// A request with the right digest but another size never joins: it fails on
// its own bytes, and a lookup with that size misses.
func TestSharedInputWrongSizeNeverJoins(t *testing.T) {
	s := inputCacheWorker(t, "input-share-size", testWorkerInputCache(t))
	d := testInputIdentity("Sized.olean", "verified")
	wrong := d
	wrong.Size++
	leader := newGatedSource("verified")
	lead := installAsync(s, t.Context(), d, leader.open)
	<-leader.entered
	var calls atomic.Int32
	if r := awaitInstall(t, installAsync(s, t.Context(), wrong, readySource("verified", &calls))); r.err == nil || r.origin == originShared || calls.Load() != 1 {
		t.Fatalf("wrong-size transfer: %+v, source calls %d", r, calls.Load())
	}
	if r := awaitInstall(t, installAsync(s, t.Context(), wrong, nil)); !errors.Is(r.err, errInputMiss) {
		t.Fatalf("wrong-size lookup: %+v", r)
	}
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("leader: %+v", r)
	}
	if s.pullsShared.Load() != 0 || s.inputs.shared.Load() != 0 {
		t.Fatal("a wrong-size request joined a transfer")
	}
	if r := awaitInstall(t, installAsync(s, t.Context(), wrong, nil)); !errors.Is(r.err, errInputMiss) {
		t.Fatalf("wrong-size lookup after the store holds the digest: %+v", r)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, d.Path), "verified")
}

// Identical content at two paths installs at both, and neither shares.
func TestSharedInputSameDigestDifferentPaths(t *testing.T) {
	s := inputCacheWorker(t, "input-share-paths", testWorkerInputCache(t))
	first := testInputIdentity("A.olean", "verified")
	second := testInputIdentity("B.olean", "verified")
	leader := newGatedSource("verified")
	lead := installAsync(s, t.Context(), first, leader.open)
	<-leader.entered
	var calls atomic.Int32
	if r := awaitInstall(t, installAsync(s, t.Context(), second, readySource("verified", &calls))); r.err != nil || r.origin == originShared {
		t.Fatalf("second path: %+v", r)
	}
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("first path: %+v", r)
	}
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, first.Path), "verified")
	cacheTestContents(t, filepath.Join(s.cfg.LakeDir, second.Path), "verified")
	if s.pullsShared.Load() != 0 || s.inputs.shared.Load() != 0 {
		t.Fatal("a different path joined a transfer")
	}
}

// An inherited copy is unverified at its first lookup. A
// follower that shares the leader's install finds the path current.
func TestSharedInputFollowerSeesFreshRestoredPath(t *testing.T) {
	s := inputCacheWorker(t, "input-share-restored", testWorkerInputCache(t))
	d := testInputIdentity("Restored.olean", "fresh-parent")
	dst := filepath.Join(s.cfg.LakeDir, d.Path)
	if err := os.WriteFile(dst, []byte("stale-parent"), 0600); err != nil {
		t.Fatal(err)
	}
	cacheTestAssertPrecheck(t, s, d.Path, true, inputcache.Version)
	leader := newGatedSource("fresh-parent")
	lead := installAsync(s, t.Context(), d, leader.open)
	<-leader.entered
	var calls atomic.Int32
	wait := installAsync(s, t.Context(), d, readySource("fresh-parent", &calls))
	waitFor(t, func() bool { return s.pullsShared.Load() == 1 })
	leader.free()
	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("leader: %+v", r)
	}
	if r := awaitInstall(t, wait); r.err != nil || r.origin != originShared || calls.Load() != 0 {
		t.Fatalf("follower: %+v, source calls %d", r, calls.Load())
	}
	cacheTestContents(t, dst, "fresh-parent")
	cacheTestAssertPrecheck(t, s, d.Path, false, inputcache.Version)
}

// A lookup and a verified peer pull join a head transfer of the same input.
func TestLookupAndPeerPullJoinTransfer(t *testing.T) {
	s := inputCacheWorker(t, "input-share-join", testWorkerInputCache(t))
	d := testInputIdentity("Joined.olean", "verified")
	leader := newGatedSource("verified")
	lead := installAsync(s, t.Context(), d, leader.open)
	<-leader.entered

	var peerRequests atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerRequests.Add(1)
		_, _ = io.WriteString(w, "verified")
	}))
	defer peer.Close()
	s.httpClient = peer.Client()
	pulled := make(chan error, 1)
	go func() {
		dst := filepath.Join(s.cfg.LakeDir, d.Path)
		_, err := s.pullOnceVerified(t.Context(), peer.URL+"/artifact/"+d.Path, dst, &d)
		pulled <- err
	}()
	looked := make(chan *httptest.ResponseRecorder, 1)
	go func() { looked <- cacheTestLookup(t, s, d) }()
	waitFor(t, func() bool { return s.pullsShared.Load() == 2 })
	leader.free()

	if r := awaitInstall(t, lead); r.err != nil || r.origin != originReceived {
		t.Fatalf("leader: %+v", r)
	}
	if err := <-pulled; err != nil || peerRequests.Load() != 0 {
		t.Fatalf("peer pull: %v, peer requests %d", err, peerRequests.Load())
	}
	response := <-looked
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"hits":["Joined.olean"]`) {
		t.Fatalf("lookup: status=%d body=%s", response.Code, response.Body)
	}
	if s.inputs.shared.Load() != 2 {
		t.Fatalf("shared count %d, want 2", s.inputs.shared.Load())
	}
}

// Requests without the share header keep the existing verified PUT, and setup
// files keep rejecting input identities.
func TestUnsharedRequestsKeepExistingPaths(t *testing.T) {
	s := inputCacheWorker(t, "input-share-legacy", testWorkerInputCache(t))
	d := testInputIdentity("Legacy.olean", "verified")
	response := cacheTestPut(t, s, d, "verified", true)
	if response.Code != http.StatusNoContent || response.Header().Get(inputcache.OriginHeader) != "" {
		t.Fatalf("legacy PUT: status=%d origin=%q", response.Code, response.Header().Get(inputcache.OriginHeader))
	}
	if s.inputs.received.Load()+s.inputs.restored.Load()+s.inputs.shared.Load() != 0 {
		t.Fatal("a legacy PUT used the input manager")
	}
	setup := cacheTestHTTP(t, s, http.MethodPut, "/artifact/build/A.setup.json", strings.NewReader("{}"), map[string]string{
		inputcache.DigestHeader: d.SHA256, inputcache.SizeHeader: strconv.FormatInt(d.Size, 10), inputcache.ShareHeader: "1",
	})
	if setup.Code != http.StatusBadRequest {
		t.Fatalf("setup PUT with an input identity: status=%d", setup.Code)
	}
}

type wireListener struct {
	net.Listener
	read atomic.Int64
}

func (l *wireListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &wireConn{Conn: conn, read: &l.read}, nil
}

type wireConn struct {
	net.Conn
	read *atomic.Int64
}

func (c *wireConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// gatedBody is a request body whose reads wait for a gate.
type gatedBody struct {
	mu    sync.Mutex
	data  []byte
	off   int
	gate  <-chan struct{}
	reads atomic.Int64
}

func (b *gatedBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	<-b.gate
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

func (b *gatedBody) Close() error { return nil }

// Sixteen identical shared PUTs over real HTTP/2 cleartext: one request's
// body crosses the wire, the others wait for it and send no body.
func TestSharedPUTSendsOneBodyOverH2C(t *testing.T) {
	const uploads = 16
	s := inputCacheWorker(t, "input-share-h2c", testWorkerInputCache(t))
	// Incompressible content, so wire bytes track body bytes.
	content := make([]byte, 0, 256<<10)
	for block := sha256.Sum256(nil); len(content) < cap(content); block = sha256.Sum256(block[:]) {
		content = append(content, block[:]...)
	}
	d := inputcache.Descriptor{Path: "build/A.olean", SHA256: fmt.Sprintf("%x", sha256.Sum256(content)), Size: int64(len(content))}
	var compressed bytes.Buffer
	encoder := zstdpool.GetEncoder(&compressed)
	if _, err := encoder.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zstdpool.PutEncoder(encoder); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &wireListener{Listener: ln}
	server := s.BlobServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := h2cutil.NewClient(0)
	client.Transport.(*http.Transport).ExpectContinueTimeout = time.Hour
	t.Cleanup(client.CloseIdleConnections)

	gate := make(chan struct{})
	var open sync.Once
	defer open.Do(func() { close(gate) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	bodies := make([]*gatedBody, uploads)
	type reply struct {
		status int
		origin string
		err    error
	}
	replies := make(chan reply, uploads)
	for i := range uploads {
		bodies[i] = &gatedBody{data: compressed.Bytes(), gate: gate}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+ln.Addr().String()+"/artifact/"+d.Path, bodies[i])
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = int64(compressed.Len())
		for name, value := range map[string]string{
			"Expect": "100-continue", "Content-Encoding": "zstd", attemptid.Header: s.cfg.AttemptID,
			inputcache.DigestHeader: d.SHA256, inputcache.SizeHeader: strconv.FormatInt(d.Size, 10), inputcache.ShareHeader: "1",
		} {
			req.Header.Set(name, value)
		}
		go func() {
			resp, err := client.Do(req)
			if err != nil {
				replies <- reply{err: err}
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			replies <- reply{resp.StatusCode, resp.Header.Get(inputcache.OriginHeader), nil}
		}()
	}
	// The leader's body waits at the gate until every other request waits.
	waitFor(t, func() bool { return s.pullsShared.Load() == uploads-1 })
	open.Do(func() { close(gate) })

	origins := map[string]int{}
	for range uploads {
		r := <-replies
		if r.err != nil || r.status != http.StatusNoContent {
			t.Fatalf("shared PUT: status %d, %v", r.status, r.err)
		}
		origins[r.origin]++
	}
	if origins[inputcache.OriginReceived] != 1 || origins[inputcache.OriginShared] != uploads-1 {
		t.Fatalf("origins %v", origins)
	}
	read := 0
	for _, body := range bodies {
		if body.reads.Load() != 0 {
			read++
		}
	}
	if read != 1 {
		t.Errorf("%d request bodies were read, want 1", read)
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.LakeDir, d.Path))
	if err != nil || !bytes.Equal(data, content) {
		t.Fatalf("installed %d bytes (%v), want the verified content", len(data), err)
	}
	if s.bytesUploadedIn.Load() != d.Size || s.inputs.received.Load() != 1 || s.inputs.shared.Load() != uploads-1 {
		t.Errorf("uploaded %d, received %d, shared %d", s.bytesUploadedIn.Load(), s.inputs.received.Load(), s.inputs.shared.Load())
	}
	wire, body := listener.read.Load(), int64(compressed.Len())
	if wire < body || wire >= body+64<<10 {
		t.Errorf("server read %d wire bytes for %d uploads of a %d-byte body", wire, uploads, body)
	}
	if flightsLeft(s) != 0 {
		t.Fatal("a flight outlived its requests")
	}
}
