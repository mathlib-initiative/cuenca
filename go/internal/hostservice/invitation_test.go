package hostservice

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The host service reports the installed invitation in /v1/info and in the
// status, as the head reads them, when the invitation file says that the
// installation is complete. It reads the file for each answer. A missing or
// invalid file gives no invitation field.
func TestInfoReportsTheInstalledInvitation(t *testing.T) {
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	service.InvitationFile = filepath.Join(t.TempDir(), "invitation.json")
	h := serveTLS(t, service)
	head := h.clients[asHead]
	ctx := t.Context()
	read := func() (*InstalledInvitation, *InstalledInvitation) {
		t.Helper()
		info, err := head.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		status, err := head.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info.Invitation, status.Info.Invitation
	}
	if info, status := read(); info != nil || status != nil {
		t.Fatalf("no report file: %v, %v", info, status)
	}
	request, err := head.request(ctx, "GET", "/v1/info", nil)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	err = json.NewDecoder(request.Body).Decode(&raw)
	request.Body.Close()
	if _, present := raw["invitation"]; err != nil || present {
		t.Fatalf("no report file: the answer %v has an invitation field (%v)", raw, err)
	}
	want := InstalledInvitation{SHA256: strings.Repeat("a", 64), Generation: 7, PeerRevision: 3}
	file := func(complete bool) string {
		data, _ := json.Marshal(map[string]any{"sha256": want.SHA256, "generation": want.Generation, "peer_revision": want.PeerRevision, "complete": complete})
		return string(data)
	}
	if err := os.WriteFile(service.InvitationFile, []byte(file(true)), 0644); err != nil {
		t.Fatal(err)
	}
	if info, status := read(); info == nil || status == nil || *info != want || !reflect.DeepEqual(info, status) {
		t.Fatalf("report %+v: info %+v, status %+v", want, info, status)
	}
	for _, bad := range []string{file(false), `not json`} {
		if err := os.WriteFile(service.InvitationFile, []byte(bad), 0644); err != nil {
			t.Fatal(err)
		}
		if info, status := read(); info != nil || status != nil {
			t.Errorf("invalid report %s: %v, %v", bad, info, status)
		}
	}
}
