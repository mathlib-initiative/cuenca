package cacheprofiles

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func install(t *testing.T, dir, project, store string) {
	t.Helper()
	projectDir := filepath.Join(dir, project)
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(projectDir, "config.toml")
	if err := os.WriteFile(config, []byte("cache"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("cache"))
	p := buildcontext.CacheProfile{CacheKey: strings.Repeat("e", 64), Directory: store, Config: config, ConfigSHA256: hex.EncodeToString(sum[:]), Service: "cache", Scope: "owner/" + project}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ProfileName), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSelectsOnlyAnInstalledProjectProfile(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(t.TempDir(), "store")
	install(t, dir, "rh", store)
	install(t, dir, "tauceti", store)
	for _, project := range []string{"rh", "tauceti"} {
		p, err := Load(dir, project)
		if err != nil || p.Scope != "owner/"+project || p.Directory != store {
			t.Fatalf("%s: %+v %v", project, p, err)
		}
	}
	// A caller cannot reach another path through the project name.
	for _, project := range []string{"", "missing", "../rh", "rh/..", "RH", "/etc", "-x"} {
		if _, err := Load(dir, project); !errors.Is(err, ErrUnknownProject) {
			t.Fatalf("%q: %v", project, err)
		}
	}
	// A linked project directory is refused, also when its target is valid.
	if err := os.Symlink(filepath.Join(dir, "rh"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "linked"); err == nil {
		t.Fatal("a linked project directory was accepted")
	}
	for _, bad := range []string{"relative", dir + "/../x", "/"} {
		if _, err := Load(bad, "rh"); err == nil {
			t.Fatalf("directory %q accepted", bad)
		}
	}
	// Lock files of the installer are skipped; a link is reported.
	if err := os.WriteFile(filepath.Join(dir, ".rh-advance.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	profiles, err := Projects(dir)
	stores := Stores(profiles)
	if err == nil || strings.Contains(err.Error(), "advance") || len(profiles) != 2 || len(stores) != 1 || stores[0] != store {
		t.Fatalf("profiles %v stores %v err %v", profiles, stores, err)
	}
}
