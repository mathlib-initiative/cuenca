package worker

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
)

func TestJobsThatMissTheSameFileShareOneTransfer(t *testing.T) {
	s := executionWorker(t)
	var requests atomic.Int32
	release := make(chan struct{})
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		<-release
		w.Header().Set(artifactio.AcceptedHeader, "1")
		w.Header().Set(artifactio.RawSizeHeader, "5")
		w.Write([]byte("olean"))
	}))
	defer peer.Close()
	s.httpClient = peer.Client()
	dst := filepath.Join(s.cfg.LakeDir, "build", "A.olean")
	type outcome struct {
		n   int64
		err error
	}
	results := make(chan outcome, 8)
	for range 8 {
		go func() {
			n, err := s.pullOnce(t.Context(), peer.URL+"/artifact/A.olean", dst)
			results <- outcome{n, err}
		}()
	}
	// The peer answers when seven callers wait for the transfer of the eighth.
	waitFor(t, func() bool { return s.pullsShared.Load() == 7 })
	close(release)
	var bytes int64
	for range 8 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		bytes += got.n
	}
	content, err := os.ReadFile(dst)
	if requests.Load() != 1 || bytes != 5 || err != nil || string(content) != "olean" {
		t.Fatalf("requests %d, bytes %d, content %q, %v", requests.Load(), bytes, content, err)
	}
	// A later miss of the file is a new transfer.
	if _, err := s.pullOnce(t.Context(), peer.URL+"/artifact/A.olean", dst); err != nil || requests.Load() != 2 {
		t.Fatalf("second transfer: requests %d, %v", requests.Load(), err)
	}
}

func TestAFailedSharedTransferIsPulledAgain(t *testing.T) {
	s := executionWorker(t)
	var requests atomic.Int32
	first := make(chan struct{})
	var once sync.Once
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-first
			http.Error(w, "gone", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(artifactio.AcceptedHeader, "1")
		w.Header().Set(artifactio.RawSizeHeader, "5")
		w.Write([]byte("olean"))
	}))
	defer peer.Close()
	defer once.Do(func() { close(first) })
	s.httpClient = peer.Client()
	dst := filepath.Join(s.cfg.LakeDir, "build", "B.olean")
	errs := make(chan error, 4)
	for range 4 {
		go func() {
			_, err := s.pullOnce(t.Context(), peer.URL+"/artifact/B.olean", dst)
			errs <- err
		}()
	}
	waitFor(t, func() bool { return s.pullsShared.Load() == 3 })
	once.Do(func() { close(first) })
	failed := 0
	for range 4 {
		if err := <-errs; err != nil {
			failed++
		}
	}
	content, err := os.ReadFile(dst)
	// The caller that made the failed transfer reports it. The others pull
	// again: one of them transfers, and one that resumes after that transfer
	// ended transfers once more.
	if failed != 1 || requests.Load() < 2 || requests.Load() > 4 || err != nil || string(content) != "olean" {
		t.Fatalf("failed %d, requests %d, content %q, %v", failed, requests.Load(), content, err)
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the callers did not join the transfer")
		}
	}
}

func TestStalePeerHintCannotAuthorizeInput(t *testing.T) {
	s := executionWorker(t)
	dst := filepath.Join(s.cfg.LakeDir, "A.olean")
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(artifactio.AcceptedHeader) != "1" {
			t.Error("peer request did not require acceptance")
		}
		// A different process can answer at the same address. A file of
		// the expected size alone must not authorize an unverified pull.
		w.Header().Set(artifactio.RawSizeHeader, "4")
		w.Write([]byte("lost"))
	}))
	defer peer.Close()
	s.httpClient = peer.Client()
	if _, err := s.pullOnce(t.Context(), peer.URL+"/artifact/A.olean", dst); err == nil {
		t.Fatal("accepted a response without proof of acceptance")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) || s.inventory.get(dst).phase == ready {
		t.Fatalf("stale peer installed an input: %v", err)
	}
}

func TestPeerAcceptsTCPWithoutSendingHeaders(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, _ := listener.Accept()
		accepted <- conn
	}()
	c := peerClient(150 * time.Millisecond)
	c.Timeout = 4 * time.Second
	start := time.Now()
	_, err = c.Get("http://" + listener.Addr().String() + "/artifact/a")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("missing peer header deadline: %v", err)
	}
	if conn := <-accepted; conn != nil {
		conn.Close()
	}
}
