package coord

import (
	"context"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// metricsFanoutTimeout bounds the wait for every worker's GetMetrics
// response, so that one slow worker does not stall Metrics.
const metricsFanoutTimeout = 5 * time.Second

// pullWorkerMetrics calls GetMetrics on every registered worker in parallel,
// so the wait does not grow with the number of workers. A worker that fails
// or times out has a nil entry in the result, and Metrics still succeeds:
// worker metrics serve observability only.
func pullWorkerMetrics(parent context.Context, dialOpts []grpc.DialOption, addrs map[int32]string) map[string]*pb.WorkerMetricsSnapshot {
	out := make(map[string]*pb.WorkerMetricsSnapshot, len(addrs))
	if len(addrs) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(parent, metricsFanoutTimeout)
	defer cancel()

	var mu sync.Mutex
	var wg sync.WaitGroup
	for id, addr := range addrs {
		wg.Go(func() {
			snap := dialAndGetMetrics(ctx, dialOpts, addr)
			mu.Lock()
			out[strconv.Itoa(int(id))] = snap
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

func dialAndGetMetrics(ctx context.Context, dialOpts []grpc.DialOption, addr string) *pb.WorkerMetricsSnapshot {
	conn, err := grpcutil.Dial(addr, dialOpts...)
	if err != nil {
		return nil
	}
	defer conn.Close()
	client := pb.NewWorkerServiceClient(conn)
	snap, err := client.GetMetrics(ctx, &pb.GetMetricsReq{})
	if err != nil {
		return nil
	}
	return snap
}
