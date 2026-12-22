package coord

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/protobuf/proto"
)

func TestLocateBoundsPeersAndResponseBytes(t *testing.T) {
	s := New(nil)
	for i := range 8 {
		r, err := s.RegisterWorker(t.Context(), &pb.RegisterReq{GrpcAddress: fmt.Sprintf("worker:%d", i), BlobAddress: "http://" + strings.Repeat("a", 1000), InstanceId: fmt.Sprint(i)})
		if err != nil {
			t.Fatal(err)
		}
		paths := make([]string, 4096)
		for j := range paths {
			paths[j] = fmt.Sprintf("/head/%d", j)
		}
		if _, err := s.Announce(t.Context(), &pb.AnnounceReq{WorkerId: r.WorkerId, Paths: paths}); err != nil {
			t.Fatal(err)
		}
	}
	paths := make([]string, 4096)
	for j := range paths {
		paths[j] = fmt.Sprintf("/head/%d", j)
	}
	resp, err := s.Locate(t.Context(), &pb.LocateReq{Paths: paths, MaxPeers: 4, ExcludeWorkerId: 1})
	if err != nil {
		t.Fatal(err)
	}
	if proto.Size(resp) > 4*missing.MaxBytes {
		t.Fatalf("unbounded response: %d", proto.Size(resp))
	}
	for _, list := range resp.PeersByPath {
		if len(list.Peers) > 4 {
			t.Fatal("too many peers")
		}
		for _, p := range list.Peers {
			if p.WorkerId == 1 {
				t.Fatal("returned excluded worker")
			}
		}
	}
}
