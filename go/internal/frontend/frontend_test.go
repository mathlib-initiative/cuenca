package frontend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
)

func TestSelection(t *testing.T) {
	if _, err := Default.Root("relative"); err == nil {
		t.Fatal("relative root accepted")
	}
	for _, id := range []Name{"", Default, "experiment-3", Name(strings.Repeat("a", 63))} {
		if err := id.Validate(); err != nil {
			t.Fatal(err)
		}
		if got, err := id.Root("/tc"); err != nil || got != "/tc/"+string(id.Effective()) {
			t.Fatal(got)
		}
	}
	for _, bad := range []Name{"../bin", "/driver", ".", "a/b", "A", "-tool", "a b", "a\\b", "a\n", Name(strings.Repeat("a", 64))} {
		var n Name
		b, _ := json.Marshal(bad)
		if path, err := bad.Root("/tc"); err == nil || path != "" || json.Unmarshal(b, &n) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, v := range []string{"null", "false", "\"\""} {
		var n Name
		if json.Unmarshal([]byte(v), &n) == nil {
			t.Errorf("accepted %s", v)
		}
	}
}

func TestDriverCommand(t *testing.T) {
	for _, paths := range [][2]string{{"", ""}, {"/work dir/packages.json", "/map"}} {
		cmd := Build(paths[0], []string{"--wfail", "+Main"}, paths[1])
		if cmd.Path("/tc") != "/tc/bin/cuenca-build-driver" || !slices.Equal(cmd.Args, []string{paths[0], paths[1], "--", "--wfail", "+Main"}) {
			t.Fatal(cmd)
		}
	}
}

func TestDriverInstallation(t *testing.T) {
	dir := t.TempDir()
	root, err := Default.Root(dir)
	if err != nil {
		t.Fatal(err)
	}
	frontendtest.Install(t, root)
	if err := CheckInstallation(root); err != nil {
		t.Fatal(err)
	}
	other, err := Name("alternate").Root(dir)
	if err != nil {
		t.Fatal(err)
	}
	if CheckInstallation(other) == nil {
		t.Fatal("missing installation accepted")
	}
	if err := os.Symlink(root, other); err != nil {
		t.Fatal(err)
	}
	if CheckInstallation(other) == nil {
		t.Fatal("redirected installation accepted")
	}
	for _, name := range []string{"bin/cuenca-build-driver", "share/cuenca/driver-v1"} {
		f := filepath.Join(root, name)
		if err := os.Rename(f, f+".moved"); err != nil {
			t.Fatal(err)
		}
		if CheckInstallation(root) == nil {
			t.Fatal("accepted missing", name)
		}
		if err := os.Symlink(f+".moved", f); err != nil {
			t.Fatal(err)
		}
		if CheckInstallation(root) == nil {
			t.Fatal("accepted symlink", name)
		}
		if err := os.Rename(f+".moved", f); err != nil {
			t.Fatal(err)
		}
	}
}
