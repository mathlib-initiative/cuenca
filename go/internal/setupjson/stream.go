package setupjson

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

// RH aggregator modules exceed 128 MiB before path translation. Keep a finite
// decoded and translated bound while allowing their full module-system setup.
const MaxBytes = 256 << 20
const MaxToken = 1 << 20

// TranslateStream preserves JSON values, including unknown fields and exact
// number tokens. It bounds token size and nesting before compiler execution.
// It writes w in small pieces; the caller buffers and publishes the file.
func TranslateStream(w io.Writer, r io.Reader, tr *pathmap.PathTranslator) error {
	return translateStream(w, r, tr, MaxBytes)
}

func translateStream(w io.Writer, r io.Reader, tr *pathmap.PathTranslator, maxBytes int) error {
	d := json.NewDecoder(&tokenReader{r: r})
	d.UseNumber()
	total := 0
	put := func(s string) error {
		total += len(s)
		if total > maxBytes {
			return fmt.Errorf("translated setup JSON exceeds %d bytes: %w", maxBytes, artifactio.ErrTooLarge)
		}
		n, err := io.WriteString(w, s)
		if err == nil && n != len(s) {
			err = io.ErrShortWrite
		}
		return err
	}
	var value func(int) error
	value = func(depth int) error {
		if depth > 128 {
			return fmt.Errorf("setup JSON nesting exceeds limit")
		}
		t, err := d.Token()
		if err != nil {
			return err
		}
		if delim, ok := t.(json.Delim); ok {
			if delim != '{' && delim != '[' {
				return fmt.Errorf("unexpected JSON delimiter")
			}
			if err := put(string(delim)); err != nil {
				return err
			}
			first := true
			for d.More() {
				if !first {
					if err := put(","); err != nil {
						return err
					}
				}
				first = false
				if delim == '{' {
					key, err := d.Token()
					if err != nil {
						return err
					}
					s, ok := key.(string)
					if !ok {
						return fmt.Errorf("invalid JSON object key")
					}
					translated, err := tr.TranslateStringLimit(s, MaxToken)
					if err != nil {
						return err
					}
					b, _ := json.Marshal(translated)
					if err := put(string(b) + ":"); err != nil {
						return err
					}
				}
				if err := value(depth + 1); err != nil {
					return err
				}
			}
			end, err := d.Token()
			if err != nil {
				return err
			}
			return put(string(end.(json.Delim)))
		}
		if s, ok := t.(string); ok {
			t, err = tr.TranslateStringLimit(s, MaxToken)
			if err != nil {
				return err
			}
		}
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		return put(string(b))
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		if err != nil {
			return fmt.Errorf("trailing or invalid setup JSON: %w", err)
		}
		return fmt.Errorf("trailing setup JSON")
	}
	return nil
}

// Bound lexical tokens and collapse whitespace runs before decoder buffering.
type tokenReader struct {
	r                      io.Reader
	quoted, escaped, space bool
	size                   int
}

func (r *tokenReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		n, err := r.r.Read(p)
		written := 0
		for _, c := range p[:n] {
			if !r.quoted && (c == ' ' || c == '\n' || c == '\r' || c == '\t') {
				r.size = 0
				if r.space {
					continue
				}
				r.space = true
			} else {
				r.space = false
				if r.quoted {
					r.size++
					if r.escaped {
						r.escaped = false
					} else if c == '\\' {
						r.escaped = true
					} else if c == '"' {
						r.quoted = false
						r.size = 0
					}
				} else {
					switch c {
					case '"':
						r.quoted = true
						r.size = 1
					case '{', '}', '[', ']', ',', ':':
						r.size = 0
					default:
						r.size++
					}
				}
			}
			if r.size > MaxToken {
				return written, fmt.Errorf("setup JSON token exceeds limit")
			}
			p[written] = c
			written++
		}
		if written > 0 || err != nil {
			return written, err
		}
	}
}
