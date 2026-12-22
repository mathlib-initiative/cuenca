package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend/frontendtest"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
)

// generationLake models the part of Lake that decides what a build exports.
// A module of modules.txt ("<input hash> <name>") is current when its trace in
// the root package's build directory holds its input hash. Otherwise the
// build restores it when the cache view has an output for the hash, or
// compiles it. As with LAKE_DIST_CACHE_CHANGED_ONLY, the output map names only
// the compiled modules. CACHE_TEST_JOBS lists the restores and compilations.
const generationLake = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo fixture-lake; exit 0; fi
shift
mkdir -p "$LAKE_CACHE_DIR/outputs"
if [ "$1" = cache ]; then
  sed 1d "$3" | while IFS= read -r line; do
    printf '%s\n' "$line" > "$LAKE_CACHE_DIR/outputs/$(printf '%s' "$line" | cut -c3-18)"
  done
  exit 0
fi
mkdir -p .lake/build
printf '"2026-03-17"\n' > "$3"
while read -r hash name; do
  if [ "$(cat ".lake/build/$name.trace" 2>/dev/null)" = "$hash" ]; then continue; fi
  printf '%s\n' "$hash" > ".lake/build/$name.trace"
  if [ -f "$LAKE_CACHE_DIR/outputs/$hash" ]; then
    echo "restore $name" >> "$CACHE_TEST_JOBS"
  else
    echo "compile $name" >> "$CACHE_TEST_JOBS"
    printf '["%s","%s.olean"]\n' "$hash" "$hash" >> "$3"
  fi
