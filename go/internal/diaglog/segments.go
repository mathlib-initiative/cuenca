package diaglog

import (
	"fmt"
	"io"
	"strconv"
	"strings"
)

// A Segment places a run of view bytes in the stream that the writers wrote:
// view bytes [Offset, Offset+Size) are stream bytes [Position,
// Position+Size). A reader that follows a log keeps its stream position, which
// rotation does not move. The omission marker belongs to no segment.
type Segment struct{ Position, Offset, Size int64 }

// Segments lists where the view's bytes are in the written stream, in order.
func (v *View) Segments() Segments {
	segs, offset := Segments{}, int64(0)
	for _, p := range v.pieces {
		if p.position >= 0 && p.size > 0 {
			segs = append(segs, Segment{p.position, offset, p.size})
		}
		offset += p.size
	}
	return segs
}

// Section reads n view bytes from offset. Live tail pieces keep their
// generation checks.
func (v *View) Section(offset, n int64) io.Reader {
	var readers []io.Reader
	at := int64(0)
	for _, p := range v.pieces {
		if n <= 0 {
			break
		}
		if offset < at+p.size {
			local := max(offset-at, 0)
			take := min(p.size-local, n)
			readers = append(readers, io.LimitReader(p.from(local), take))
			offset, n = offset+take, n-take
		}
		at += p.size
	}
	return io.MultiReader(readers...)
}

// Segments of one view, in stream order.
type Segments []Segment

// Locate finds the bytes of the stream from position on, at most limit of
// them, in one segment. It returns their view offset, the stream position
// where they start and their count. start is after position when rotation
// overwrote the bytes between them; at the end of the stream, or past it, n
// is 0 and start is position.
func (segs Segments) Locate(position, limit int64) (offset, start, n int64) {
	for _, s := range segs {
		if position >= s.Position+s.Size {
			continue
		}
		start = max(position, s.Position)
		return s.Offset + start - s.Position, start, min(limit, s.Position+s.Size-start)
	}
	return 0, position, 0
}

// String encodes the segments for a header: POSITION:OFFSET:SIZE, separated
// by commas.
func (segs Segments) String() string {
	parts := make([]string, len(segs))
	for i, s := range segs {
		parts[i] = fmt.Sprintf("%d:%d:%d", s.Position, s.Offset, s.Size)
	}
	return strings.Join(parts, ",")
}

// ParseSegments reads String's form. The segments must be in order and must
// not overlap, in the stream or in the view.
func ParseSegments(text string) (Segments, error) {
	segs := Segments{}
	if text == "" {
		return segs, nil
	}
	for part := range strings.SplitSeq(text, ",") {
		fields := strings.Split(part, ":")
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid log segment %q", part)
		}
		var v [3]int64
		for i, f := range fields {
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid log segment %q", part)
			}
			v[i] = n
		}
		s := Segment{v[0], v[1], v[2]}
		if n := len(segs); n > 0 && (s.Position < segs[n-1].Position+segs[n-1].Size || s.Offset < segs[n-1].Offset+segs[n-1].Size) {
			return nil, fmt.Errorf("log segments overlap")
		}
		segs = append(segs, s)
	}
	return segs, nil
}
