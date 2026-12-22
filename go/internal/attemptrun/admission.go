package attemptrun

import (
	"fmt"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
)

// Admission reads the late workers of an attempt (attempt.Store.Admit). Each
// call reads the admission file and the peers file again: a worker host that
// joined the cluster after the build started has its endpoint only in the
// newer peers file. The attempt's frozen spec bounds the list.
func Admission(store *attempt.Store, spec attempt.Spec, peersFile string) func() ([]buildrun.LateWorker, error) {
	return func() ([]buildrun.LateWorker, error) {
		list, err := store.Admitted(spec.Name)
		if err != nil || len(list) == 0 {
			return nil, err
		}
		if err := spec.ValidAdmission(list); err != nil {
			return nil, err
		}
		peers, err := LoadPeers(peersFile)
		if err != nil {
			return nil, err
		}
		late := make([]buildrun.LateWorker, 0, len(list))
		for _, w := range list {
			endpoint, ok := peers[w.Name]
			if !ok {
				return nil, fmt.Errorf("the late worker host %s is not in the peers file", w.Name)
			}
			late = append(late, buildrun.LateWorker{Endpoint: endpoint, Slots: w.Slots})
		}
		return late, nil
	}
}
