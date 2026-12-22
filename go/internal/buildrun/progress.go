package buildrun

import (
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// progressSampler turns coordinator status into the attempt's progress
// snapshot. The coordinator deletes an evicted worker with its completion
// count, and never reuses a worker ID. The sampler keeps the largest count of
// each present ID and folds the IDs that disappear into retired totals, so the
// totals never fall and the map holds only present workers. Only Run's
// goroutine uses it.
type progressSampler struct {
	head                        string
	done                        map[int32]int64
	isHead                      map[int32]bool
	retiredHead, retiredWorkers int64
}

func newProgressSampler(headWorker string) *progressSampler {
	return &progressSampler{head: headWorker, done: map[int32]int64{}, isHead: map[int32]bool{}}
}

func (p *progressSampler) sample(status *pb.StatusResp, now time.Time) attempt.Progress {
	out := attempt.Progress{Version: attempt.ProgressVersion, ObservedAt: now.UTC()}
	present := map[int32]bool{}
	for _, w := range status.GetWorkers() {
		id := w.GetId()
		present[id] = true
		if _, seen := p.done[id]; !seen {
			p.isHead[id] = p.head != "" && w.GetGrpcAddr() == p.head
		}
		p.done[id] = max(p.done[id], int64(w.GetJobsDone()))
		group := &out.Workers
		if p.isHead[id] {
			group = &out.Head
		}
		group.Workers++
		group.Capacity += int64(max(w.GetCapacity(), 0))
		group.Assigned += int64(max(w.GetInUse(), 0))
	}
	for id, done := range p.done {
		if !present[id] {
			if p.isHead[id] {
				p.retiredHead += done
			} else {
				p.retiredWorkers += done
			}
			delete(p.done, id)
			delete(p.isHead, id)
		}
	}
	out.Head.JobsDone, out.Workers.JobsDone = p.retiredHead, p.retiredWorkers
	for id, done := range p.done {
		if p.isHead[id] {
			out.Head.JobsDone += done
		} else {
			out.Workers.JobsDone += done
		}
	}
	return out
}

// write records a snapshot. A failure is dropped: progress never changes the
// build or its result.
func (p *progressSampler) write(dir string, status *pb.StatusResp) {
	if p == nil || status == nil {
		return
	}
	_ = attempt.WriteProgress(dir, p.sample(status, time.Now()))
}
