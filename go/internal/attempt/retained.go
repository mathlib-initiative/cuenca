package attempt

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
)

// Retained is an attempt whose record the store keeps.
type Retained struct {
	Name  string
	Ended bool
}

// Retained lists the attempts of a cache key whose records the store keeps,
// by name: the attempts that have not ended, and the ended attempts that the
// controller has not released. The controller releases a head attempt only
// after publication of its native outputs, or when it has nothing to
// publish. A record that cannot be read gives an error, because its cache
// key is not known.
func (s *Store) Retained(cacheKey string) ([]Retained, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "records"))
	if err != nil {
		return nil, err
	}
	list := []Retained{}
	for _, e := range entries {
		if !ValidName(e.Name()) {
			continue
		}
		record, err := s.Load(e.Name())
		if errors.Is(err, ErrUnknown) {
			// Released since the listing.
			continue
		}
		if err != nil {
			return nil, err
		}
		if record.Spec.CacheKey != cacheKey {
			continue
		}
		status, err := s.Inspect(e.Name())
		if errors.Is(err, ErrUnknown) {
			continue
		}
		if err != nil {
			return nil, err
		}
		list = append(list, Retained{Name: e.Name(), Ended: status.State == StateEnded})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// Names lists the names of the records that the store keeps, in order. An
// accepted attempt and a released attempt change the list.
func (s *Store) Names() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "records"))
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if ValidName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// EndMarked reports whether an attempt has its end mark. The mark comes
// when its process ends it, or when an inspection finds its process gone.
func (s *Store) EndMarked(name string) bool {
	return ValidName(name) && exists(filepath.Join(s.dir(name), "ended"))
}
