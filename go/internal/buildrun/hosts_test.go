package buildrun

import (
	"reflect"
	"testing"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func TestHostStatsOrderAndUnits(t *testing.T) {
	got := hostStats(map[string]*pb.MetricsTotals{
		"worker-10": {Jobs: 1, TRunS: 0.0004},
		"":          {Jobs: 2, BytesUploaded: -5},
		"worker-2":  {Jobs: 3, BytesUploaded: 30, BytesPeerFetched: 20, BytesDownloaded: 10, TUploadS: 1, TPeerFetchS: 0.5, TDownloadS: 0.25, TRunS: 12.3456},
		"head":      {Jobs: 4, TRunS: 2},
		"worker-3":  {Jobs: 0},
		"idle":      nil,
	})
	want := []HostStats{
		{Participant: "head", Jobs: 4, RunMS: 2000},
		{Participant: "worker-2", Jobs: 3, BytesFromHead: 30, BytesFromPeers: 20, BytesToHead: 10, TransferMS: 1750, RunMS: 12346},
		{Participant: "worker-10", Jobs: 1},
		{Participant: "", Jobs: 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hostStats =\n%+v\nwant\n%+v", got, want)
	}
}
