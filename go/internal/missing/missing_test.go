package missing

import (
	"encoding/binary"
	"reflect"
	"strings"
	"testing"
)

func TestRoundTripAndBounds(t *testing.T) {
	paths := []string{"/head/long/root/A.olean", "/head/long/root/A.olean.server", "/head/long/root/A.olean.private", "/head/long/root/A.ir.sig", "/head/long/root/A.ir", "/head/λ/β.olean"}
	packed, err := Encode(paths)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(packed)
	if err != nil || !reflect.DeepEqual(got, paths) {
		t.Fatalf("round trip: %v %v", got, err)
	}
	raw := 0
	for _, p := range paths {
		raw += len(p)
	}
	if len(packed) >= raw {
		t.Fatalf("no prefix savings: %d >= %d", len(packed), raw)
	}
	if _, err := Encode([]string{strings.Repeat("x", MaxBytes)}); err == nil {
		t.Fatal("accepted oversized path")
	}
	if _, err := Decode([]byte{1, 0}); err == nil {
		t.Fatal("accepted invalid prefix")
	}
	if _, err := Decode([]byte{0, 5, 'a'}); err == nil {
		t.Fatal("accepted truncated suffix")
	}
	// A short wire message must not expand without a byte limit.
	first := strings.Repeat("x", MaxBytes/2)
	bomb := binary.AppendUvarint(nil, 0)
	bomb = binary.AppendUvarint(bomb, uint64(len(first)))
	bomb = append(bomb, first...)
	for range 3 {
		bomb = binary.AppendUvarint(bomb, uint64(len(first)))
		bomb = binary.AppendUvarint(bomb, 0)
	}
	if _, err := Decode(bomb); err == nil {
		t.Fatal("accepted decompression amplification")
	}
}

func TestBatchByteAndCountLimits(t *testing.T) {
	for _, paths := range [][]string{make([]string, MaxPaths+1), {strings.Repeat("x", MaxBytes/2), strings.Repeat("y", MaxBytes/2)}} {
		end, err := BatchEnd(paths, 0)
		if err != nil || end <= 0 || end >= len(paths) {
			t.Fatalf("no bounded split: %d %v", end, err)
		}
	}
}
