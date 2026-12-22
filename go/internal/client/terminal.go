package client

import (
	"io"
	"os"
	"unicode/utf8"
)

// isTerminal reports whether w is a character device, as a terminal is.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// logOutput is stdout for the text of a build log. A build can print any
// bytes. A terminal gets the control characters in a visible form, because
// they can change its title, its screen or its input. A file or a pipe gets
// the exact bytes.
func (e *env) logOutput() io.Writer {
	if e.terminal {
		return &visibleWriter{w: e.stdout}
	}
	return e.stdout
}

// visibleWriter writes text with each control character except newline and tab
// in caret notation ("^[" for ESC), or as U+FFFD when it has none.
type visibleWriter struct {
	w io.Writer
	// partial is the start of a character that the last Write cut. It is
	// lost when the log ends there.
	partial []byte
}

func (v *visibleWriter) Write(p []byte) (int, error) {
	data := append(v.partial, p...)
	out := make([]byte, 0, len(data))
	for utf8.FullRune(data) {
		r, size := utf8.DecodeRune(data)
		switch {
		case r == '\n' || r == '\t':
			out = append(out, byte(r))
		case r < 0x20 || r == 0x7f:
			out = append(out, '^', byte(r)^0x40)
		case r < 0xa0 && r >= 0x80:
			out = utf8.AppendRune(out, utf8.RuneError)
		default:
			// An invalid byte becomes U+FFFD here.
			out = utf8.AppendRune(out, r)
		}
		data = data[size:]
	}
	v.partial = append([]byte(nil), data...)
	if _, err := v.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}
