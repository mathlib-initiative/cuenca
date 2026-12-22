package prep

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPackageNamesMatchLean(t *testing.T) {
	raw, err := os.ReadFile("testdata/package-names.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Input, Directory string
		Valid            bool
		Components       []string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Input, func(t *testing.T) {
			directory, identity, err := lakePackageName(c.Input)
			if (err == nil) != c.Valid {
				t.Fatalf("validity differs from Lean: %v (want %v)", err, c.Valid)
			}
			if !c.Valid {
				return
			}
			var parts []string
			if json.Unmarshal([]byte(identity), &parts) != nil || directory != c.Directory || !reflect.DeepEqual(parts, c.Components) {
				t.Fatalf("directory=%q components=%v, want %q %v", directory, parts, c.Directory, c.Components)
			}
		})
	}
}

func TestCaptureRejectsUnsafeDecodedDirectories(t *testing.T) {
	for _, name := range []string{"«»", "«.»", "«..»", "«../escape»", "«/absolute»", "«a/b»", "«a\\b»", "«a\nb»", "«a:b»"} {
		t.Run(name, func(t *testing.T) {
			base, src, _ := fixture(t)
			manifest, _ := json.Marshal(map[string]any{"version": "1.3.0", "packages": []any{map[string]string{"type": "git", "name": name}}})
			put(t, filepath.Join(src, "lake-manifest.json"), string(manifest))
			_, err := CaptureRecipe(t.Context(), src, filepath.Join(base, "source.tar"))
			if err == nil || !strings.Contains(err.Error(), "invalid/duplicate") && !strings.Contains(err.Error(), "unsafe/colliding") {
				t.Fatalf("expected unsafe directory rejection before lookup, got %v", err)
			}
		})
	}
}
