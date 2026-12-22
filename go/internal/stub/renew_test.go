package stub

import (
	"context"
	"errors"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type renewingCoordinator struct {
	pb.CoordinatorServiceClient
	calls atomic.Int32
	fail  bool
}

func (c *renewingCoordinator) Renew(ctx context.Context, req *pb.ReleaseReq, _ ...grpc.CallOption) (*pb.ReleaseResp, error) {
	c.calls.Add(1)
	if req.AssignmentId != "assignment" || req.WorkerId != 7 || req.AttemptId != "build" {
		return nil, errors.New("wrong assignment identity")
	}
	if c.fail {
		return nil, errors.New("lease lost")
	}
	return &pb.ReleaseResp{Ok: true}, nil
}
func TestAssignmentRenewalAndCancellation(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "healthy", true: "lost"}[fail], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				client := &renewingCoordinator{fail: fail}
				stop := renewAssignment(ctx, client, &pb.AssignResp{WorkerId: 7, AssignmentId: "assignment", AttemptId: "build", LeaseTtlNs: int64(3 * time.Second)}, cancel)
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if fail {
					if ctx.Err() == nil || client.calls.Load() != 1 {
						t.Fatalf("lost assignment was not cancelled: %v calls=%d", ctx.Err(), client.calls.Load())
					}
				} else if ctx.Err() != nil || client.calls.Load() < 9 {
					t.Fatalf("healthy job not renewed: %v calls=%d", ctx.Err(), client.calls.Load())
				}
				cancel(nil)
				stop()
				calls := client.calls.Load()
				time.Sleep(5 * time.Second)
				if client.calls.Load() != calls {
					t.Fatal("renewal continued after release")
				}
			})
		})
	}
}
func TestLegacyAssignmentDoesNotCallRenew(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	stop := renewAssignment(ctx, nil, &pb.AssignResp{}, cancel)
	stop()
}
