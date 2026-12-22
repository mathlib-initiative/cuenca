package worker

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"sync"

	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An inventory belongs to a single worker process and attempt. The head
// chooses the winning execution. The worker owns its bytes and their origin.
type inventory struct {
	mu      sync.RWMutex
	paths   map[string]fileState
	tickets map[string]*outputBatch
}

type phase uint8

const (
	unknown phase = iota // absent or inherited
	writing
	tentative // stopped writer, including failed and unacknowledged runs
	reserved  // claimed for input, no proof of identity yet
	rejected  // reserved with a local losing output, never trust a stat
	ready     // accepted execution, authoritative transfer or verified content
)

func (p phase) claimed() bool { return p == reserved || p == rejected || p == ready }

type fileState struct {
	phase    phase
	producer *outputBatch
	identity *inputcache.Descriptor // only known for digest-verified bytes
}
type outputBatch struct {
	ticket      string
	local, head []string
	closure     string
}

func (v *inventory) get(path string) fileState {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.paths[path]
}
func (v *inventory) set(path string, state fileState) {
	if v.paths == nil {
		v.paths = make(map[string]fileState)
	}
	v.paths[path] = state
}

// Retrying on the same worker is valid after a failed try or lost reply.
// A late producer must never overwrite a dependency already in use.
func (v *inventory) begin(local []string) (*outputBatch, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, path := range local {
		if path != filepath.Clean(path) {
			return nil, status.Error(codes.InvalidArgument, "unclean output path")
		}
		state := v.paths[path].phase
		if state == writing || (inputcache.Eligible(path) && state.claimed()) {
			return nil, status.Error(codes.FailedPrecondition, "output already being written or consumed")
		}
	}
	batch := &outputBatch{local: local}
	for _, path := range local {
		if old := v.paths[path].producer; old != nil {
			delete(v.tickets, old.ticket)
		}
		v.set(path, fileState{phase: writing, producer: batch})
	}
	return batch, nil
}
func (v *inventory) finish(batch *outputBatch, m *pb.Manifest, result *pb.RunResp) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, path := range batch.local {
		v.set(path, fileState{phase: tentative, producer: batch})
	}
	if result == nil || len(result.Outputs) == 0 {
		return
	}
	batch.head = result.Outputs
	batch.closure = m.Closure
	batch.ticket = rand.Text()
	if v.tickets == nil {
		v.tickets = make(map[string]*outputBatch)
	}
	v.tickets[batch.ticket] = batch
	result.OutputTicket = batch.ticket
}

// A consumer may start only after the head has chosen a result. A pending
// ticket here was lost or another producer won. Revoke it before replacing
// any member of its batch. Both precheck and actual installs take this path.
func (v *inventory) reserve(path string) (fileState, error) {
	if state := v.get(path); state.phase.claimed() {
		return state, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	state := v.paths[path]
	switch state.phase {
	case writing:
		return fileState{}, status.Error(codes.FailedPrecondition, "input still has a local writer")
	case tentative:
		delete(v.tickets, state.producer.ticket)
		state = fileState{phase: rejected}
	case unknown:
		state = fileState{phase: reserved}
	}
	v.set(path, state)
	return state, nil
}

// installed follows a successful atomic install or a matching digest.
// The caller must reserve the path before opening or replacing its bytes.
func (v *inventory) installed(path string, d *inputcache.Descriptor) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.set(path, fileState{phase: ready, identity: d})
}

func (v *inventory) accept(ticket string) *outputBatch {
	v.mu.Lock()
	defer v.mu.Unlock()
	batch := v.tickets[ticket]
	if batch != nil {
		delete(v.tickets, ticket)
		for _, path := range batch.local {
			v.set(path, fileState{phase: ready})
		}
	}
	return batch
}

// AcceptOutputs promotes exactly the worker-generated output set. No caller
// supplies paths. Announcement serves locality only, after the head commit.
func (s *Server) AcceptOutputs(ctx context.Context, req *pb.AcceptOutputsReq) (*pb.AcceptOutputsResp, error) {
	if err := s.checkAttempt(req.GetAttemptId()); err != nil {
		return nil, err
	}
	batch := s.inventory.accept(req.GetOutputTicket())
	if batch == nil {
		return nil, status.Error(codes.FailedPrecondition, "unknown or superseded output ticket")
	}
	announced := batch.head
	if batch.closure != "" {
		announced = append([]string{batch.closure}, announced...)
	}
	s.announce(ctx, announced)
	return &pb.AcceptOutputsResp{}, nil
}
