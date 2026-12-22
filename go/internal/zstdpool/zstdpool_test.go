package zstdpool

import (
	"bytes"
	"io"
	"testing"
)

// TestRoundTripReuse pushes several payloads through the pooled coders,
// so at least some iterations exercise a recycled encoder/decoder.
func TestRoundTripReuse(t *testing.T) {
	payloads := [][]byte{
		[]byte("hello zstd pool"),
		bytes.Repeat([]byte("olean-ish repetitive content "), 10_000),
		{}, // empty stream must round-trip too
	}
	for round := range 3 {
		for i, want := range payloads {
			var compressed bytes.Buffer
			enc := GetEncoder(&compressed)
			if _, err := enc.Write(want); err != nil {
				t.Fatalf("round %d payload %d: write: %v", round, i, err)
			}
			if err := PutEncoder(enc); err != nil {
				t.Fatalf("round %d payload %d: flush: %v", round, i, err)
			}

			dec, err := GetDecoder(&compressed)
			if err != nil {
				t.Fatalf("round %d payload %d: decoder: %v", round, i, err)
			}
			got, err := io.ReadAll(dec)
			PutDecoder(dec)
			if err != nil {
				t.Fatalf("round %d payload %d: read: %v", round, i, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("round %d payload %d: corrupted round-trip (%d vs %d bytes)",
					round, i, len(got), len(want))
			}
		}
	}
}
