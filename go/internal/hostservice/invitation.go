package hostservice

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
)

// InstalledInvitation identifies the invitation that the owner of an
// owner-managed worker installed (deploy/scripts/worker.py). The operator's
// activation probe compares it with the last exported invitation.
type InstalledInvitation struct {
	SHA256       string `json:"sha256"`
	Generation   int64  `json:"generation"`
	PeerRevision int64  `json:"peer_revision"`
}

// info gives Info with the installed invitation. The installer writes the
// invitation file (Service.InvitationFile) with "complete": true only after
// a complete installation; the service reports the invitation only then. The
// service reads the file for each answer, because the installer writes it
// while the service runs. A file that the service cannot read gives no
// invitation.
func (s *Service) info() Info {
	v := s.Info
	if s.TopologyFile != "" {
		v.Topology = s.installedTopology()
	}
	if s.InvitationFile == "" {
		return v
	}
	var file struct {
		InstalledInvitation
		Complete bool `json:"complete"`
	}
	f, err := os.Open(s.InvitationFile)
	if err == nil {
		err = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&file)
		f.Close()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("the invitation file is not read", "cause", err)
	}
	if err == nil && file.Complete {
		v.Invitation = &file.InstalledInvitation
	}
	return v
}
