package buildrun

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// HostStats sums the job reports of one participant of the build: the jobs
// that its worker ran and the data that moved for them. The head
// participant is "head" and a worker host is "worker-N", the Nth entry of
// Result.WorkerHosts. An empty participant holds the jobs of workers that
// named none. Times are job time in milliseconds: jobs that overlap add up,
// so a sum can exceed the duration of the build.
type HostStats struct {
	Participant string `json:"participant"`
	Jobs        int64  `json:"jobs"`
	// BytesFromHead are the inputs that the head sent to the worker,
	// BytesFromPeers the inputs that the worker fetched from other workers,
	// and BytesToHead the outputs that the head fetched from the worker.
	BytesFromHead  int64 `json:"bytes_from_head"`
	BytesFromPeers int64 `json:"bytes_from_peers"`
	BytesToHead    int64 `json:"bytes_to_head"`
	// TransferMS is the time of those three transfers, RunMS the time of
	// the compiler runs on the worker.
	TransferMS int64 `json:"transfer_ms"`
	RunMS      int64 `json:"run_ms"`
}

// hostStats orders the coordinator's sums: the head, the worker hosts by
// number, then any other participant by name.
func hostStats(totals map[string]*pb.MetricsTotals) []HostStats {
	out := make([]HostStats, 0, len(totals))
	for participant, t := range totals {
		if t == nil || t.Jobs <= 0 {
			continue
		}
		out = append(out, HostStats{
			Participant:    participant,
			Jobs:           int64(t.Jobs),
			BytesFromHead:  max(t.BytesUploaded, 0),
			BytesFromPeers: max(t.BytesPeerFetched, 0),
			BytesToHead:    max(t.BytesDownloaded, 0),
			TransferMS:     milliseconds(t.TUploadS + t.TPeerFetchS + t.TDownloadS),
			RunMS:          milliseconds(t.TRunS),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := participantOrder(out[i].Participant), participantOrder(out[j].Participant)
		if a != b {
			return a < b
		}
		return out[i].Participant < out[j].Participant
	})
	return out
}

// participantOrder gives "head" 0, "worker-N" N, and other names a rank after every worker.
func participantOrder(participant string) int {
	if participant == workspace.HeadParticipant {
		return 0
	}
	if n, ok := strings.CutPrefix(participant, "worker-"); ok {
		if i, err := strconv.Atoi(n); err == nil && i > 0 && workspace.WorkerParticipant(i) == participant {
			return i
		}
	}
	return math.MaxInt
}

func milliseconds(seconds float64) int64 {
	if !(seconds > 0) {
		return 0
	}
	return int64(min(math.Round(seconds*1000), math.MaxInt64/2))
}
