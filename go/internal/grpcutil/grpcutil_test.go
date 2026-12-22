package grpcutil_test

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type waitingCoordinator struct {
	pb.UnimplementedCoordinatorServiceServer
	started chan struct{}
	stopped chan struct{}
}

func (s *waitingCoordinator) Assign(ctx context.Context, _ *pb.AssignReq) (*pb.AssignResp, error) {
	close(s.started)
	<-ctx.Done()
	close(s.stopped)
	return nil, ctx.Err()
}

type answeringCoordinator struct {
	pb.UnimplementedCoordinatorServiceServer
	calls atomic.Int32
}

func (s *answeringCoordinator) Status(context.Context, *pb.StatusReq) (*pb.StatusResp, error) {
	s.calls.Add(1)
	return &pb.StatusResp{}, nil
}

// A server with a build capability runs no handler for a call without it.
func TestBuildCapabilityGuardsEveryCall(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	lis := bufconn.Listen(1 << 20)
	defer lis.Close()
	s := grpc.NewServer(grpcutil.ServerOptions(token)...)
	defer s.Stop()
	service := &answeringCoordinator{}
	pb.RegisterCoordinatorServiceServer(s, service)
	go s.Serve(lis)
	dialer := grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() })
	for name, test := range map[string]struct {
		option grpc.DialOption
		code   codes.Code
	}{
		"none":  {grpcutil.BuildCredentials(""), codes.Unauthenticated},
		"wrong": {grpcutil.BuildCredentials(strings.Repeat("0", 64)), codes.Unauthenticated},
		"right": {grpcutil.BuildCredentials(token), codes.OK},
	} {
		conn, err := grpcutil.Dial("passthrough:///test", dialer, test.option)
		if err != nil {
			t.Fatal(err)
		}
		before := service.calls.Load()
		_, err = pb.NewCoordinatorServiceClient(conn).Status(t.Context(), &pb.StatusReq{})
		conn.Close()
		if status.Code(err) != test.code {
			t.Fatalf("%s: %v", name, err)
		}
		if ran := service.calls.Load() != before; ran != (test.code == codes.OK) {
			t.Fatalf("%s: the handler ran: %v", name, ran)
		}
	}
}

func TestStopServerCancelsBlockedAssignment(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	defer lis.Close()
	s := grpc.NewServer()
	defer s.Stop()
	service := &waitingCoordinator{started: make(chan struct{}), stopped: make(chan struct{})}
	pb.RegisterCoordinatorServiceServer(s, service)
	go s.Serve(lis)
	conn, err := grpcutil.Dial("passthrough:///test", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return lis.Dial()
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go pb.NewCoordinatorServiceClient(conn).Assign(ctx, &pb.AssignReq{})
	select {
	case <-service.started:
	case <-ctx.Done():
		t.Fatal("assignment did not start")
	}
	grpcutil.StopServer(s, 10*time.Millisecond)
	select {
	case <-service.stopped:
	case <-ctx.Done():
		t.Fatal("shutdown did not cancel assignment")
	}
}
