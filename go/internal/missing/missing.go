// Package missing bounds the pages of the missing list (the inputs that a
// worker lacks) and other control messages, and encodes repeated path
// prefixes. Artifact contents continue to use the streaming HTTP transport.
package missing

import (
	"encoding/binary"
	"fmt"
)

const (
	// Version 3 distinguishes inherited files from accepted and transferred
	// inputs. A version mismatch must never silently enable path-only reuse.
	VerifiedVersion = 3
	MaxPaths        = 4096
	MaxBytes        = 1 << 20
)

// BatchEnd returns a byte- and count-bounded prefix of paths starting at start.
// The allowance covers protobuf string tags and lengths. An oversized single
// path fails instead of producing an oversized control message.
func BatchEnd(paths []string, start int) (int, error) {
	end, size := start, 0
	for end < len(paths) && end-start < MaxPaths {
		n := len(paths[end]) + 16
		if n > MaxBytes {
			return start, fmt.Errorf("missing list path exceeds %d bytes", MaxBytes-16)
		}
		if size+n > MaxBytes {
			break
		}
		size += n
		end++
	}
	return end, nil
}

// Encode stores each path as unsigned-varint common-prefix length, unsigned-
// varint suffix length, then suffix bytes. Prefixes refer to the previous path
// within this message only; no synchronized dictionary or head DAG walk is needed.
func Encode(paths []string) ([]byte, error) {
	end, err := BatchEnd(paths, 0)
	if err != nil {
		return nil, err
	}
	if end != len(paths) {
		return nil, fmt.Errorf("missing list requires multiple pages")
	}
	var out []byte
	previous := ""
	for _, p := range paths {
		i := 0
		for i < len(p) && i < len(previous) && p[i] == previous[i] {
			i++
		}
		out = binary.AppendUvarint(out, uint64(i))
		out = binary.AppendUvarint(out, uint64(len(p)-i))
		out = append(out, p[i:]...)
		previous = p
	}
	return out, nil
}

// Decode limits both the wire representation and expanded allocations.
func Decode(data []byte) ([]string, error) {
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("packed missing list too large")
	}
	var paths []string
	previous, size := "", 0
	for len(data) > 0 {
		prefix, n := binary.Uvarint(data)
		if n <= 0 || prefix > uint64(len(previous)) {
			return nil, fmt.Errorf("invalid missing list prefix")
		}
		data = data[n:]
		suffix, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, fmt.Errorf("invalid missing list suffix")
		}
		data = data[n:]
		if suffix > uint64(len(data)) || prefix+suffix+16 > MaxBytes {
			return nil, fmt.Errorf("invalid missing list path length")
		}
		size += int(prefix+suffix) + 16
		if size > MaxBytes || len(paths) >= MaxPaths {
			return nil, fmt.Errorf("expanded missing list too large")
		}
		p := previous[:int(prefix)] + string(data[:int(suffix)])
		paths = append(paths, p)
		previous = p
		data = data[int(suffix):]
	}
	return paths, nil
}

// ReadyKey separates a complete artifact closure from its node file.
// It is an affinity key only, never a path submitted to an artifact endpoint.
func ReadyKey(node string) string { return "cuenca:closure-ready:" + node }
