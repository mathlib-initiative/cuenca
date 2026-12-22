package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

// These fixtures invoke handlers directly: no subprocess or network listener.
func artifactGETWorker(t *testing.T) *Server {
	t.Helper()
	root := filepath.Join(t.TempDir(), "lake")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Workspace: filepath.Dir(root), LakeDir: root, BaseEnv: []string{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func artifactGET(t *testing.T, s *Server, path string, compressed bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/artifact/"+path, nil)
	if compressed {
		r.Header.Set("Accept-Encoding", "zstd")
	}
	w := httptest.NewRecorder()
	s.BlobMux().ServeHTTP(w, r)
	return w
}

func TestArtifactGETConfinesSymlinksAndPreservesCacheLayout(t *testing.T) {
	s := artifactGETWorker(t)
	build := filepath.Join(s.cfg.LakeDir, "packages", "mathlib", ".lake", "build")
	if err := os.MkdirAll(build, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(build, "M.olean"), []byte("cached module"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("packages/mathlib/.lake/build", filepath.Join(s.cfg.LakeDir, "restored")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(s.cfg.LakeDir), "private")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "M.olean"), []byte("dummy private bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"escape": "../private", "absolute": outside} {
		if err := os.Symlink(target, filepath.Join(s.cfg.LakeDir, name)); err != nil {
			t.Fatal(err)
		}
		if w := artifactGET(t, s, name+"/M.olean", false); w.Code != http.StatusNotFound || bytes.Contains(w.Body.Bytes(), []byte("private bytes")) {
			t.Fatalf("escaping link served: %d %q", w.Code, w.Body)
		}
	}
	for _, compressed := range []bool{false, true} {
		w := artifactGET(t, s, "restored/M.olean", compressed)
		if w.Code != http.StatusOK {
			t.Fatalf("cache layout rejected: %d %q", w.Code, w.Body)
		}
		body := w.Body.Bytes()
		if compressed {
			decoder, err := zstd.NewReader(nil)
			if err != nil {
				t.Fatal(err)
			}
			body, err = decoder.DecodeAll(body, nil)
			decoder.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if string(body) != "cached module" {
			t.Fatalf("artifact bytes: %q", body)
		}
	}
}

func TestArtifactGETRejectsSpecialFilesWithoutBlocking(t *testing.T) {
	s := artifactGETWorker(t)
	path := filepath.Join(s.cfg.LakeDir, "pipe")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- artifactGET(t, s, "pipe", false) }()
	select {
	case w := <-done:
		if w.Code != http.StatusNotFound {
			t.Fatalf("FIFO accepted: %d", w.Code)
		}
	case <-time.After(time.Second):
		// Release an accidentally blocking implementation before failing.
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0)
		if err == nil {
			unix.Close(fd)
		}
		t.Fatal("artifact GET blocked opening a FIFO")
	}
	if err := os.Mkdir(filepath.Join(s.cfg.LakeDir, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if w := artifactGET(t, s, "directory", false); w.Code != http.StatusNotFound {
		t.Fatalf("directory accepted: %d", w.Code)
	}
}

func TestArtifactGETPinsRootAcrossReplacement(t *testing.T) {
	s := artifactGETWorker(t)
	if err := os.WriteFile(filepath.Join(s.cfg.LakeDir, "M"), []byte("original root"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.cfg.LakeDir, s.cfg.LakeDir+"-retained"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.cfg.LakeDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.cfg.LakeDir, "M"), []byte("replacement root"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := artifactGET(t, s, "M", false); w.Code != http.StatusOK || w.Body.String() != "original root" {
		t.Fatalf("root changed: %d %q", w.Code, w.Body)
	}
}

func TestArtifactGETConfinesConcurrentSymlinkReplacement(t *testing.T) {
	s := artifactGETWorker(t)
	if err := os.WriteFile(filepath.Join(s.cfg.LakeDir, "safe"), []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(s.cfg.LakeDir), "private"), []byte("dummy secret"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(s.cfg.LakeDir, "alias")
	if err := os.Symlink("safe", alias); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errors := make(chan error, 1)
	wg.Go(func() {
		for i := range 300 {
			target := "safe"
			if i%2 == 0 {
				target = "../private"
			}
			if err := os.Symlink(target, alias+"-next"); err != nil {
				errors <- err
				return
			}
			if err := os.Rename(alias+"-next", alias); err != nil {
				errors <- err
				return
			}
		}
	})
	defer wg.Wait()
	for range 300 {
		w := artifactGET(t, s, "alias", false)
		if w.Code != http.StatusNotFound && (w.Code != http.StatusOK || w.Body.String() != "safe") {
			t.Fatalf("link race escaped root: %d %q", w.Code, w.Body)
		}
	}
	wg.Wait()
	select {
	case err := <-errors:
		t.Fatal(err)
	default:
	}
}

type growingArtifactResponse struct {
	*httptest.ResponseRecorder
	path string
	once sync.Once
	err  error
}

func (w *growingArtifactResponse) Write(p []byte) (int, error) {
	w.once.Do(func() {
		var f *os.File
		f, w.err = os.OpenFile(w.path, os.O_APPEND|os.O_WRONLY, 0)
		if w.err == nil {
			_, w.err = f.WriteString("new bytes")
			f.Close()
		}
	})
	return w.ResponseRecorder.Write(p)
}

func TestArtifactGETBoundsConcurrentFileGrowth(t *testing.T) {
	s := artifactGETWorker(t)
	path := filepath.Join(s.cfg.LakeDir, "M")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	w := &growingArtifactResponse{ResponseRecorder: httptest.NewRecorder(), path: path}
	s.BlobMux().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/artifact/M", nil))
	if w.err != nil {
		t.Fatal(w.err)
	}
	if w.Code != http.StatusOK || w.Body.String() != "original" || w.Header().Get("Content-Length") != "8" {
		t.Fatalf("GET streamed growth: %d %q", w.Code, w.Body)
	}
}

func TestArtifactGETRootClosesOnShutdownAndListenFailure(t *testing.T) {
	for _, listenFailure := range []bool{false, true} {
		s := artifactGETWorker(t)
		if listenFailure {
			s.cfg.GRPCAddr = "missing-port"
			if err := s.Serve(context.Background()); err == nil {
				t.Fatal("invalid listener succeeded")
			}
		} else {
			s.Close()
		}
		if _, err := s.artifactRoot.Open("M"); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("root remains open: %v", err)
		}
		s.Close() // Closing an already stopped worker remains safe.
	}
}

func TestArtifactGETCreatesLegacyEmptyRoot(t *testing.T) {
	base := t.TempDir()
	s, err := New(Config{Workspace: base, LakeDir: filepath.Join(base, "lake"), BaseEnv: []string{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if w := artifactGET(t, s, "not-created", false); w.Code != http.StatusNotFound {
		t.Fatalf("empty root: %d", w.Code)
	}
}
