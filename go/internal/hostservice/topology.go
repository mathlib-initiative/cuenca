package hostservice

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// Topology is one signed view. Data is the exact byte string the operator
// signed. The unprivileged host service can stage it but cannot authorize it.
type Topology struct {
	Revision  int64  `json:"revision"`
	SHA256    string `json:"sha256"`
	Data      []byte `json:"data"`
	Signature []byte `json:"signature"`
}

// InstalledTopology is written by the root helper, never by PUT.
type InstalledTopology struct {
	Revision int64  `json:"revision"`
	SHA256   string `json:"sha256"`
	Complete bool   `json:"complete"`
}

const MaxTopologyBytes = 8 << 20

func (t *Topology) Valid() bool {
	return t != nil && t.Revision > 0 && len(t.Signature) > 0 && len(t.Data) > 0 &&
		fmt.Sprintf("%x", sha256.Sum256(t.Data)) == t.SHA256
}

func (t *Topology) Matches(v *InstalledTopology) bool {
	return v != nil && v.Complete && v.Revision == t.Revision && v.SHA256 == t.SHA256
}

func (s *Service) installedTopology() *InstalledTopology {
	if s.TopologyFile == "" {
		return nil
	}
	raw, err := os.ReadFile(s.TopologyFile)
	var v InstalledTopology
	if err != nil || json.Unmarshal(raw, &v) != nil || v.Revision < 1 || !buildcontext.DigestValid(v.SHA256) {
		return nil
	}
	return &v
}

func (s *Service) putTopology(w http.ResponseWriter, r *http.Request) {
	if s.TopologyInbox == "" {
		http.NotFound(w, r)
		return
	}
	var next Topology
	if err := buildcontext.Decode(http.MaxBytesReader(w, r.Body, MaxTopologyBytes), &next); err != nil || !next.Valid() {
		http.Error(w, "invalid topology", http.StatusBadRequest)
		return
	}
	data, err := json.Marshal(next)
	if err == nil && len(data) > MaxTopologyBytes {
		err = fmt.Errorf("topology too large")
	}
	if err == nil {
		err = writeFile(s.TopologyInbox, data)
	}
	respond(w, struct{}{}, err)
}

func (c *Client) PutTopology(ctx context.Context, t *Topology) error {
	var reply struct{}
	return c.call(ctx, "PUT", "/v1/topology", t, &reply)
}
