// Package envutil edits and reads KEY=VAL environment lists for exec.Cmd.
package envutil

import "slices"

import "strings"

// Overlay returns a copy of base with any KEY=VAL pair whose KEY also appears
// in extras dropped, then every k=v from extras appended.
func Overlay(base []string, extras map[string]string) []string {
	out := make([]string, 0, len(base)+len(extras))
	override := make(map[string]struct{}, len(extras))
	for k := range extras {
		override[k] = struct{}{}
	}
	for _, kv := range base {
		before, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		if _, ok := override[before]; !ok {
			out = append(out, kv)
		}
	}
	for k, v := range extras {
		out = append(out, k+"="+v)
	}
	return out
}

// Value returns the last definition of a variable in an environment snapshot.
func Value(environment []string, name string) string {
	for _, e := range slices.Backward(environment) {
		key, value, ok := strings.Cut(e, "=")
		if ok && key == name {
			return value
		}
	}
	return ""
}
