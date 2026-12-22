package stub

import (
	"fmt"
	"slices"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
)

// Bound the wire response before protobuf decoding.
func (j *job) precheckMissingPage(cursor uint64) (*pb.PrecheckResp, error) {
	return j.worker.Precheck(j.ctx, &pb.PrecheckReq{
		HeadRoots: j.headRoots, Paths: j.m.Inputs, Closure: j.closureNode,
		ClosureDigest: j.closureDigest, InventoryVersion: missing.VerifiedVersion,
		Cursor: cursor,
	}, grpc.MaxCallRecvMsgSize(missing.MaxBytes+1024))
}

// handleMissingList uploads only this job's recipe, then resolves closure nodes
// and materializes one bounded page of the missing list at a time. No expanded
// head DAG or complete missing-path array is retained by the stub.
func (j *job) handleMissingList() (int, bool) {
	t0 := time.Now()
	paths := append([]string{j.closureNode}, j.setupFiles...)
	n, err := uploadFromHead(j.ctx, j.blobClient, j.assign.BlobAddress, j.headRoots, paths)
	j.tUpload += time.Since(t0).Seconds()
	j.bytesUp += n
	if err != nil {
		j.log.Error("upload setup recipe", "error", err)
		return 71, false
	}
	var cursor uint64
	var previousUnknown []string
	for {
		t0 = time.Now()
		pre, err := j.precheckMissingPage(cursor)
		j.tPrecheck += time.Since(t0).Seconds()
		j.closureRounds++
		if err != nil {
			j.log.Error("missing list precheck", "error", err)
			return 71, false
		}
		if pre.InventoryVersion != missing.VerifiedVersion {
			j.log.Error("worker does not support bounded missing lists")
			return 71, false
		}
		j.verifyExisting = nil
		j.expandedInputs = pre.ExpandedCount
		if len(pre.UnknownClosures) > 0 {
			if cursor != 0 || slices.Equal(pre.UnknownClosures, previousUnknown) {
				j.log.Error("no progress resolving closure nodes")
				return 71, false
			}
			previousUnknown = pre.UnknownClosures
			j.preMissing = pre.UnknownClosures
			beforeCount, beforeBytes := j.peerCount, j.bytesPeer
			code, ok := j.materializeInputs()
			j.closureFetched += j.peerCount - beforeCount
			j.closureFetchedBytes += j.bytesPeer - beforeBytes
			if !ok {
				return code, false
			}
			continue
		}
		page, err := missing.Decode(pre.PackedMissing)
		if err != nil {
			j.log.Error("decode missing list", "error", err)
			return 71, false
		}
		if pre.More && pre.NextCursor <= cursor {
			j.log.Error("missing list cursor did not advance")
			return 71, false
		}
		if len(pre.Missing) != 0 {
			j.log.Error("unexpected unpacked missing list")
			return 71, false
		}
		j.missingPages++
		j.missingPackedBytes += len(pre.PackedMissing)
		j.missingPaths += int32(len(page))
		if len(pre.VerifyIndices) > 0 {
			j.verifyExisting = make(map[string]bool, len(pre.VerifyIndices))
			for _, index := range pre.VerifyIndices {
				if uint64(index) >= uint64(len(page)) {
					j.log.Error("invalid workspace identity index")
					return 71, false
				}
				j.verifyExisting[page[index]] = true
			}
		}
		j.preMissing = page
		if code, ok := j.materializeInputs(); !ok {
			return code, false
		}
		if !pre.More {
			break
		}
		cursor = pre.NextCursor
	}
	j.preMissing = nil
	j.log.Info("missing list complete", "job_id", j.m.JobId, "pages", j.missingPages,
		"packed_bytes", j.missingPackedBytes, "missing", j.missingPaths, "expanded", j.expandedInputs,
		"closure_rounds", j.closureRounds)
	return 0, true
}

// peerFetchBatched also bounds failure responses, whose paths duplicate the
// request. The coordinator limits peer candidates for each requested path.
func (j *job) peerFetchBatched(items []*pb.PeerFetchItem) (*pb.PeerFetchResp, error) {
	out := &pb.PeerFetchResp{}
	for start := 0; start < len(items); {
		end, size := start, 0
		for end < len(items) && end-start < missing.MaxPaths {
			n := len(items[end].HeadPath) + len(items[end].PeerBlobUrl) + len(items[end].Sha256) + 64
			if n > missing.MaxBytes {
				return nil, fmt.Errorf("peer-fetch item too large")
			}
			if size+n > missing.MaxBytes {
				break
			}
			size += n
			end++
		}
		resp, err := j.worker.PeerFetch(j.ctx, &pb.PeerFetchReq{HeadRoots: j.headRoots, Items: items[start:end]})
		if err != nil {
			return nil, err
		}
		out.Fetched += resp.Fetched
		out.Bytes += resp.Bytes
		out.Failed = append(out.Failed, resp.Failed...)
		start = end
	}
	return out, nil
}
