package worker

import (
	"context"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// missingPage scans stable candidates. Files uploaded after one page cannot
// shift the cursor for the next page. Unknown closure nodes must be resolved first.
func (s *Server) missingPage(ctx context.Context, req *pb.PrecheckReq, exp *closure.Expansion, pc *positiveCache, tr *pathmap.PathTranslator) (*pb.PrecheckResp, error) {
	out := &pb.PrecheckResp{InventoryVersion: req.InventoryVersion, ExpandedCount: int32(len(exp.Head))}
	if !exp.Complete() {
		if req.Cursor != 0 {
			return nil, status.Error(codes.FailedPrecondition, "closure changed during the missing list")
		}
		end, err := missing.BatchEnd(exp.Unknown, 0)
		if err != nil {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		out.UnknownClosures = exp.Unknown[:end]
		return out, nil
	}
	total := uint64(len(req.Paths) + len(exp.Head))
	if req.Cursor > total {
		return nil, status.Error(codes.InvalidArgument, "missing list cursor outside closure")
	}
	var page []string
	size := 0
	cursor := req.Cursor
	for cursor < total {
		if cursor%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, status.FromContextError(err).Err()
			}
		}
		var head, worker string
		if cursor < uint64(len(req.Paths)) {
			head = req.Paths[cursor]
			worker = tr.TranslateString(head)
		} else {
			i := cursor - uint64(len(req.Paths))
			head, worker = exp.Head[i], exp.Worker[i]
		}
		// One producer per artifact. A late Run cannot overwrite an input.
		var have, verify bool
		if inputcache.Eligible(head) {
			state, err := s.inventory.reserve(worker)
			if err != nil {
				return nil, err
			}
			have = state.phase == ready
			if !have {
				// Request identities only when there are existing bytes to reuse.
				verify = s.inputCache != nil || (state.phase != rejected && pc.has(worker))
			}
		} else {
			if cursor >= uint64(len(req.Paths)) {
				return nil, status.Error(codes.FailedPrecondition, "unsupported import artifact for verified inventory")
			}
			have = pc.has(worker)
		}
		if !have {
			cost := len(head) + 16
			if cost > missing.MaxBytes {
				return nil, status.Error(codes.ResourceExhausted, "missing list path too large")
			}
			if len(page) == missing.MaxPaths || size+cost > missing.MaxBytes {
				break
			}
			if verify {
				out.VerifyIndices = append(out.VerifyIndices, uint32(len(page)))
			}
			page = append(page, head)
			size += cost
		}
		cursor++
	}
	packed, err := missing.Encode(page)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	out.PackedMissing, out.NextCursor, out.More = packed, cursor, cursor < total
	if req.Cursor == 0 && !out.More && len(page) == 0 {
		s.announce(ctx, []string{req.Closure, missing.ReadyKey(req.Closure)})
	}
	s.log.Info("missing list page", "closure", req.Closure, "cursor", req.Cursor,
		"next_cursor", cursor, "missing", len(page), "packed_bytes", len(packed), "path_bytes", size, "more", out.More)
	return out, nil
}
