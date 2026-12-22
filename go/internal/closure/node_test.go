package closure

import (
	"encoding/json"
	"strings"
	"testing"
)

const validNode = `{"schema":1,"imports":[{"module":"Mathlib.Init","node":"/head/ws/.lake/dist/closures/mathlib/Mathlib/Init.json","arts":[["/head/ws/.lake/packages/mathlib/.lake/build/lib/lean/Mathlib/Init.olean","/head/ws/.lake/packages/mathlib/.lake/build/lib/lean/Mathlib/Init.olean.server"],["/head/ws/.lake/packages/mathlib/.lake/build/lib/lean/Mathlib/Init.ir.sig"]]}]}`

func TestParseValidNode(t *testing.T) {
	node, err := Parse([]byte(validNode), "/head/ws")
	if err != nil {
		t.Fatal(err)
	}
	if len(node.Imports) != 1 || node.Imports[0].Module != "Mathlib.Init" {
		t.Fatalf("unexpected node %+v", node)
	}
	if got := node.Imports[0].Arts; len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 1 {
		t.Errorf("arts shape %v", got)
	}
	// The job node of a module that imports only the toolchain is empty.
	if node, err := Parse([]byte(`{"schema":1,"imports":[]}`), "/head/ws"); err != nil || len(node.Imports) != 0 {
		t.Errorf("empty node: %v %v", node, err)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"retired schema 2":   `{"schema":2,"imports":[]}`,
		"unknown field":      `{"schema":1,"imports":[],"extra":1}`,
		"unknown import key": `{"schema":1,"imports":[{"module":"A","node":"/head/ws/.lake/dist/closures/p/A.json","arts":[],"x":1}]}`,
		"trailing data":      `{"schema":1,"imports":[]} {}`,
		"relative node":      `{"schema":1,"imports":[{"module":"A","node":".lake/dist/closures/p/A.json","arts":[]}]}`,
		"node outside":       `{"schema":1,"imports":[{"module":"A","node":"/tmp/A.json","arts":[]}]}`,
		"node prefix attack": `{"schema":1,"imports":[{"module":"A","node":"/head/ws2/.lake/dist/closures/p/A.json","arts":[]}]}`,
		"node traversal":     `{"schema":1,"imports":[{"module":"A","node":"/head/ws/../ws/.lake/dist/closures/p/A.json","arts":[]}]}`,
		"art outside":        `{"schema":1,"imports":[{"module":"A","node":"/head/ws/.lake/dist/closures/p/A.json","arts":[["/etc/passwd"]]}]}`,
		"art traversal":      `{"schema":1,"imports":[{"module":"A","node":"/head/ws/.lake/dist/closures/p/A.json","arts":[[],["/head/ws/.lake/../x.olean"]]}]}`,
		"empty module":       `{"schema":1,"imports":[{"module":"","node":"/head/ws/.lake/dist/closures/p/A.json","arts":[]}]}`,
		"not an object":      `[1,2]`,
		"lake_dir itself":    `{"schema":1,"imports":[{"module":"A","node":"/head/ws","arts":[]}]}`,
	}
	for name, data := range cases {
		if _, err := Parse([]byte(data), "/head/ws"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidPath(t *testing.T) {
	ok := []string{"/head/ws/x", "/head/ws/.lake/dist/closures/p/A.json"}
	for _, p := range ok {
		if !ValidPath(p, "/head/ws") || !ValidPath(p, "/head/ws/") {
			t.Errorf("%q rejected", p)
		}
	}
	bad := []string{"", "/head/ws", "/head/wsx/a", "/head/ws/../a", "/head/ws/a/..", "head/ws/a", "/other"}
	for _, p := range bad {
		if ValidPath(p, "/head/ws") {
			t.Errorf("%q accepted", p)
		}
	}
	if ValidPath("/a", "/") || ValidPath("/a", "") {
		t.Errorf("degenerate lake_dir accepted")
	}
}

func TestDigest(t *testing.T) {
	a := Digest([]byte(validNode))
	if len(a) != 64 || a != Digest([]byte(validNode)) {
		t.Errorf("digest %q", a)
	}
	if a == Digest([]byte(validNode+" ")) {
		t.Errorf("digest ignores bytes")
	}
	var compact map[string]any
	_ = json.Unmarshal([]byte(validNode), &compact)
	pretty, _ := json.MarshalIndent(compact, "", " ")
	if a == Digest(pretty) {
		t.Errorf("digest is not over the bytes")
	}
}

func TestIsNodePath(t *testing.T) {
	yes := []string{
		"/head/ws/.lake/dist/closures/flt/P2M/Util.json",
		".lake/dist/closures/flt/P2M/Util.json",
		"root/.lake/dist/closures/flt/P2M/Util.json",
	}
	for _, p := range yes {
		if !IsNodePath(p) {
			t.Errorf("%q not recognized", p)
		}
	}
	no := []string{
		"/head/ws/.lake/build/lib/lean/P2M/Util.olean",
		"/head/ws/.lake/build/lib/lean/P2M/Util.setup.json",
		"/head/ws/lake/dist/closures/x.json",
		"/head/ws/.lake/dist/closures/x.olean",
	}
	for _, p := range no {
		if IsNodePath(p) {
			t.Errorf("%q recognized", p)
		}
	}
	if !strings.HasSuffix(yes[0], ".json") {
		t.Fatal("test data")
	}
}
