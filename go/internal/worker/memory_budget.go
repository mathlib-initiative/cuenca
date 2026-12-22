package worker

import "github.com/mathlib-initiative/cuenca/go/internal/hostslots"

// memoryBudget is the host admission budget of a job with the head's
// estimate (RunReq.memory_estimate_bytes). The estimate only spaces jobs;
// an unknown or invalid one reserves nothing.
func (s *Server) memoryBudget(estimate int64) hostslots.Budget {
	return s.memory.Budget(estimate)
}
