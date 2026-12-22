package cacheservice

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileRoutesServeTheCheckedCatalog(t *testing.T) {
	f, _ := published(t)
	f.once()
	h, err := f.service.Handler()
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(t, h, "GET", "/profiles/"+environment+"/rh/profile.json", "192.0.2.1", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("outside the CIDR: %d", w.Code)
	}
	w := serve(t, h, "GET", "/profiles/"+environment+"/rh/profile.json", "10.79.0.20", "", "")
	raw, _ := os.ReadFile(filepath.Join(f.projectDir(), "profile.json"))
	sum := sha256.Sum256(raw)
	tag := `"` + hex.EncodeToString(sum[:]) + `"`
	if w.Code != http.StatusOK || w.Body.String() != string(raw) || w.Header().Get("ETag") != tag {
		t.Fatalf("profile: %d %v", w.Code, w.Header())
	}
	r := httptest.NewRequest("GET", "/profiles/"+environment+"/rh/profile.json", nil)
	r.RemoteAddr, r.Header = "10.79.0.20:40000", http.Header{"If-None-Match": {tag}}
	unchanged := httptest.NewRecorder()
	h.ServeHTTP(unchanged, r)
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("unchanged profile: %d", unchanged.Code)
	}
	// Every private map that the profile names is served, and matches its
	// name. Public maps are the operator's static catalog, which each head
	// receives at installation.
	profile := f.installedProfile()
	served := 0
	for _, m := range profile.Mappings {
		if external(&profile, m) {
			continue
		}
		served++
		w := serve(t, h, "GET", "/profiles/"+environment+"/rh/"+m.SHA256+".jsonl", "10.79.0.20", "", "")
		got := sha256.Sum256(w.Body.Bytes())
		if w.Code != http.StatusOK || hex.EncodeToString(got[:]) != m.SHA256 {
			t.Fatalf("map %s: %d", m.SHA256, w.Code)
		}
	}
	if served == 0 {
		t.Fatal("the published profile has no private map")
	}
	// A map whose content does not match its name is not served.
	bad := strings.Repeat("d", 64)
	if err := os.WriteFile(filepath.Join(f.projectDir(), bad+".jsonl"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/profiles/" + environment + "/rh/" + bad + ".jsonl", "/profiles/" + environment + "/other/profile.json", "/profiles/" + environment + "/rh/config.toml",
		"/profiles/" + environment + "/rh/..%2fprofile.json", "/profiles/" + environment + "/rh/profile.json?x=1", "/profiles/" + environment + "/rh/" + strings.Repeat("A", 64) + ".jsonl",
	} {
		if w := serve(t, h, "GET", path, "10.79.0.20", "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
}
