package stub

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func TestUploadRejectionIncludesBoundedQuotedReason(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "M.setup.json")
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 413, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("setup exceeds limit\ninjected log" + strings.Repeat("x", 10000)))}, nil
	})}
	_, err := uploadOne(t.Context(), client, "http://worker", &pb.HeadRoots{LakeHome: dir}, path)
	if err == nil || !strings.Contains(err.Error(), "status 413") || !strings.Contains(err.Error(), "setup exceeds limit\\ninjected log") || strings.Contains(err.Error(), "\n") || len(err.Error()) > 4600 {
		t.Fatalf("unbounded or missing reason: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type interruptedBody struct{}

func (interruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestInterruptedDownloadPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "result.olean")
	if err := os.WriteFile(dst, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(io.MultiReader(strings.NewReader("partial"), interruptedBody{}))}, nil
	})}
	if _, err := downloadOne(t.Context(), client, "http://worker", dir, dst, ""); err == nil {
		t.Fatal("interrupted download succeeded")
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "original" {
		t.Fatalf("output changed: %q, %v", got, err)
	}
}

func TestTransferCountsAllCompletedBytes(t *testing.T) {
	ready, finish := make(chan struct{}), make(chan struct{})
	result := make(chan int64, 1)
	go func() {
		n, err := transferEach(context.Background(), []string{"one"}, func(context.Context, string) (int64, error) {
			close(ready)
			<-finish
			return 123, nil
		})
		if err != nil {
			t.Error(err)
		}
		result <- n
	}()
	<-ready
	close(finish)
	if got := <-result; got != 123 {
		t.Fatalf("bytes = %d, want 123", got)
	}
}

func TestManifestRejectsTrailingJSON(t *testing.T) {
	for _, raw := range []string{`{"a":1} {"a":2}`, `{"a":1} garbage`} {
		var v struct {
			A int `json:"a"`
		}
		if err := jsonUnmarshal([]byte(raw), &v); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

// Each cancelled callback must return before transferEach reports its total.
func TestTransferErrorWaitsForInFlightWork(t *testing.T) {
	var finished atomic.Int64
	_, _ = transferEach(t.Context(), []string{"a", "b", "c"}, func(context.Context, string) (int64, error) {
		finished.Add(1)
		return 0, io.ErrUnexpectedEOF
	})
	if finished.Load() != 3 {
		t.Fatal("transfer returned with pending work")
	}
}
