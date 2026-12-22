package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Pin the outputs that Lake does not spell out on the command line. Also
// run the installed frontend on each new release to catch upstream changes.
func TestLakeActions(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("LEAN_PATH", "/libs")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stem := filepath.Join(tmp, "M")
	write(filepath.Join(tmp, "jobs", stem+".cuenca"), `{
      "id":"pkg_M","source":"/M.lean","olean":"/o","ilean":"/i","c":"/c",
      "server":"/server","private":"/private","ir":"/ir","irsig":"/sig",
      "closure":"/deps","empty":"/empty"
    }`)
	setup, irSetup := stem+".setup.json", stem+".irsetup.json"
	for _, tc := range []struct {
		name, tool            string
		module                bool
		args, inputs, outputs []string
	}{
		{"legacy", "lean", false, []string{"/M.lean", "-o", "/o", "-i", "/i", "-c", "/c", "--setup", setup, "--json"},
			[]string{setup, "/M.lean"}, []string{"/o", "/i", "/c"}},
		{"immediate", "lean", true, []string{"/M.lean", "-o", "/o", "-i", "/i", "-c", "/c", "--setup", setup, "--json"},
			[]string{setup, "/M.lean"}, []string{"/o", "/i", "/server", "/private", "/c", "/sig", "/ir"}},
		{"elaboration", "lean", true, []string{"/M.lean", "-o", "/o", "-i", "/i", "--setup", setup, "--json"},
			[]string{setup, "/M.lean"}, []string{"/o", "/i", "/server", "/private"}},
		{"deferred with shared setup", "leanir", true, []string{setup, "/ir", "/c"},
			[]string{setup, "/o", "/server", "/private"}, []string{"/ir", "/sig", "/c"}},
		{"deferred", "leanir", true, []string{irSetup, "/ir", "/c"},
			[]string{irSetup, "/o", "/server", "/private"}, []string{"/ir", "/sig", "/c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "{}"
			if tc.module {
				data = `{"isModule":true}`
			}
			write(tc.inputs[0], data)
			a := readLakeAction(tc.tool, tc.args)
			id := "pkg_M"
			if tc.tool == "leanir" {
				id += ":leanir"
			}
			if a.keepSetup != (tc.name == "elaboration") {
				t.Fatalf("keepSetup = %t", a.keepSetup)
			}
			if a.local || a.id != id || a.compiled != "pkg_M" || a.closure != "/deps" || a.env["LEAN_PATH"] != "/libs" ||
				!slices.Equal(a.inputs, tc.inputs) || !slices.Equal(a.outputs, tc.outputs) {
				t.Fatalf("unexpected action %+v", a)
			}
		})
	}
	archive := stem + ".ltar"
	a := readLakeAction("leantar", []string{"-s", "-C", "/lib", "-C", "/ir", archive, "M.trace", "-i", "0", "M.olean", "-i", "1", "M.c"})
	if a.local || a.id != "pkg_M:ltar" || a.compiled != "" || a.closure != "/empty" ||
		!slices.Equal(a.inputs, []string{"/lib/M.trace", "/lib/M.olean", "/ir/M.c"}) || !slices.Equal(a.outputs, []string{archive}) {
		t.Fatalf("unexpected pack %+v", a)
	}
	if !readLakeAction("leantar", []string{"-C", "/lib", "-C", "/ir", "-x", "-j", "-"}).local {
		t.Fatal("unpack must stay local")
	}
}
