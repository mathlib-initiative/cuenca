package stub_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/h2cutil"
	"github.com/mathlib-initiative/cuenca/go/internal/stub"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

type intercept func(*http.Request) (*http.Response, error)

func (f intercept) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The first compiler succeeds but its download fails. Both workers can
// still contain a file by that name. Only the second may advertise it.
func TestOnlyHeadAcceptedRetryIsLocated(t *testing.T) {
	const build = "accept-retry"
	addr, coord := e2eCoord(t)
	head, _ := filepath.EvalSymlinks(t.TempDir())
	workers := map[int32]string{}
	for _, name := range []string{"first", "second"} {
		root, _ := filepath.EvalSymlinks(t.TempDir())
		_, id := e2eWorker(t, addr, coord, build, name, root, root)
		workers[id] = name
		if err := os.WriteFile(filepath.Join(root, "producer"), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(head, "A.olean")
	manifest := filepath.Join(t.TempDir(), "m.json")
	stub.WriteTestManifest(t, head, manifest, map[string]any{"job_id": "A", "cmd": "/bin/sh", "args": []string{"-c", `cat producer > "$1"`, "sh", out}, "env": map[string]string{}, "inputs": []string{}, "outputs": []string{out}})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	locate := func() []*pb.PeerLoc {
		r, err := coord.Locate(ctx, &pb.LocateReq{AttemptId: build, Paths: []string{out}})
		if err != nil {
			t.Error(err)
			return nil
		}
		return r.PeersByPath[out].GetPeers()
	}
	httpClient := h2cutil.NewClient(time.Second * 10)
	base := httpClient.Transport
	defer base.(*http.Transport).CloseIdleConnections()
	var gets atomic.Int32
	httpClient.Transport = intercept(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" && r.URL.Path == "/artifact/A.olean" {
			if len(locate()) != 0 {
				t.Error("worker exposed tentative output")
			}
			if gets.Add(1) == 1 {
				return nil, errors.New("first output download lost")
			}
		}
		return base.RoundTrip(r)
	})
	cfg := stub.Config{CoordinatorAddr: addr, AttemptID: build, Workspace: head, LakeDir: head}
	code, fault := stub.Run(ctx, cfg, &stub.Clients{HTTP: httpClient}, slog.Default(), manifest, io.Discard, io.Discard)
	if code != 0 || fault || gets.Load() != 2 {
		t.Fatalf("retry failed: code=%d fault=%v gets=%d", code, fault, gets.Load())
	}
	peers := locate()
	data, err := os.ReadFile(out)
	if err != nil || len(peers) != 1 || string(data) != workers[peers[0].WorkerId] {
		t.Fatalf("winner %q, peers %v, err %v", data, peers, err)
	}
}
