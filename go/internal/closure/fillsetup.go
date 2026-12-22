package closure

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
)

// FillSetup writes the Lean setup file data to w with arts in the place of its
// empty importArts map. It edits the file as raw JSON so every other
// field keeps Lean's shape (options is an object, plugins is an array of
// objects). The caller reads and publishes the file.
//
// FillSetup writes nothing and returns an error when data is not valid JSON,
// has no importArts field, or has a non-empty importArts. The
// caller decides whether an empty arts map is acceptable for the expansion it
// holds.
func FillSetup(w io.Writer, data []byte, arts map[string][][]string) error {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&top); err != nil {
		return fmt.Errorf("invalid setup JSON: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid setup JSON: trailing data")
	}
	raw, ok := top["importArts"]
	if !ok {
		return errors.New("invalid setup JSON: no importArts field")
	}
	var existing map[string]json.RawMessage
	if err := json.Unmarshal(raw, &existing); err != nil {
		return fmt.Errorf("invalid setup JSON: importArts: %w", err)
	}
	if len(existing) > 0 {
		return fmt.Errorf("importArts already non-empty (%d modules)", len(existing))
	}
	return writeSetupJSON(w, top, arts)
}

// writeSetupJSON retains only the input recipe, sorted map keys, and one
// module's encoded artifacts. Encoding the complete map with json.Marshal
// or Encoder.Encode would buffer the entire expanded setup in memory.
func writeSetupJSON(dst io.Writer, top map[string]json.RawMessage, arts map[string][][]string) error {
	w := bufio.NewWriterSize(dst, 64<<10)
	enc := json.NewEncoder(w)
	var writeErr error
	write := func(s string) {
		if writeErr == nil {
			_, writeErr = w.WriteString(s)
		}
	}
	encode := func(v any) {
		if writeErr == nil {
			writeErr = enc.Encode(v)
		}
	}
	fields := make([]string, 0, len(top))
	for field := range top {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	modules := make([]string, 0, len(arts))
	for module := range arts {
		modules = append(modules, module)
	}
	sort.Strings(modules)
	write("{")
	for i, field := range fields {
		if i > 0 {
			write(",")
		}
		encode(field)
		write(":")
		if field != "importArts" {
			if writeErr == nil {
				_, writeErr = w.Write(top[field])
			}
			continue
		}
		write("{")
		for j, module := range modules {
			if j > 0 {
				write(",")
			}
			encode(module)
			write(":")
			// Normalize nil groups locally without copying the map or
			// modifying artifact slices shared with the closure cache.
			groups := arts[module]
			value := make([][]string, len(groups))
			for k, group := range groups {
				if group == nil {
					group = []string{}
				}
				value[k] = group
			}
			encode(value)
		}
		write("}")
	}
	write("}")
	if writeErr != nil {
		return writeErr
	}
	return w.Flush()
}
