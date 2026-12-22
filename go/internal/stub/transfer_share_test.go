package stub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/worker"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

type shareCountingListener struct {
	net.Listener
	read atomic.Int64
}

func (l *shareCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &shareCountingConn{Conn: conn, read: &l.read}, nil
}

type shareCountingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c *shareCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// Concurrent jobs upload one input to a real worker through the production
// client. How many requests share depends on timing, so the test checks what
// holds for every outcome: each upload succeeds, the file is correct, every
// upload is either sent or shared, the worker received exactly the bytes the
// stub reports as sent, and no unsent body reached the wire. The worker's own
// tests prove that concurrent identical requests do share.
func TestConcurrentSharedUploadsToWorker(t *testing.T) {
	const jobs = 8
	head, _ := filepath.EvalSymlinks(t.TempDir())
	workerLake, _ := filepath.EvalSymlinks(t.TempDir())
	path := filepath.Join(head, "build", "A.olean")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	content := make([]byte, 0, 1<<20)
	for block := sha256.Sum256([]byte("real")); len(content) < cap(content); block = sha256.Sum256(block[:]) {
		content = append(content, block[:]...)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	d := inputcache.Descriptor{Path: "build/A.olean", SHA256: fmt.Sprintf("%x", sha256.Sum256(content)), Size: int64(len(content))}

	w, err := worker.New(worker.Config{AttemptID: "shared-upload", Workspace: workerLake, LakeDir: workerLake, Toolchain: "/bin", ToolchainRoot: "/", Slots: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &shareCountingListener{Listener: ln}
	server := w.BlobServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := newH2CClient("")
	t.Cleanup(client.CloseIdleConnections)
	roots := &pb.HeadRoots{AttemptId: "shared-upload", LakeHome: head}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	results := make(chan uploadTotals, jobs)
	errs := make(chan error, jobs)
	for range jobs {
		go func() {
			totals, err := uploadFromHeadVerified(ctx, client, "http://"+ln.Addr().String(), roots, []string{path}, map[string]inputcache.Descriptor{path: d})
			errs <- err
			results <- totals
		}()
	}
	var total uploadTotals
	for range jobs {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		r := <-results
		total.sent += r.sent
		total.shared += r.shared
		total.restored += r.restored
	}
	installed, err := os.ReadFile(filepath.Join(workerLake, d.Path))
	if err != nil || !bytes.Equal(installed, content) {
		t.Fatalf("worker file: %d bytes, %v", len(installed), err)
	}
	if total.sent%d.Size != 0 || total.sent < d.Size || total.sent/d.Size+total.shared != jobs || total.restored != 0 {
		t.Fatalf("totals %+v for %d uploads of %d bytes", total, jobs, d.Size)
	}
	metrics, err := w.GetMetrics(ctx, &pb.GetMetricsReq{})
	if err != nil || metrics.BytesUploadedIn != total.sent {
		t.Fatalf("worker received %d bytes, stub sent %d (%v)", metrics.GetBytesUploadedIn(), total.sent, err)
	}
	// The content is incompressible, so each sent body is about d.Size wire
	// bytes and each shared upload only its headers.
	if wire := listener.read.Load(); wire < total.sent || wire >= total.sent+jobs*(16<<10) {
		t.Fatalf("server read %d wire bytes for %d sent bytes", wire, total.sent)
	}
	t.Logf("sent %d, shared %d of %d uploads", total.sent/d.Size, total.shared, jobs)
}

// The production blob client and upload path against a real HTTP/2 cleartext
// server. A worker that answers restored or shared before reading receives no
// body bytes, although the stub's compressor reads the file. A worker without
// the origin header reads the body, and an origin header is ignored on an
// upload that did not ask to share.
func TestSharedUploadSendsBodyOnlyWhenWorkerReadsIt(t *testing.T) {
	head := t.TempDir()
	path := filepath.Join(head, "A.olean")
	content := make([]byte, 0, 1<<20)
	for block := sha256.Sum256(nil); len(content) < cap(content); block = sha256.Sum256(block[:]) {
		content = append(content, block[:]...)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	d := inputcache.Descriptor{Path: "A.olean", SHA256: fmt.Sprintf("%x", sha256.Sum256(content)), Size: int64(len(content))}

	var reply atomic.Value // the origin the server claims; "" reads the body
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := reply.Load().(string)
		shared := r.Header.Get(inputcache.ShareHeader) == "1"
		if shared && r.Header.Get(artifactio.RawSizeHeader) != fmt.Sprint(d.Size) && (r.Header.Get(inputcache.DigestHeader) != d.SHA256 || r.Header.Get(inputcache.SizeHeader) != fmt.Sprint(d.Size)) {
			t.Error("shared upload without its input identity")
		}
		if origin == "" || !shared {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("read body: %v", err)
			}
		}
		if origin != "" {
			w.Header().Set(inputcache.OriginHeader, origin)
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	server.Protocols = new(http.Protocols)
	server.Protocols.SetHTTP1(true)
	server.Protocols.SetUnencryptedHTTP2(true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &shareCountingListener{Listener: ln}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := newH2CClient("")
	t.Cleanup(client.CloseIdleConnections)
	roots := &pb.HeadRoots{LakeHome: head}
	blob := "http://" + ln.Addr().String()

	for _, tc := range []struct {
		name, origin string
		descriptors  map[string]inputcache.Descriptor
		wantSent     int64
		wantShared   int64
		wantRestored int64
		bodyOnWire   bool
	}{
		{"restored", inputcache.OriginRestored, map[string]inputcache.Descriptor{path: d}, 0, 0, 1, false},
		{"shared", inputcache.OriginShared, map[string]inputcache.Descriptor{path: d}, 0, 1, 0, false},
		{"old-worker", "", map[string]inputcache.Descriptor{path: d}, d.Size, 0, 0, true},
		{"shared-by-provenance", inputcache.OriginShared, nil, 0, 1, 0, false},
		{"unshared-ignores-origin", inputcache.OriginShared, nil, d.Size, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := path
			if tc.name == "unshared-ignores-origin" {
				path = filepath.Join(head, "A.trace")
				if err := os.WriteFile(path, content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			reply.Store(tc.origin)
			before := listener.read.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			totals, err := uploadFromHeadVerified(ctx, client, blob, roots, []string{path}, tc.descriptors)
			if err != nil {
				t.Fatal(err)
			}
			if totals.sent != tc.wantSent || totals.shared != tc.wantShared || totals.restored != tc.wantRestored {
				t.Fatalf("totals %+v", totals)
			}
			if reused := totals.sharedBytes + totals.restoredBytes; reused != d.Size-tc.wantSent {
				t.Fatalf("reused bytes %d", reused)
			}
			wire := listener.read.Load() - before
			if tc.bodyOnWire != (wire >= d.Size) || (!tc.bodyOnWire && wire >= 32<<10) {
				t.Fatalf("server read %d wire bytes for a %d-byte input", wire, d.Size)
			}
		})
	}
}
