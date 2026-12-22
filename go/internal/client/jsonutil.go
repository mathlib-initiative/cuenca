package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

var integerLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// decode reads exactly one JSON value. Numbers stay json.Number, so that
// integer can tell an integer from a float.
func decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return value, nil
}

// decodeObject reads one JSON object, or fails with the fixed text msg and
// the exit code of a reply that is not valid.
func decodeObject(raw []byte, msg string) (map[string]any, error) {
	value, err := decode(raw)
	m, ok := value.(map[string]any)
	if err != nil || !ok {
		return nil, invalidReply(msg)
	}
	return m, nil
}

// integer is the value of a JSON number without a fraction or an exponent.
func integer(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok || !integerLiteral.MatchString(string(number)) {
		return 0, false
	}
	n, err := strconv.ParseInt(string(number), 10, 64)
	return n, err == nil
}

// truthy reports whether a decoded JSON value is not null, false, zero or
// empty.
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func objectAt(value map[string]any, key string) map[string]any {
	m, _ := value[key].(map[string]any)
	return m
}

// field and object make a JSON object that keeps the order of its keys.
type field struct {
	key   string
	value any
}

type object []field

func (o object) MarshalJSON() ([]byte, error) {
	b := []byte{'{'}
	for i, f := range o {
		if i > 0 {
			b = append(b, ',')
		}
		key, err := marshal(f.key)
		if err != nil {
			return nil, err
		}
		value, err := marshal(f.value)
		if err != nil {
			return nil, err
		}
		b = append(append(append(b, key...), ':'), value...)
	}
	return append(b, '}'), nil
}

func marshal(value any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

// canonical encodes a value with sorted keys, no spaces and only ASCII, as
// Python's json.dumps(sort_keys=True, separators=(',', ':')) does.
func canonical(value any) ([]byte, error) {
	data, err := marshal(value)
	if err != nil {
		return nil, err
	}
	generic, err := decode(data)
	if err != nil {
		return nil, err
	}
	if data, err = marshal(generic); err != nil {
		return nil, err
	}
	return asciiJSON(data), nil
}

// asciiJSON escapes non-ASCII text as \u sequences. JSON holds
// non-ASCII bytes only inside strings, so a rune-level pass is exact.
func asciiJSON(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		if data[i] < utf8.RuneSelf {
			out = append(out, data[i])
			i++
			continue
		}
		r, size := utf8.DecodeRune(data[i:])
		i += size
		if r >= 0x10000 {
			high, low := utf16.EncodeRune(r)
			out = fmt.Appendf(out, `\u%04x\u%04x`, high, low)
		} else {
			out = fmt.Appendf(out, `\u%04x`, r)
		}
	}
	return out
}

// printRaw writes a JSON reply with two-space indentation and its own key order.
func printRaw(w io.Writer, raw []byte) error {
	var b bytes.Buffer
	if err := json.Indent(&b, bytes.TrimSpace(raw), "", "  "); err != nil {
		return invalidReply("invalid controller response")
	}
	b.WriteByte('\n')
	if _, err := w.Write(asciiJSON(b.Bytes())); err != nil {
		return fail("cannot write output")
	}
	return nil
}

func printJSON(w io.Writer, value any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return fail("invalid output")
	}
	if _, err := w.Write(asciiJSON(b.Bytes())); err != nil {
		return fail("cannot write output")
	}
	return nil
}

var errOutput = fail("cannot write output files")

// createNew creates a file that must not exist yet.
func createNew(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errOutput
	}
	return f, nil
}

func syncClose(f *os.File) error {
	err := f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return errOutput
	}
	return nil
}

func writeNew(path string, data []byte) error {
	f, err := createNew(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return errOutput
	}
	return syncClose(f)
}

// writeAtomic replaces path with complete, synced bytes.
func writeAtomic(path string, data []byte, prefix string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, prefix+"*")
	if err != nil {
		return errOutput
	}
	temporary := f.Name()
	defer os.Remove(temporary)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return errOutput
	}
	if err := syncClose(f); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return errOutput
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return errOutput
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return errOutput
	}
	return nil
}

// writeCanonical writes canonical JSON and a newline atomically.
func writeCanonical(path string, value any) error {
	data, err := canonical(value)
	if err != nil {
		return fail("invalid output")
	}
	return writeAtomic(path, append(data, '\n'), ".cuenca-")
}
