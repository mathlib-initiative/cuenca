// Package grpcutil holds the gRPC settings that every control-plane peer
// (coordinator, worker, stub) uses. All of them dial and serve with the same
// limits, so a peer can always receive a message that another peer can send.
package grpcutil

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// MaxMessageSize is the maximum gRPC message size in both directions.
//
// The gRPC default (4 MiB) is too small: a RunResp can carry 8 MiB of each
// compiler output stream (execution.MaxCapturedOutput). 64 MiB leaves
// headroom and still bounds the memory of one message.
const MaxMessageSize = 64 << 20 // 64 MiB

// Keepalive settings. A client pings every clientPingInterval, also on an
// idle connection. A half-open TCP connection (dead worker, lost NAT state)
// thus gives an error after about clientPingInterval+clientPingTimeout and
// does not hang a build. A server closes the connection of a client that
// pings more often than serverMinPingInterval (GOAWAY, ENHANCE_YOUR_CALM), so
// that value is below clientPingInterval.
const (
	clientPingInterval    = 30 * time.Second
	clientPingTimeout     = 20 * time.Second
	serverMinPingInterval = 10 * time.Second
)

// ServerOptions returns the options of every Cuenca gRPC server. A non-empty
// token is the build capability: every call must carry it (BuildCredentials),
// or it fails with Unauthenticated before its handler runs. An empty token
// checks nothing; only in-process tests and direct package users serve that
// way.
func ServerOptions(token string) []grpc.ServerOption {
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxMessageSize),
		grpc.MaxSendMsgSize(MaxMessageSize),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             serverMinPingInterval,
			PermitWithoutStream: true,
		}),
	}
	if token != "" {
		check := authorizer(token)
		opts = append(opts,
			grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if err := check(ctx); err != nil {
					return nil, err
				}
				return handler(ctx, req)
			}),
			grpc.ChainStreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				if err := check(stream.Context()); err != nil {
					return err
				}
				return handler(srv, stream)
			}))
	}
	return opts
}

// authorizer compares the bearer value of a call with the token. It compares
// digests in constant time, so the time does not depend on the token.
func authorizer(token string) func(context.Context) error {
	wanted := sha256.Sum256([]byte("Bearer " + token))
	return func(ctx context.Context) error {
		md, _ := metadata.FromIncomingContext(ctx)
		values := md.Get("authorization")
		if len(values) != 1 {
			return status.Error(codes.Unauthenticated, "the build capability is missing")
		}
		got := sha256.Sum256([]byte(values[0]))
		if subtle.ConstantTimeCompare(got[:], wanted[:]) != 1 {
			return status.Error(codes.Unauthenticated, "the build capability is wrong")
		}
		return nil
	}
}

// buildCredentials sends the build capability with every call. The transport
// is plaintext inside the private overlay (go/docs/SPEC.md, section 2), so
// the credentials do not ask for transport security.
type buildCredentials string

func (c buildCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(c)}, nil
}

func (buildCredentials) RequireTransportSecurity() bool { return false }

// BuildCredentials makes a client send the build capability. An empty
// token adds nothing.
func BuildCredentials(token string) grpc.DialOption {
	if token == "" {
		return grpc.EmptyDialOption{}
	}
	return grpc.WithPerRPCCredentials(buildCredentials(token))
}

// DialOptions returns the options of every Cuenca gRPC client. The transport
// is plaintext, because all traffic stays on a trusted subnet
// (go/docs/SPEC.md, section 2). The extra options come last, so they override
// the defaults.
func DialOptions(extra ...grpc.DialOption) []grpc.DialOption {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(MaxMessageSize),
			grpc.MaxCallSendMsgSize(MaxMessageSize),
		),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                clientPingInterval,
			Timeout:             clientPingTimeout,
			PermitWithoutStream: true,
		}),
	}
	return append(opts, extra...)
}

// Dial returns a lazily-connecting client to addr with the standard
// options.
func Dial(addr string, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, DialOptions(extra...)...)
}

// StopServer lets active requests finish, then cancels them when grace expires.
// Assign and Run can wait indefinitely, so GracefulStop alone cannot bound shutdown.
func StopServer(s *grpc.Server, grace time.Duration) {
	done := make(chan struct{})
	go func() { s.GracefulStop(); close(done) }()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.Stop()
	}
}
