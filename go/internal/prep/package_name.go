package prep

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// lakePackageName follows Lean's JSON Name decoder and PackageEntry.dirName.
// The directory uses Name.toString with escape=false. The identity distinguishes
// string and numeric components, including names that render to one directory.
// Source lookup uses the directory; bundles and overrides retain the raw name.
func lakePackageName(name string) (directory, identity string, err error) {
	invalid := fmt.Errorf("invalid Lake package name %q", name)
	if name == "[anonymous]" {
		return name, "[]", nil
	}
	if name == "" || !utf8.ValidString(name) {
		return "", "", invalid
	}
	var parts, keys []string
	for rest := name; ; {
		var part, kind string
		switch first, _ := utf8.DecodeRuneInString(rest); {
		case first == '«':
			end := strings.IndexRune(rest, '»')
			if end < 0 {
				return "", "", invalid
			}
			part, rest, kind = rest[len("«"):end], rest[end+len("»"):], "s"
		case first >= '0' && first <= '9':
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			part, rest, kind = strings.TrimLeft(rest[:end], "0"), rest[end:], "n"
			if part == "" {
				part = "0"
			}
		case leanNameFirst(first):
			end := 0
			for _, r := range rest {
				if !leanNameRest(r) {
					break
				}
				end += utf8.RuneLen(r)
			}
			part, rest, kind = rest[:end], rest[end:], "s"
		default:
			return "", "", invalid
		}
		parts, keys = append(parts, part), append(keys, kind+part)
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ".") || len(rest) == 1 {
			return "", "", invalid
		}
		rest = rest[1:]
	}
	key, _ := json.Marshal(keys)
	return strings.Join(parts, "."), string(key), nil
}

// Init/Meta/Defs.lean defines explicit identifier ranges, not Unicode categories.
func leanNameFirst(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' ||
		r >= 0x3b1 && r <= 0x3c9 && r != 0x3bb ||
		r >= 0x391 && r <= 0x3a9 && r != 0x3a0 && r != 0x3a3 ||
		r >= 0x3ca && r <= 0x3fb || r >= 0x1f00 && r <= 0x1ffe ||
		r >= 0x2100 && r <= 0x214f || r >= 0x1d49c && r <= 0x1d59f ||
		r >= 0xc0 && r <= 0xff && r != 0xd7 && r != 0xf7 ||
		r >= 0x100 && r <= 0x17f
}

func leanNameRest(r rune) bool {
	return leanNameFirst(r) || r >= '0' && r <= '9' || r == '\'' || r == '!' || r == '?' ||
		r >= 0x2080 && r <= 0x2089 || r >= 0x2090 && r <= 0x209c ||
		r >= 0x1d62 && r <= 0x1d6a || r == 0x2c7c
}
