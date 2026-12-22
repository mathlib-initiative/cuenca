package stub

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type missingListCoordinator struct{ localCoordinator }

func (c *missingListCoordinator) Assign(context.Context, *pb.AssignReq, ...grpc.CallOption) (*pb.AssignResp, error) {
	return &pb.AssignResp{WorkerId: 1, GrpcAddress: "worker:1", BlobAddress: "http://worker"}, nil
}

type oldMissingListWorker struct {
	pb.WorkerServiceClient
	missing         []string
	prechecks, runs int
}

func (w *oldMissingListWorker) Precheck(_ context.Context, req *pb.PrecheckReq, _ ...grpc.CallOption) (*pb.PrecheckResp, error) {
	w.prechecks++
	if req.InventoryVersion != missing.VerifiedVersion {
		return nil, fmt.Errorf("unexpected missing list negotiation: %v", req)
	}
	// Old protobuf readers ignore the missing-list request fields.
	return &pb.PrecheckResp{Missing: w.missing}, nil
}

func (w *oldMissingListWorker) Run(context.Context, *pb.RunReq, ...grpc.CallOption) (*pb.RunResp, error) {
	w.runs++
	return nil, fmt.Errorf("unsupported worker must not execute")
}

func TestCompactSchemaRejectsOldMissingListWorker(t *testing.T) {
	for _, warm := range []bool{false, true} {
		t.Run(fmt.Sprintf("warm=%v", warm), func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := ResolveConfig(Config{Workspace: dir, LakeDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			node := filepath.Join(dir, "Root.json")
			if err := os.WriteFile(node, []byte(`{"schema":1,"imports":[]}`), 0600); err != nil {
				t.Fatal(err)
			}
			w := &oldMissingListWorker{}
			if !warm {
				w.missing = []string{filepath.Join(dir, "missing.olean")}
			}
			c := &missingListCoordinator{}
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
			})}
			clients := &Clients{Coord: c, HTTP: client, GetWorker: func(string) (pb.WorkerServiceClient, error) { return w, nil }}
			m := &pb.Manifest{Schema: ManifestSchema, Closure: node}
			applyHeadRoots(m, cfg)
			j := &job{ctx: t.Context(), cfg: cfg, clients: clients, coord: c, m: m, closureNode: node,
				log: slog.New(slog.NewTextHandler(io.Discard, nil)), started: time.Now()}
			code, done := j.tryOnWorker()
			if code != 71 || done || w.prechecks != 1 || w.runs != 0 || c.releases != 1 {
				t.Fatalf("unsupported worker: code=%d done=%v prechecks=%d runs=%d releases=%d", code, done, w.prechecks, w.runs, c.releases)
			}
		})
	}
}

type missingListPeerCoordinator struct{ pb.CoordinatorServiceClient }

func (c missingListPeerCoordinator) Locate(_ context.Context, req *pb.LocateReq, _ ...grpc.CallOption) (*pb.LocateResp, error) {
	out := &pb.LocateResp{PeersByPath: map[string]*pb.PeerList{}}
	for _, path := range req.Paths {
		out.PeersByPath[path] = &pb.PeerList{Peers: []*pb.PeerLoc{{WorkerId: 2, Url: "http://peer"}}}
	}
	return out, nil
}

type missingListTransferWorker struct {
	pb.WorkerServiceClient
	node, artifact string
	prechecks      int
}

func (w *missingListTransferWorker) Precheck(context.Context, *pb.PrecheckReq, ...grpc.CallOption) (*pb.PrecheckResp, error) {
	w.prechecks++
	if w.prechecks == 1 {
		return &pb.PrecheckResp{InventoryVersion: missing.VerifiedVersion, UnknownClosures: []string{w.node}}, nil
	}
	packed, err := missing.Encode([]string{w.artifact})
	return &pb.PrecheckResp{InventoryVersion: missing.VerifiedVersion, PackedMissing: packed}, err
}

func (w *missingListTransferWorker) PeerFetch(_ context.Context, req *pb.PeerFetchReq, _ ...grpc.CallOption) (*pb.PeerFetchResp, error) {
	if len(req.Items) != 1 {
		return nil, fmt.Errorf("expected one transfer per page")
	}
	switch req.Items[0].HeadPath {
	case w.node:
		return &pb.PeerFetchResp{Fetched: 1, Bytes: 111}, nil
	case w.artifact:
		return &pb.PeerFetchResp{Fetched: 1, Bytes: 222}, nil
	default:
		return nil, fmt.Errorf("unexpected path: %s", req.Items[0].HeadPath)
	}
}

func TestMissingListCountsNodePeerTransfersSeparately(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "Root.json")
	if err := os.WriteFile(node, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	w := &missingListTransferWorker{node: filepath.Join(dir, "Dep.json"), artifact: filepath.Join(dir, "Dep.olean")}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	j := &job{ctx: t.Context(), m: &pb.Manifest{Schema: 2}, closureNode: node,
		headRoots: &pb.HeadRoots{LakeHome: dir}, worker: w, coord: missingListPeerCoordinator{}, blobClient: client,
		assign: &pb.AssignResp{WorkerId: 1, BlobAddress: "http://worker"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if code, ok := j.handleMissingList(); code != 0 || !ok {
		t.Fatalf("missing list: %d %v", code, ok)
	}
	if j.closureFetched != 1 || j.closureFetchedBytes != 111 || j.peerCount != 2 || j.bytesPeer != 333 {
		t.Fatalf("node transfers=%d/%d total=%d/%d", j.closureFetched, j.closureFetchedBytes, j.peerCount, j.bytesPeer)
	}
}

type missingListReplyServer struct {
	pb.UnimplementedWorkerServiceServer
	reply *pb.PrecheckResp
}

func (s missingListReplyServer) Precheck(context.Context, *pb.PrecheckReq) (*pb.PrecheckResp, error) {
	return s.reply, nil
}

func TestMissingListReceiveLimitBeforeDecode(t *testing.T) {
	path := strings.Repeat("x", missing.MaxBytes-16)
	packed, err := missing.Encode([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		reply *pb.PrecheckResp
		code  codes.Code
	}{
		{"maximum valid page", &pb.PrecheckResp{InventoryVersion: missing.VerifiedVersion, PackedMissing: packed}, codes.OK},
		{"oversized old reply", &pb.PrecheckResp{Missing: []string{strings.Repeat("x", missing.MaxBytes+2048)}}, codes.ResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lis := bufconn.Listen(64 << 10)
			t.Cleanup(func() { lis.Close() })
			server := grpc.NewServer()
			pb.RegisterWorkerServiceServer(server, missingListReplyServer{reply: tc.reply})
			go server.Serve(lis)
			t.Cleanup(server.Stop)
			conn, err := grpc.NewClient("passthrough:///missing", grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			j := &job{ctx: t.Context(), m: &pb.Manifest{Schema: 2}, worker: pb.NewWorkerServiceClient(conn)}
			reply, err := j.precheckMissingPage(0)
			if status.Code(err) != tc.code {
				t.Fatalf("got %v, want %v", err, tc.code)
			}
			if tc.code == codes.OK {
				paths, err := missing.Decode(reply.PackedMissing)
				if err != nil || len(paths) != 1 || paths[0] != path {
					t.Fatal("valid near-limit page rejected")
				}
			}
		})
	}
}
