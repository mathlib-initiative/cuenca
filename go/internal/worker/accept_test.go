package worker

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAcceptOutputs(t *testing.T) {
	s := attemptWorker(t, "accept")
	c := &announcementRecorder{}
	s.coordCli = c
	s.workerID.Store(1)
	path := filepath.Join(s.cfg.LakeDir, "A.olean")
	run := func(script string) *pb.RunResp {
		t.Helper()
		r, err := s.Run(t.Context(), &pb.RunReq{Manifest: &pb.Manifest{AttemptId: s.cfg.AttemptID, Cmd: "/bin/sh", Args: []string{"-c", script, "sh", path}, Outputs: []string{path}}})
		if err != nil {
			t.Fatal(err)
		}
		if c.request != nil {
			t.Fatal("announced before head acceptance")
		}
		return r
	}
	accept := func(attempt, ticket string) error {
		_, err := s.AcceptOutputs(t.Context(), &pb.AcceptOutputsReq{AttemptId: attempt, OutputTicket: ticket})
		return err
	}
	peer := func() int {
		return cacheTestHTTP(t, s, http.MethodGet, "/artifact/A.olean", nil, map[string]string{artifactio.AcceptedHeader: "1"}).Code
	}
	if failed := run("true"); failed.ExecutorError == "" || failed.OutputTicket != "" {
		t.Fatalf("missing output: %v", failed)
	}
	lost := run(`printf lost > "$1"`)
	if lost.OutputTicket == "" || peer() != 412 {
		t.Fatal("tentative output visible to peer")
	}
	if r := cacheTestHTTP(t, s, http.MethodGet, "/artifact/A.olean", nil, nil); r.Code != 200 || r.Body.String() != "lost" {
		t.Fatal("head cannot download tentative result")
	}
	won := run(`printf good > "$1"`)
	if won.OutputTicket == "" || accept("other", won.OutputTicket) == nil || accept(s.cfg.AttemptID, lost.OutputTicket) == nil || c.request != nil {
		t.Fatal("stale ticket or wrong attempt accepted")
	}
	if err := accept(s.cfg.AttemptID, won.OutputTicket); err != nil {
		t.Fatal(err)
	}
	if c.request == nil || !slices.Equal(c.request.Paths, []string{path}) || peer() != 200 {
		t.Fatal("accepted result unavailable")
	}
	if accept(s.cfg.AttemptID, won.OutputTicket) == nil {
		t.Fatal("ticket reused")
	}
	if _, err := s.inventory.begin([]string{path}); err == nil {
		t.Fatal("late producer overwrote accepted input")
	}
}

func TestLosingProducerCannotBlessReplacement(t *testing.T) {
	s := attemptWorker(t, "loser")
	p := filepath.Join(s.cfg.LakeDir, "A.olean")
	batch, err := s.inventory.begin([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	put := func(body string) int {
		return cacheTestHTTP(t, s, http.MethodPut, "/artifact/A.olean", strings.NewReader(body), map[string]string{artifactio.RawSizeHeader: "4"}).Code
	}
	if put("race") != 409 {
		t.Fatal("installed over running compiler")
	}
	if err := os.WriteFile(p, []byte("lost"), 0600); err != nil {
		t.Fatal(err)
	}
	r := &pb.RunResp{Outputs: []string{p}}
	s.inventory.finish(batch, &pb.Manifest{}, r)
	for range 2 {
		out, err := s.missingPage(t.Context(), &pb.PrecheckReq{InventoryVersion: missing.VerifiedVersion}, &closure.Expansion{Head: []string{p}, Worker: []string{p}}, newPositiveCache(nil), nil)
		if err != nil || len(out.GetPackedMissing()) == 0 || len(out.VerifyIndices) != 0 {
			t.Fatalf("reused losing file: %v %v", out, err)
		}
	}
	if put("x") == 204 || put("extra") == 204 {
		t.Fatal("wrong size installed")
	}
	cacheTestContents(t, p, "lost")
	if put("good") != 204 {
		t.Fatal("cannot replace losing file")
	}
	if _, err := s.AcceptOutputs(t.Context(), &pb.AcceptOutputsReq{AttemptId: s.cfg.AttemptID, OutputTicket: r.OutputTicket}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("late acceptance: %v", err)
	}
	cacheTestContents(t, p, "good")
	if s.inventory.get(p).phase != ready {
		t.Fatal("replacement missing")
	}
}

func TestInventorySelectsOnlyInheritedFiles(t *testing.T) {
	s := attemptWorker(t, "inherit")
	paths := []string{}
	for _, name := range []string{"absent.olean", "cached.olean", "received.olean"} {
		paths = append(paths, filepath.Join(s.cfg.LakeDir, name))
	}
	if err := os.WriteFile(paths[1], []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.receiveAccepted(t.Context(), paths[2], func(context.Context) (io.Reader, func(), error) { return strings.NewReader("ok"), func() {}, nil }); err != nil {
		t.Fatal(err)
	}
	exp := &closure.Expansion{Head: paths, Worker: paths}
	for _, store := range []bool{false, true} {
		want := []uint32{1}
		if store {
			s.inputCache = testWorkerInputCache(t)
			want = []uint32{0, 1}
		}
		out, err := s.missingPage(t.Context(), &pb.PrecheckReq{InventoryVersion: missing.VerifiedVersion}, exp, newPositiveCache(nil), nil)
		if err != nil || !slices.Equal(out.VerifyIndices, want) {
			t.Fatalf("identity requests: %v %v", out, err)
		}
		got, err := missing.Decode(out.PackedMissing)
		if err != nil || !slices.Equal(got, paths[:2]) {
			t.Fatal(got, err)
		}
	}
}

func TestAcceptedTransferConfined(t *testing.T) {
	s := attemptWorker(t, "confined")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.cfg.LakeDir, "escape")); err != nil {
		t.Fatal(err)
	}
	for name, headers := range map[string]map[string]string{
		"A.olean":      {artifactio.RawSizeHeader: "2"},
		"M.setup.json": {"X-Head-Lake-Dir": "/head/.lake"},
	} {
		for _, dir := range []string{"escape", "escape/new"} {
			resp := cacheTestHTTP(t, s, http.MethodPut, "/artifact/"+dir+"/"+name, strings.NewReader("{}"), headers)
			if resp.Code/100 == 2 {
				t.Fatalf("accepted %s/%s", dir, name)
			}
		}
		if resp := cacheTestHTTP(t, s, http.MethodPut, "/artifact/new/"+name, strings.NewReader("{}"), headers); resp.Code/100 != 2 {
			t.Fatalf("refused new/%s: %d %s", name, resp.Code, resp.Body)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("wrote outside root: %v %v", entries, err)
	}
}
