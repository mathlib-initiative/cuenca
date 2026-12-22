package stub

import (
	"context"
	"fmt"
	"time"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// A renewal failure cancels this try before its reservation can be reused.
// The normal retry policy for tries decides whether another worker may run it.
func renewAssignment(ctx context.Context, client pb.CoordinatorServiceClient, assignment *pb.AssignResp, cancel context.CancelCauseFunc) func() {
	if assignment.LeaseTtlNs <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	interval := max(time.Nanosecond, time.Duration(assignment.LeaseTtlNs)/3)
	go func() {
		defer close(done)
		timer := time.NewTicker(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				call, stop := context.WithTimeout(ctx, interval)
				result, err := client.Renew(call, &pb.ReleaseReq{WorkerId: assignment.WorkerId, AssignmentId: assignment.AssignmentId, AttemptId: assignment.AttemptId})
				stop()
				if err != nil || result == nil || !result.Ok {
					if ctx.Err() == nil {
						cancel(fmt.Errorf("assignment renewal failed: %v", err))
					}
					return
				}
			}
		}
	}()
	return func() { <-done }
}
