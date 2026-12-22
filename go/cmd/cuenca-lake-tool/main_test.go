package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/stub"
)

func TestStubFailure(t *testing.T) {
	if os.Getenv("CUENCA_BRIDGE_CHILD") == "1" {
		os.Args = []string{"lean", "/Main.lean", "-o", "/Main.olean", "-i", "/Main.ilean", "--setup", os.Getenv("SETUP"), "--json"}
		main()
		return
	}
	for _, tc := range []struct {
		name, script string
		code         int
		fault        bool
	}{
		{"missing", "", stub.ExitExecutorError, true},
		{"killed", "kill -9 $$", stub.ExitExecutorError, true},
		{"compiler", "exit 1", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stem := filepath.Join(dir, "Main")
			job := filepath.Join(dir, "jobs", stem+".cuenca")
			if err := os.MkdirAll(filepath.Dir(job), 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path, data string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write(job, `{"id":"Main","source":"/Main.lean","olean":"/Main.olean","ilean":"/Main.ilean","closure":"/Main.json"}`)
			write(stem+".setup.json", "{}")
			script := filepath.Join(dir, "stub")
			if tc.script != "" {
				write(script, "#!/bin/sh\n"+tc.script+"\n")
			}
			fault := filepath.Join(dir, "faults")
			cmd := exec.Command(os.Args[0], "-test.run=^TestStubFailure$")
			cmd.Env = append(os.Environ(), "TMPDIR="+dir, "CUENCA_BRIDGE_CHILD=1", "LAKE_WRAPPED_EXEC="+script, "LEAN_SYSROOT="+dir, "LAKE_DIST_FAULT_LOG="+fault, "SETUP="+stem+".setup.json")
			out, err := cmd.CombinedOutput()
			data, _ := os.ReadFile(fault)
			if err == nil || cmd.ProcessState.ExitCode() != tc.code || (len(data) > 0) != tc.fault {
				t.Fatalf("exit=%v journal=%q stderr=%s", err, data, out)
			}
		})
	}
}

func TestLeanArguments(t *testing.T) {
	for _, tc := range []struct {
		args          []string
		emitsC, valid bool
	}{
		{[]string{"a", "-o", "o", "-i", "i"}, false, true},
		{[]string{"-Dfoo=true", "a", "-o", "o", "-i", "i", "-c", "c"}, true, true},
		{[]string{"a", "-o", "other", "-i", "i"}, false, false},
		{[]string{"a", "-o", "o", "-i", "i", "-c", "other"}, false, false},
		{[]string{"--plugin=x", "a", "-o", "o", "-i", "i"}, false, false},
		{[]string{"-o", "extra", "a", "-o", "o", "-i", "i"}, false, false},
		{[]string{"-c", "c"}, false, false},
	} {
		args := append(tc.args, "--setup", "s", "--json")
		emitC, err := leanArguments(args, "a", "o", "i", "c")
		if (err == nil) != tc.valid || emitC != tc.emitsC {
			t.Errorf("%v: %t %v", args, emitC, err)
		}
	}
}
