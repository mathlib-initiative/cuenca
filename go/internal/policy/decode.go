package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// Decode reads exactly one JSON value into v. It refuses unknown fields,
// duplicate object keys at any depth and trailing data. Policy files, views
// and the strict authentication bodies use it.
func Decode(data []byte, v any) error {
	if err := uniqueKeys(data); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

// foldKey is the form under which encoding/json matches a key to a field:
// it ignores case, so "Revision_Mode" sets the field revision_mode.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune { return unicode.ToUpper(unicode.ToLower(r)) }, key)
}

// uniqueKeys refuses an object that repeats a key, also in another letter
// case; encoding/json would silently keep the last one. Every map key of a
// policy, a view and an authentication body is lowercase or numeric, so no
// valid input differs only in case.
func uniqueKeys(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value func(depth int) error
	value = func(depth int) error {
		if depth > 64 {
			return fmt.Errorf("JSON nesting is too deep")
		}
		t, err := d.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name := key.(string)
				if seen[foldKey(name)] {
					return fmt.Errorf("duplicate JSON key %q", name)
				}
				seen[foldKey(name)] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		case json.Delim('['):
			for d.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
			_, err = d.Token()
			return err
		}
		return nil
	}
	return value(0)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}
