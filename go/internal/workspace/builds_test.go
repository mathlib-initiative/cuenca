package workspace

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
)

func TestDeclaredBuildsRefuseWhatThePreparationDidNotMake(t *testing.T) {
	root := tempDir(t)
	c := buildcontext.Description{Workspace: "workspace", PackagesFile: "packages.json"}
	for name, packages := range map[string]string{
		"outside":     `[{"name":"a","type":"path","dir":"/elsewhere/a"}]`,
		"parent":      `[{"name":"a","type":"path","dir":"../../a"}]`,
		"not a path":  `[{"name":"a","type":"git","url":"https://example.org/a"}]`,
		"in a build":  `[{"name":"a","type":"path","dir":".lake/build/a"}]`,
		"no dir":      `[{"name":"a","type":"path"}]`,
		"broken file": `[`,
	} {
		put(t, filepath.Join(root, "packages.json"), `{"version":"1.2.0","packages":`+packages+`}`, 0600)
		if builds, err := declaredBuilds(root, c); err == nil {
			t.Fatalf("%s: accepted %v", name, builds)
		}
	}
	// A relative directory counts from the workspace root, as in Lake.
	put(t, filepath.Join(root, "packages.json"), `{"version":"1.2.0","packages":[{"name":"a","type":"path","dir":"vendor/a"},{"name":"b","type":"path","dir":"`+filepath.Join(root, "deps/b")+`"}]}`, 0600)
	builds, err := declaredBuilds(root, c)
	if err != nil || !reflect.DeepEqual(builds, []string{"deps/b/.lake/build", "workspace/.lake/build", "workspace/vendor/a/.lake/build"}) {
		t.Fatalf("declared: %v %v", builds, err)
	}
}