done < modules.txt
`

// A head keeps a trusted template while the project's catalog starts over.
// The template is of the earlier catalog generation, so the next publishing
// build starts cold and publishes every module again. A stale profile replica
// of the same generation still starts from the template and rebuilds
// nothing. (The cache service refuses a publication of another generation:
// cacheservice TestPublicationOfAnotherCatalogGenerationIsRefused.)
func TestCatalogGenerationSelectsTemplatesOfItsCatalog(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	toolchain := filepath.Join(dir, "toolchain")
	write(filepath.Join(toolchain, "bin", "lean"), "#!/bin/sh\necho fixture-lean\n", 0o700)
	write(filepath.Join(toolchain, "bin", "lake"), generationLake, 0o700)
	frontendtest.Install(t, toolchain)
	work, cacheKey := filepath.Join(dir, "work"), strings.Repeat("b", 64)
	for _, root := range []string{work, filepath.Join(work, ".lake")} {
		write(filepath.Join(root, ".lake-cuenca-attempt"), "generation-test\n", 0o600)
	}
	write(filepath.Join(work, "modules.txt"), "00000000000000a1 A\n00000000000000a2 B\n00000000000000a3 C\n", 0o600)
	write(filepath.Join(dir, "packages.json"), "{}", 0o600)
	write(filepath.Join(dir, "use.lock"), "", 0o600)
	inspected, err := buildcontext.InspectToolchain(toolchain)
	if err != nil {
		t.Fatal(err)
	}
	description, _ := json.Marshal(buildcontext.Description{Version: buildcontext.FlexibleVersion, AttemptID: "generation-test", ParticipantID: HeadParticipant,
		SourceSHA256: strings.Repeat("a", 64), CacheKey: cacheKey, ToolchainSHA256: strings.Repeat("d", 64), Workspace: "work", LakeDir: "work/.lake",
		PackagesFile: "packages.json", ToolchainRoot: toolchain, Toolchain: inspected, UseLock: filepath.Join(dir, "use.lock"), BuildDirectories: []string{"work/.lake/build"}})
	filename := filepath.Join(dir, buildcontext.Filename)
	write(filename, string(description), 0o600)
	write(filepath.Join(dir, "config.toml"), "", 0o600)
	profile := &buildcontext.CacheProfile{CacheKey: cacheKey, Directory: filepath.Join(dir, "cache"), Config: filepath.Join(dir, "config.toml"),
		ConfigSHA256: cacheDigest(nil), Service: "cuenca", Scope: "cuenca/test", IsolateMappings: true}
	// catalog sets the profile's one private map and its generation, as the
	// profile sync does on a head.
	catalog := func(generation string, accepted lakemap.Map) {
		t.Helper()
		data := accepted.Encode()
		path := filepath.Join(dir, "maps", cacheDigest(data)+".jsonl")
		write(path, string(data), 0o600)
		profile.CatalogGeneration = generation
		profile.Mappings = []buildcontext.CacheMapping{{Path: path, SHA256: cacheDigest(data)}}
	}

	// The head's template store: what a seal keeps of the workspace (the root
	// package's build directory and the record beside the description).
	kept := []string{filepath.Join("work", ".lake", "build"), buildcontext.TemplateMaps}
	var templates []storedTemplate
	spec := Spec{TemplateProject: "rh", CacheKey: cacheKey, ToolchainSHA256: strings.Repeat("d", 64)}
	outputs, jobs := filepath.Join(dir, "outputs.jsonl"), filepath.Join(dir, "jobs")
	var log bytes.Buffer
	// build starts the head workspace as the manager does: from the newest
	// template of its key, or empty. It runs one publishing build and
	// publishes as the cache service does: the accepted map is the profile's
	// map merged with the output map. Then the head is sealed.
	build := func() (start, ran string, accepted lakemap.Map) {
		t.Helper()
		spec.CatalogGeneration = profile.CatalogGeneration
		key := spec.templateKeyOf(strings.Repeat("e", 64), strings.Repeat("f", 64))
		for _, path := range kept {
			if err := os.RemoveAll(filepath.Join(dir, path)); err != nil {
				t.Fatal(err)
			}
		}
		start = "cold"
		if template, ok := selectTemplate(templates, []TemplateKey{key}); ok {
			start = "template"
			for _, path := range kept {
				if err := os.CopyFS(filepath.Join(dir, path), os.DirFS(filepath.Join(template.data(), path))); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
		}
		log.Reset()
		if err := os.WriteFile(jobs, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		env := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_JOBS="+jobs)
		if err := buildcontext.BuildReporting(context.Background(), filename, buildcontext.BuildRequest{}, env, profile, outputs, &log, &log, nil); err != nil {
			t.Fatalf("%v\n%s", err, &log)
		}
		baseline, err := lakemap.Parse(mustReadFile(t, profile.Mappings[0].Path))
		if err != nil {
			t.Fatal(err)
		}
		built, err := lakemap.Parse(mustReadFile(t, outputs))
		if err != nil {
			t.Fatal(err)
		}
		accepted = lakemap.Merge(baseline, built)
		id := fmt.Sprintf("seal-%d", len(templates))
		sealed := storedTemplate{ID: id, Key: key, SealedAt: time.Now(), dir: filepath.Join(dir, "templates", id)}
		for _, path := range kept {
			if err := os.CopyFS(filepath.Join(sealed.data(), path), os.DirFS(filepath.Join(dir, path))); err != nil {
				t.Fatal(err)
			}
		}
		templates = append([]storedTemplate{sealed}, templates...)
		return start, string(mustReadFile(t, jobs)), accepted
	}
	names := func(m lakemap.Map) int {
		t.Helper()
		list, err := m.ArtifactNames()
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}

	first, second := strings.Repeat("1", 32), strings.Repeat("2", 32)
	catalog(first, lakemap.New())
	start, ran, accepted := build()
	if start != "cold" || ran != "compile A\ncompile B\ncompile C\n" || names(accepted) != 3 {
		t.Fatalf("the first build: %s, %q, %d artifacts", start, ran, names(accepted))
	}
	catalog(first, accepted)
	if start, ran, again := build(); start != "template" || ran != "" || !bytes.Equal(again.Encode(), accepted.Encode()) {
		t.Fatalf("the repeat: %s, %q\n%s", start, ran, &log)
	}

	// A stale replica of the same generation lacks the template's rows. The
	// build still starts from the template and rebuilds nothing.
	catalog(first, lakemap.New())
	if start, ran, _ := build(); start != "template" || ran != "" {
		t.Fatalf("a stale replica: %s, %q\n%s", start, ran, &log)
	}

	// The catalog starts over: a new generation with the empty start map.
	// The head keeps its templates, but none is of the new generation.
	catalog(second, lakemap.New())
	start, ran, over := build()
	if start != "cold" || ran != "compile A\ncompile B\ncompile C\n" {
		t.Fatalf("the build after the catalog started over: %s, %q\n%s", start, ran, &log)
	}
	if !bytes.Equal(over.Encode(), accepted.Encode()) || names(over) != names(accepted) {
		t.Fatalf("the accepted map after the catalog started over differs:\n%s\nbefore:\n%s", over.Encode(), accepted.Encode())
	}
	// The next build of the new generation starts from its template.
	catalog(second, over)
	if start, ran, _ := build(); start != "template" || ran != "" {
		t.Fatalf("the repeat in the new generation: %s, %q", start, ran)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
