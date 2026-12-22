// All assumptions about Lake's tool command lines, setup files and implicit
// outputs live here. Keep the distributed executor independent of this format.
// See lake/README.md for the contract and how to check a new release.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type lakeAction struct {
	keepSetup       bool
	local           bool // unpack directly on the head, preserving stdin
	id, closure     string
	compiled        string // module to mark after a successful compiler invocation
	env             map[string]string
	inputs, outputs []string
}

// compileLeanModule puts configured flags before a fixed suffix. Refuse
// extra output switches, plugins and response files that the worker would
// otherwise run without knowing their inputs or outputs.
func leanArguments(args []string, source, olean, ilean, c string) (bool, error) {
	if len(args) < 8 || args[len(args)-3] != "--setup" || args[len(args)-1] != "--json" {
		return false, fmt.Errorf("unexpected lean arguments")
	}
	tail := args[:len(args)-3]
	emitC := tail[len(tail)-2] == "-c"
	if emitC {
		if tail[len(tail)-1] != c {
			return false, fmt.Errorf("unexpected C output")
		}
		tail = tail[:len(tail)-2]
	}
	if len(tail) < 5 || !slices.Equal(tail[len(tail)-5:], []string{source, "-o", olean, "-i", ilean}) {
		return false, fmt.Errorf("Lean paths differ from the module descriptor")
	}
	for _, arg := range tail[:len(tail)-5] {
		if !strings.HasPrefix(arg, "-D") {
			return false, fmt.Errorf("unsupported Lean argument %q", arg)
		}
	}
	return emitC, nil
}

func readLakeAction(tool string, args []string) lakeAction {
	var inputs, outputs []string
	var keepSetup bool
	var key, suffix string
	env := map[string]string{}
	switch tool {
	case "lean", "leanir":
		env["LEAN_PATH"] = os.Getenv("LEAN_PATH")
		if tool == "lean" {
			if len(args) < 4 || args[len(args)-3] != "--setup" || args[len(args)-1] != "--json" {
				fail("unexpected lean args")
			}
			key = args[len(args)-2]
		} else {
			if len(args) != 3 {
				fail("unexpected leanir args")
			}
			key = args[0]
			suffix = ":leanir"
		}
	case "leantar":
		if len(args) == 7 && args[0] == "-C" && args[2] == "-C" && slices.Equal(args[4:], []string{"-x", "-j", "-"}) {
			return lakeAction{local: true}
		}
		if len(args) < 7 || args[0] != "-s" || args[1] != "-C" || args[3] != "-C" {
			fail("unexpected pack args")
		}
		key = args[5]
		suffix = ":ltar"
		inputs = append(inputs, filepath.Join(args[2], args[6]))
		for rest := args[7:]; len(rest) > 0; rest = rest[3:] {
			if len(rest) < 3 || rest[0] != "-i" || (rest[1] != "0" && rest[1] != "1") {
				fail("unexpected archive input")
			}
			base := args[2]
			if rest[1] == "1" {
				base = args[4]
			}
			inputs = append(inputs, filepath.Join(base, rest[2]))
		}
		outputs = []string{key}
	default:
		fail("unexpected tool")
	}
	// A job description is written by LakeAdapter.describe using Lake module paths.
	stem := strings.TrimSuffix(key, map[string]string{"lean": ".setup.json", "leanir": ".irsetup.json", "leantar": ".ltar"}[tool])
	// Lean 4.33 and 4.34 pass the elaboration setup to deferred leanir.
	if tool == "leanir" && stem == key {
		stem = strings.TrimSuffix(key, ".setup.json")
	}
	if stem == key || !filepath.IsAbs(stem) {
		fail("invalid tool input")
	}
	data, err := os.ReadFile(filepath.Join(os.TempDir(), "jobs", stem+".cuenca"))
	must(err)
	var spec struct {
		ID, Closure, Empty                                  string
		Source, Olean, Ilean, IR, IRSig, C, Server, Private string
	}
	must(json.Unmarshal(data, &spec))
	if !filepath.IsLocal(spec.ID) || filepath.Base(spec.ID) != spec.ID {
		fail("invalid module identifier")
	}
	if tool != "leantar" {
		b, err := os.ReadFile(key)
		must(err)
		var setup struct {
			IsModule         bool
			Plugins, Dynlibs []json.RawMessage
		}
		must(json.Unmarshal(b, &setup))
		if len(setup.Plugins)+len(setup.Dynlibs) > 0 {
			fail("plugins or dynlibs unsupported")
		}
		inputs = []string{key}
		if tool == "lean" {
			inputs = append(inputs, spec.Source)
			outputs = []string{spec.Olean, spec.Ilean}
			if setup.IsModule {
				outputs = append(outputs, spec.Server, spec.Private)
			}
			emitC, e := leanArguments(args, spec.Source, spec.Olean, spec.Ilean, spec.C)
			if e != nil {
				fail(e.Error())
			}
			// Earlier toolchains can reuse this file for leanir.
			keepSetup = setup.IsModule && !emitC
			if emitC {
				outputs = append(outputs, spec.C)
				if setup.IsModule {
					outputs = append(outputs, spec.IRSig, spec.IR)
				}
			}
		} else {
			if !setup.IsModule || args[1] != spec.IR || args[2] != spec.C {
				fail("unexpected deferred IR setup or outputs")
			}
			inputs = append(inputs, spec.Olean, spec.Server, spec.Private)
			outputs = []string{spec.IR, spec.IRSig, spec.C}
		}
	} else {
		spec.Closure = spec.Empty
	}
	for _, paths := range [][]string{inputs, outputs, {spec.Closure}} {
		for _, path := range paths {
			if !filepath.IsAbs(path) {
				fail("expected absolute job paths")
			}
		}
	}
	action := lakeAction{keepSetup: keepSetup, id: spec.ID + suffix, env: env, inputs: inputs, outputs: outputs, closure: spec.Closure}
	if tool != "leantar" {
		action.compiled = spec.ID
	}
	return action
}
