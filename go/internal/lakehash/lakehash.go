// Package lakehash computes Lake's 64-bit content hash (Lake.Hash), which
// names the files in Lake's artifact cache: artifacts/<hash>.<ext>.
//
// Lake.Hash.ofByteArray (Lake/Build/Trace.lean) is mix nil (hash bytes), with
// nil = 1723. Hash.ofString is the same mix of the string's hash, and
// Hash.ofText first replaces "\r\n" with "\n".
//
// Provenance: the pinned Lean runtime, leanprover/lean4 v4.37.0-rc1 (commit
// 0b77e12952ad39077d80d8bd6b66d601f225c321):
//   - ByteArray.hash is lean_byte_array_hash (src/runtime/object.cpp), which
//     calls hash_str(size, bytes, 11);
//   - String.hash is lean_string_hash, which calls hash_str on the string's
//     UTF-8 bytes (without the terminating zero) with the same seed 11;
//   - hash_str is MurmurHash64A by Austin Appleby (src/runtime/hash.cpp);
//   - mixHash is lean_uint64_mix_hash (src/include/lean/lean.h).
//
// The rc2 branch uses the same hash_str, byte/string hash and mixHash
// implementations. Its BuildTrace input-list change does not change Hash.mix.
//
// So a cached text artifact, which Cache.saveArtifact stores as the
// normalized string's bytes (Lake/Build/Common.lean), has the byte hash of
// its file, exactly like a binary artifact. One check covers both kinds.
//
// Both supported platforms (amd64, arm64) are little-endian, as the runtime's
// memcpy block read assumes. lakehash_test.go checks values that the pinned
// Lean printed for Hash.ofByteArray.
package lakehash

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	murmurM     = 0xc6a4a7935bd1e995
	murmurShift = 47
	// nilHash is Lake's Hash.nil, the left side of Hash.ofHashable's mix.
	nilHash = 1723
	seed    = 11
)

// Reader returns Hash.ofByteArray of the size bytes that r yields. It reads
// in bounded chunks, so a file is never held in memory whole, and it fails
// when r yields more or fewer than size bytes.
func Reader(r io.Reader, size int64) (uint64, error) {
	if size < 0 {
		return 0, errors.New("negative size")
	}
	h := uint64(seed) ^ (uint64(size) * murmurM)
	buf := make([]byte, 1<<20)
	var tail [8]byte
	pending := 0 // bytes in tail that do not yet form a block
	var read int64
	for {
		n, err := r.Read(buf)
		read += int64(n)
		if read > size {
			return 0, errors.New("input is larger than its recorded size")
		}
		chunk := buf[:n]
		if pending > 0 {
			c := copy(tail[pending:], chunk)
			pending += c
			chunk = chunk[c:]
			if pending == 8 {
				h = murmurBlock(h, binary.LittleEndian.Uint64(tail[:]))
				pending = 0
			}
		}
		for len(chunk) >= 8 {
			h = murmurBlock(h, binary.LittleEndian.Uint64(chunk))
			chunk = chunk[8:]
		}
		pending += copy(tail[pending:], chunk)
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if read != size {
		return 0, errors.New("input is shorter than its recorded size")
	}
	if pending > 0 {
		for i := pending - 1; i >= 0; i-- {
			h ^= uint64(tail[i]) << (8 * uint(i))
		}
		h *= murmurM
	}
	h ^= h >> murmurShift
	h *= murmurM
	h ^= h >> murmurShift
	return mixHash(nilHash, h), nil
}

// Bytes returns Hash.ofByteArray of data.
func Bytes(data []byte) uint64 {
	h, err := Reader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		// A bytes.Reader yields exactly len(data) bytes.
		panic(err)
	}
	return h
}

// String returns Hash.ofString of s, the hash of its UTF-8 bytes.
func String(s string) uint64 {
	return Bytes([]byte(s))
}

// Text returns Hash.ofText of s: String.crlfToLf, then Hash.ofString.
// crlfToLf replaces each "\r\n" with "\n" and keeps a lone "\r".
func Text(s string) uint64 {
	return String(strings.ReplaceAll(s, "\r\n", "\n"))
}

// Hex formats a hash as Lake names a cached artifact: 16 lowercase hex digits.
func Hex(h uint64) string {
	return fmt.Sprintf("%016x", h)
}

func murmurBlock(h, k uint64) uint64 {
	k *= murmurM
	k ^= k >> murmurShift
	k *= murmurM
	h ^= k
	return h * murmurM
}

// mixHash is lean_uint64_mix_hash. Unlike a Murmur block, the second step
// XORs (not multiplies) the constant into k.
func mixHash(h, k uint64) uint64 {
	k *= murmurM
	k ^= k >> murmurShift
	k ^= murmurM
	h ^= k
	return h * murmurM
}
