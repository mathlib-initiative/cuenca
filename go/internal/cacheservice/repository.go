package cacheservice

import "github.com/mathlib-initiative/cuenca/go/internal/objectstore"

// repositoryCache owns the shared artifact namespace. A verified object in
// any package is available to Lake. Export grants still require the requesting
// project's own ledger and accepted map.
type repositoryCache struct {
	scope   string
	store   objectstore.Store
	public  bool
	ledgers []*Ledger
}

func (r *repositoryCache) artifactKey(hash string) string {
	return "artifacts/" + r.scope + "/" + hash + ".art"
}

// lookup parses the hash once across all project ledgers. The uploader
// compares the verified bytes. The gateway needs only the presence flag.
func (r *repositoryCache) lookup(hash string) (compact, bool) {
	if !lakeHashPattern.MatchString(hash) {
		return compact{}, false
	}
	key := parseHash(hash)
	for _, ledger := range r.ledgers {
		if entry, ok := ledger.lookup(key); ok {
			return entry, true
		}
	}
	return compact{}, false
}
