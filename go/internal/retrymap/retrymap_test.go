package retrymap

import (
	"bytes"
	"strings"
	"testing"
)

func binding() Binding {
	return Binding{RequestID: "req1", Attempt: "req1-a1", Project: "rh", CacheKey: strings.Repeat("e", 64),
		ToolchainSHA256: strings.Repeat("d", 64), SourceSHA256: strings.Repeat("5", 64)}
}

func TestEncodeIsCanonicalAndDecodes(t *testing.T) {
	rows := map[string]string{"00000000000000b2": "00000000000000a2.ltar", "00000000000000b1": "00000000000000a1.ltar"}
	data, err := Encode(binding(), rows)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := Encode(binding(), rows)
	if !bytes.Equal(data, again) {
		t.Fatal("equal content has two encodings")
	}
	m, err := Decode(data)
	if err != nil || m.Binding != binding() || len(m.Rows) != 2 || m.Rows[0][0] != "00000000000000b1" {
		t.Fatalf("%+v %v", m, err)
	}
	want := "\"2026-03-17\"\n[\"00000000000000b1\",\"00000000000000a1.ltar\"]\n[\"00000000000000b2\",\"00000000000000a2.ltar\"]\n"
	if got := string(m.LakeMap("2026-03-17")); got != want {
		t.Fatalf("lake map %q", got)
	}
}

// A corrupt, reordered, padded or foreign map is refused.
func TestDecodeRefusesCorruption(t *testing.T) {
	good, _ := Encode(binding(), map[string]string{"00000000000000b1": "00000000000000a1.ltar", "00000000000000b2": "00000000000000a2.ltar"})
	text := string(good)
	for name, data := range map[string]string{
		"truncated": text[:len(text)-3],
		"trailing":  text + "{}",
		"spaced":    strings.Replace(text, `"rows":`, `"rows": `, 1),
		"reordered": strings.Replace(strings.Replace(text, "b1", "zz", 1), "b2", "b1", 1),
		"duplicate": strings.Replace(text, "b2", "b1", 1),
		"artifact":  strings.Replace(text, "a1.ltar", "a1.olean", 1),
		"path":      strings.Replace(text, "00000000000000a1.ltar", "../../00000000.ltar", 1),
		"unknown":   strings.Replace(text, `{"version":1,`, `{"version":1,"extra":1,`, 1),
		"version":   strings.Replace(text, `"version":1`, `"version":2`, 1),
		"source":    strings.Replace(text, strings.Repeat("5", 64), "55", 1),
		"no rows":   strings.Replace(text, `"rows"`, `"rowz"`, 1),
	} {
		if _, err := Decode([]byte(data)); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	if _, err := Encode(binding(), map[string]string{"00000000000000b1": "x.ltar"}); err == nil {
		t.Fatal("encoded an invalid row")
	}
	b := binding()
	b.Project = "../rh"
	if _, err := Encode(b, nil); err == nil {
		t.Fatal("encoded an invalid binding")
	}
}
