package hostservice

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestTopologyStagingRequiresControllerAndSeparateConfirmation(t *testing.T) {
	_, _, s := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	s.TopologyFile = filepath.Join(t.TempDir(), "topology.json")
	s.TopologyInbox = filepath.Join(t.TempDir(), "topology.pending")
	h := serveTLS(t, s)
	ctx := t.Context()
	c := h.clients[asController]
	data := []byte("snapshot")
	view := Topology{Revision: 7, Data: data, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Signature: []byte("signature")}
	for _, role := range []string{asAdmin, asHead, asObserver, asCache} {
		if err := h.clients[role].PutTopology(ctx, &view); err == nil {
			t.Fatalf("%s staged a topology", role)
		}
	}
	invalid := view
	invalid.Data = []byte("changed")
	if c.PutTopology(ctx, &invalid) == nil {
		t.Fatal("bad digest accepted")
	}
	if _, err := os.Stat(s.TopologyInbox); !os.IsNotExist(err) {
		t.Fatal("unauthorized or invalid packet staged")
	}
	if err := c.PutTopology(ctx, &view); err != nil {
		t.Fatal(err)
	}
	var staged Topology
	raw, err := os.ReadFile(s.TopologyInbox)
	if err != nil || json.Unmarshal(raw, &staged) != nil || !staged.Valid() || staged.SHA256 != view.SHA256 {
		t.Fatal("wrong packet")
	}
	if info, err := c.Info(ctx); err != nil || info.Topology != nil {
		t.Fatal("staging acknowledged installation", err)
	}
	for _, complete := range []bool{false, true} {
		receipt := InstalledTopology{Revision: view.Revision, SHA256: view.SHA256, Complete: complete}
		raw, _ := json.Marshal(receipt)
		if err := os.WriteFile(s.TopologyFile, raw, 0644); err != nil {
			t.Fatal(err)
		}
		status, err := h.clients[asHead].Status(ctx)
		if err != nil || status.Info.Topology == nil || view.Matches(status.Info.Topology) != complete {
			t.Fatal("incorrect confirmation", err)
		}
	}
}
