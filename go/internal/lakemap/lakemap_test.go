package lakemap

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func encoded(rows ...string) []byte {
	return []byte(`"` + Schema + `"` + "\n" + strings.Join(rows, "\n") + "\n")
}

func TestRoundTripKeepsLargeIntegersAndNestedOutputs(t *testing.T) {
	data := encoded(
		`["00000000000000b2",{"o":["ffffffffffffffff.ltar",{"x":18446744073709551615}],"b":true,"n":null}]`,
		`["00000000000000a1","0123456789abcdef.olean"]`,
	)
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	want := encoded(
		`["00000000000000a1","0123456789abcdef.olean"]`,
		`["00000000000000b2",{"b":true,"n":null,"o":["ffffffffffffffff.ltar",{"x":18446744073709551615}]}]`,
	)
	if got := m.Encode(); string(got) != string(want) {
		t.Fatalf("encoding\n%s\nwant\n%s", got, want)
	}
	again, err := Parse(m.Encode())
	if err != nil || string(again.Encode()) != string(want) {
		t.Fatalf("second round trip: %v", err)
	}
	names, err := m.ArtifactNames()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"0123456789abcdef.olean", "ffffffffffffffff.art", "ffffffffffffffff.ltar"}) {
		t.Fatalf("names %v", names)
	}
}

func TestInvalidMapsAreRefused(t *testing.T) {
	for name, data := range map[string][]byte{
		"schema":        []byte("\"2020-01-01\"\n"),
		"duplicate":     encoded(`["00000000000000a1",null]`, `["00000000000000a1",true]`),
		"float":         encoded(`["00000000000000a1",1.5]`),
		"negative":      encoded(`["00000000000000a1",-1]`),
		"overflow":      encoded(`["00000000000000a1",18446744073709551616]`),
		"name":          encoded(`["00000000000000a1","../etc/passwd"]`),
		"uppercase key": encoded(`["00000000000000A1",null]`),
		"shape":         encoded(`["00000000000000a1"]`),
		"trailing":      encoded(`["00000000000000a1",null] []`),
		"utf8":          append(encoded(), []byte("[\"00000000000000a1\",\"\xff\"]\n")...),
		"empty":         nil,
	} {
		if _, err := Parse(data); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	deep := strings.Repeat("[", maxDepth+2) + strings.Repeat("]", maxDepth+2)
	if _, err := Parse(encoded(`["00000000000000a1",` + deep + `]`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("deep nesting: %v", err)
	}
	if _, err := Read(strings.NewReader(string(encoded(`["00000000000000a1",null]`))), 10); !errors.Is(err, ErrInvalid) {
		t.Errorf("size bound: %v", err)
	}
}

func TestMergeAndDiff(t *testing.T) {
	base, _ := Parse(encoded(`["00000000000000a1","00000000000000a1.ltar"]`, `["00000000000000a2",null]`))
	current, _ := Parse(encoded(`["00000000000000a1","00000000000000a1.ltar"]`, `["00000000000000a2",true]`, `["00000000000000a3",3]`))
	delta := Diff(base, current)
	if delta.Len() != 2 {
		t.Fatalf("delta rows %d", delta.Len())
	}
	if _, ok := delta.Get("00000000000000a1"); ok {
		t.Fatal("an equal row is not in the delta")
	}
	merged := Merge(base, current)
	if v, _ := merged.Get("00000000000000a2"); v != "true" || merged.Len() != 3 {
		t.Fatalf("later map must win: %q %d", v, merged.Len())
	}
	if Diff(current, current).Len() != 0 {
		t.Fatal("a map has no delta against itself")
	}
}
