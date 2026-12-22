package lakehash

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

// Values printed by the pinned Lean 4.37.0-rc1 (commit 0b77e129) for
// Lake.Hash.ofByteArray of the bytes i % 256, i < n.
var pinnedVectors = map[int]string{
	0: "21c42906adea99f5", 1: "0a3709df87e5625c", 2: "e039532757d42a54", 3: "9b82fdb246124522",
	4: "a44fed7f57e157f2", 5: "913d11b4c29c6fa5", 6: "28b67d595ea92a02", 7: "725dd4843e484a54",
	8: "930573a54016898a", 9: "45f8d19fb1c07657", 10: "41d10a40504d0f13", 11: "96057005f9d57e40",
	12: "4eb10c0a5bcf7f80", 13: "3a1503961c0018d6", 14: "2a09aea30de32008", 15: "3b0d0f52b73a4042",
	16: "53dbe9afa39431d9", 17: "95017cb4a08e5192", 18: "c753438578507ed1", 19: "a43f45885016a82c",
	20: "d03356d3e7193790", 21: "fd0d17f9c1b6bc7a", 22: "a2f2d6812ab6b2ff", 23: "473a9f2724cfb977",
	24: "4faaaa629288b3e6", 25: "e802bc4b8f5208fc", 26: "9a2b2e72fc244355", 27: "df3c3951d77ac2c7",
	28: "406e25103a8c70d0", 29: "112818d7aaebf518", 30: "2a7b7d829eadb4c8", 31: "b887f2f6ad019044",
	32: "5ab0a6173bb786ac", 33: "fced162c3480e0ef", 255: "672693cf52d77235", 256: "37b272701beabc94",
	257: "4ec8e02a15d6a8ce", 65535: "089c181a69d99f0c", 65536: "db31b97836a07481",
	65537: "965fdba65d18f61a", 1048576: "3665b35a6a366b43",
}

func vectorBytes(n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i % 256)
	}
	return data
}

func TestReaderMatchesPinnedLean(t *testing.T) {
	for n, want := range pinnedVectors {
		data := vectorBytes(n)
		// One-byte reads cross every block boundary of the streaming state.
		readers := map[string]io.Reader{"whole": bytes.NewReader(data), "bytewise": iotest.OneByteReader(bytes.NewReader(data))}
		if n > 4096 {
			delete(readers, "bytewise")
			readers["halves"] = iotest.HalfReader(bytes.NewReader(data))
		}
		for name, r := range readers {
			got, err := Reader(r, int64(n))
			if err != nil || Hex(got) != want {
				t.Fatalf("n=%d %s: got %s, %v; want %s", n, name, Hex(got), err, want)
			}
		}
		if got := Hex(Bytes(data)); got != want {
			t.Fatalf("n=%d Bytes: got %s, want %s", n, got, want)
		}
	}
}

func TestReaderRejectsChangedSize(t *testing.T) {
	data := vectorBytes(20)
	for _, size := range []int64{19, 21, -1} {
		if _, err := Reader(bytes.NewReader(data), size); err == nil {
			t.Fatalf("20 bytes were hashed with recorded size %d", size)
		}
	}
}

// Lake stores a text artifact as the bytes of the normalized string, so
// Hash.ofText of the original text equals the byte hash of the stored file.
func TestTextHashIsTheByteHashOfTheNormalizedFile(t *testing.T) {
	for _, tc := range [][2]string{
		{"", ""},
		{"a\r\nb\r\n", "a\nb\n"},
		{"lone\rreturn", "lone\rreturn"},
		{"\r\r\n", "\r\n"},
		{"unicode λ\r\n", "unicode λ\n"},
		{"no line endings", "no line endings"},
	} {
		text, stored := tc[0], tc[1]
		if Text(text) != Bytes([]byte(stored)) {
			t.Fatalf("Text(%q) differs from the byte hash of %q", text, stored)
		}
		if String(stored) != Bytes([]byte(stored)) {
			t.Fatalf("String(%q) differs from its byte hash", stored)
		}
	}
	if Text("a\r\nb") == String("a\r\nb") {
		t.Fatal("Text did not normalize CRLF")
	}
	if Hex(String("")) != pinnedVectors[0] {
		t.Fatal("the empty string does not hash like the empty byte array")
	}
}

func TestHexIsLakeArtifactName(t *testing.T) {
	if got := Hex(0xab); got != "00000000000000ab" {
		t.Fatalf("Hex = %q", got)
	}
}
