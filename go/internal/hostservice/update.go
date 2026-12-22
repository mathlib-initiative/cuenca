package hostservice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

// UpdatePin names the software of a machine: the root filesystem archive
// of its runtime and its toolchain set (deploy/host/software.py). ID is the
// SHA-256 of the other fields. The machine's software.py checks the ID and
// the digest of every archive, so the pin holds no secret and needs no trust.
type UpdatePin struct {
	ID           string          `json:"id"`
	Runtime      json.RawMessage `json:"runtime"`
	ToolchainSet json.RawMessage `json:"toolchain_set"`
}

// Validate checks the form of the pin; software.py checks its content.
func (p UpdatePin) Validate() error {
	if !buildcontext.DigestValid(p.ID) || !jsonObject(p.Runtime) || !jsonObject(p.ToolchainSet) {
		return fmt.Errorf("an update pin needs an id, a runtime and a toolchain set")
	}
	return nil
}

func jsonObject(raw json.RawMessage) bool {
	var value map[string]json.RawMessage
	return json.Unmarshal(raw, &value) == nil && value != nil
}

// UpdateRetry is the least time from the start of the host service to its
// end for a new update pin. A pin that failed to install comes again with
// the next status call; the service then ends for it again only after this
// time, so a failing download does not repeat without a pause.
const UpdateRetry = 10 * time.Minute

// putUpdate keeps the pin of the configuration in memory. A pin of other
// software than the installed one makes the service end when it is idle
// (UpdateRestart); only then does the service write the pin file. systemd
// starts the service again, and launch.py installs the pin before the
// service starts. A start while builds run thus never installs anything.
func (s *Service) putUpdate(w http.ResponseWriter, r *http.Request) {
	if s.UpdatePinFile == "" {
		respond(w, nil, os.ErrNotExist)
		return
	}
	var pin UpdatePin
	if err := decode(w, r, &pin); err != nil {
		respond(w, nil, err)
		return
	}
	if err := pin.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.update.Lock()
	defer s.update.Unlock()
	s.updatePin = nil
	if pin.ID != s.Info.UpdatePin {
		s.updatePin = &pin
	}
	respond(w, s.info(), nil)
}

// writeFile replaces path with data: no reader sees a partial file.
func writeFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pin-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// UpdateRestart reports whether the service ends now for a new software
// pin: a pin of other software came, the service has run for UpdateRetry,
// and no worker, attempt or preparation is active. It then holds the
// maintenance lock, so that the service admits nothing more, and writes the
// pin file under it. The caller keeps the returned lock until the process ends.
func (s *Service) UpdateRestart() (io.Closer, bool) {
	s.update.Lock()
	pin := s.updatePin
	s.update.Unlock()
	if pin == nil || s.now().Before(s.started.Add(UpdateRetry)) || !s.idle() {
		return nil, false
	}
	var lock *os.File
	if s.MaintenanceLock != "" {
		var err error
		if lock, err = buildcontext.Lock(s.MaintenanceLock, true, true); err != nil {
			return nil, false
		}
	}
	release := func() {
		if lock != nil {
			lock.Close()
		}
	}
	// The lock closes admission; work admitted before it counts.
	if !s.idle() {
		release()
		return nil, false
	}
	data, err := json.Marshal(pin)
	if err == nil {
		err = writeFile(s.UpdatePinFile, data)
	}
	if err != nil {
		release()
		return nil, false
	}
	if lock == nil {
		return nil, true
	}
	return lock, true
}

// idle reports whether no worker, attempt or preparation of the service is
// active. A store that cannot be read counts as busy.
func (s *Service) idle() bool {
	if len(s.Execution.Active()) > 0 {
		return false
	}
	if s.Attempts != nil {
		if active, err := s.Attempts.Active(); err != nil || len(active) > 0 {
			return false
		}
	}
	if s.Preparations != nil {
		if active, err := s.Preparations.Active(); err != nil || len(active) > 0 {
			return false
		}
	}
	return true
}
