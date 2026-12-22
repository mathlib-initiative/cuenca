package hostservice

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/diaglog"
)

type rotatingLogResponse struct {
	*httptest.ResponseRecorder
	rotate func()
}

func (w *rotatingLogResponse) Write(p []byte) (int, error) {
	if w.rotate != nil {
		rotate := w.rotate
		w.rotate = nil
		rotate()
	}
	return w.ResponseRecorder.Write(p)
}

func TestLiveWorkerLogRotationAbortsIncompleteResponse(t *testing.T) {
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	handle := strings.Repeat("a", 64)
	path := filepath.Join(service.State, "execution", handle, "worker.log")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	log, err := diaglog.Open(path, diaglog.Limits{Prefix: 64, Tail: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if _, err := io.WriteString(log, strings.Repeat("x", 192)); err != nil {
		t.Fatal(err)
	}
	handler, err := service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/workers/"+handle+"/log", nil)
	r.Header.Set("Test-Role", asController)
	w := &rotatingLogResponse{ResponseRecorder: httptest.NewRecorder(), rotate: func() {
		if _, err := io.WriteString(log, strings.Repeat("y", 1024)); err != nil {
			t.Fatal(err)
		}
	}}
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler {
			t.Fatalf("incomplete live log looked successful: %v", recovered)
		}
		size, err := strconv.Atoi(w.Header().Get("Content-Length"))
		if err != nil || size <= w.Body.Len() {
			t.Fatalf("missing snapshot response length: %d bytes, %q", w.Body.Len(), w.Header())
		}
	}()
	handler.ServeHTTP(w, r)
}
