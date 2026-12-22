package buildrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/execution"
	"github.com/mathlib-initiative/cuenca/go/internal/frontend"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// Exercise installed drivers through the real launcher, workers and stub.
// Each subtest has its own source, workspace manager, coordinator and store.
func TestInstalledFrontends(t *testing.T) {
	stub := os.Getenv("CUENCA_TEST_STUB")
	if stub == "" {
		t.Skip("installed toolchain fixture not configured")
	}
	installation := os.Getenv("CUENCA_TEST_BUNDLE")
	if !filepath.IsAbs(installation) {
		t.Fatal("set CUENCA_TEST_BUNDLE to the installed archive root")
	}
	names := []frontend.Name{frontend.Default}
	if alternate := frontend.Name(os.Getenv("CUENCA_TEST_ALTERNATE")); alternate != "" {
		if alternate == frontend.Default || alternate.Validate() != nil {
			t.Fatal("invalid alternate driver")
		}
		names = append(names, alternate)
	}
	for _, selected := range names {
		t.Run(string(selected), func(t *testing.T) {
			t.Parallel()
			cfg, manager := setup(t, "exit 1")
			dir := filepath.Dir(cfg.Directory)
			// Lake seals reusable cache indexes as read-only snapshots.
			// Remove those before testing.T removes the enclosing directory.
			if btrfs.Supported(dir) {
				t.Cleanup(func() {
					for _, store := range []string{"cache", "partial", "failed-cache"} {
						outputs, err := filepath.Glob(filepath.Join(dir, store, "*-index", "outputs"))
						if err != nil {
							t.Error(err)
						}
						for _, snapshot := range outputs {
							if err := btrfs.Destroy(snapshot); err != nil {
								t.Error(err)
							}
						}
					}
				})
			}
			src := filepath.Join(dir, "source")
			file(t, filepath.Join(src, "lakefile.toml"), "name = \"sample\"\ndefaultTargets = [\"Main\"]\n[[lean_lib]]\nname = \"Main\"\nglobs = [\"Main.*\"]\n")
			file(t, filepath.Join(src, "Main/Base.lean"), "module\npublic def baseValue : Nat := 7\n")
			file(t, filepath.Join(src, "Main.lean"), "module\npublic import Main.Base\npublic def exampleValue := baseValue + 1\n")
			lib, base, n, deps := "Main", "+Main.Base", 2, 0
			deferred := os.Getenv("CUENCA_TEST_DEFERRED") != ""
			if deferred {
				if len(names) != 1 {
					t.Fatal("the deferred fixture requires the single frontend check")
				}
				file(t, filepath.Join(src, "lakefile.toml"), `name = "sample"
defaultTargets = ["Main"]
[leanOptions]
compiler.postponeCompile = true
[[lean_lib]]
name = "Main"
globs = ["Main.*"]
`)
			} else if example := os.Getenv("CUENCA_TEST_EXAMPLE"); example != "" {
				src, lib, base, n = example, "Parity", "+Parity.Basic", 4
			} else if batteries := os.Getenv("CUENCA_TEST_BATTERIES"); batteries != "" {
				// The repository's default includes an executable. Compare
				// the actual library target on every driver.
				src, lib, base, n = batteries, "Batteries", "+Batteries.Classes.RatCast", 200
			} else if tau := os.Getenv("CUENCA_TEST_SPLITON"); tau != "" {
				data, err := os.ReadFile(tau)
				if err != nil {
					t.Fatal(err)
				}
				// Exercise a dependency-free module with the original package
				// name, module path and platform-independent cache setting.
				file(t, filepath.Join(src, "lakefile.toml"), `name = "TauCeti"
defaultTargets = ["TauCeti"]
platformIndependent = true
[[lean_lib]]
name = "TauCeti"
globs = ["TauCeti.*"]
`)
				file(t, filepath.Join(src, "TauCeti/Data/String/SplitOn.lean"), string(data))
				file(t, filepath.Join(src, "TauCeti.lean"), "module\npublic import TauCeti.Data.String.SplitOn\n")
				lib, base = "TauCeti", "+TauCeti.Data.String.SplitOn"
			} else if os.Getenv("CUENCA_TEST_WIDE") != "" {
				for i := range 30 {
					file(t, filepath.Join(src, fmt.Sprintf("Main/Leaf%d.lean", i)), fmt.Sprintf("module\npublic import Main.Base\npublic def leaf%d := baseValue + %d\n", i, i))
				}
				n += 30
			} else if os.Getenv("CUENCA_TEST_DEP") != "" {
				file(t, filepath.Join(src, "lakefile.toml"), `name = "sample"
defaultTargets = ["Main"]
[[require]]
name = "dep"
path = "vendor/dep"
[[lean_lib]]
name = "Main"
`)
				file(t, filepath.Join(src, "lake-manifest.json"), `{"version":"1.3.0","packagesDir":".lake/packages","packages":[{"type":"path","name":"dep","dir":"vendor/dep","inherited":false,"configFile":"lakefile.toml","manifestFile":"lake-manifest.json"}]}`)
				file(t, filepath.Join(src, "vendor/dep/lakefile.toml"), `name = "dep"
[[lean_lib]]
name = "Dep"
`)
				file(t, filepath.Join(src, "vendor/dep/Dep.lean"), "module\npublic def x := 6\n")
				file(t, filepath.Join(src, "Main.lean"), "module\npublic import Main.Base\npublic import Dep\npublic def exampleValue := baseValue + x\n")
				deps = 1
			} else if cli := os.Getenv("CUENCA_TEST_CLI"); cli != "" {
				src, lib, base, n = cli, "Cli", "+Cli.Basic", 3
			}
			bundle := filepath.Join(dir, "sample.tar")
			digest, err := prep.CaptureRecipe(t.Context(), src, bundle)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Spec.Source.Location, cfg.Spec.Source.SHA256 = bundle, digest
			root, err := selected.Root(installation)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Frontend, cfg.Spec.ToolchainRoot, cfg.StubBinary = selected, root, stub
			cfg.Output, cfg.WorkerCache, cfg.CriticalPath = OutputNone, true, true
			cfg.CoordinatorHost = "127.0.0.1"
			// Remote host services see the bundle root. Selection occurs
			// independently on each host, before workspace materialization.
			limits := hostexec.Limits{Workers: 1, Slots: 1}
			if worker := os.Getenv("CUENCA_TEST_WORKER"); worker != "" {
				cfg.WorkerBinary = worker
				if root := os.Getenv("CUENCA_NATIVE_EXECUTOR_ROOTFS"); root != "" {
					limits.Executor = execution.Profile{Mode: "offline", RootFS: root, Bubblewrap: os.Getenv("CUENCA_NATIVE_EXECUTOR_BWRAP")}
				}
			}
			if lib == "Batteries" {
				cfg.Targets = []string{lib}
				limits.Slots, cfg.Slots = 4, 4
			}
			remoteCfg := cfg
			remoteCfg.Spec.ToolchainRoot = root
			for range 2 {
				endpoint, _, _, _ := remoteFixtureWithLimits(t, remoteCfg, time.Minute, limits)
				cfg.RemoteWorkers = append(cfg.RemoteWorkers, endpoint)
			}
			config := filepath.Join(dir, "cache.toml")
			const reader = `[[cache.service]]
name = "cache"
kind = "s3"
artifactEndpoint = "http://127.0.0.1:1/artifacts"
revisionEndpoint = "http://127.0.0.1:1/revisions"
`
			file(t, config, reader)
			cfg.LakeCache = &buildcontext.CacheProfile{CacheKey: cfg.Spec.CacheKey, Directory: filepath.Join(dir, "cache"), Config: config, ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(reader))), Service: "cache", Scope: "cuenca/test", IsolateMappings: true}
			if root := os.Getenv("CUENCA_NATIVE_EXECUTOR_ROOTFS"); root != "" {
				cfg.LakeCache.Sandbox = &buildcontext.LakeSandbox{RootFS: root, Bubblewrap: os.Getenv("CUENCA_NATIVE_EXECUTOR_BWRAP")}
				cfg.LakeCache.Publishes = true
			}
			snapshots := os.Getenv("CUENCA_TEST_TEMPLATES") != ""
			if snapshots {
				cfg.Spec.TemplateProject = "sample"
				manager.SetTemplateLimits(workspace.TemplateLimits{PerKey: 2, PerScope: 6})
				cfg.Output = OutputHead
			}
			run := func(id string, jobs int64, rows int) []byte {
				t.Helper()
				cfg.Directory = filepath.Join(dir, id)
				cfg.Spec.AttemptID = id
				start := time.Now()
				r, err := Run(t.Context(), cfg)
				elapsed := time.Since(start)
				if err != nil || r.State != "succeeded" || !r.Cleanup || r.RemoteJobs != jobs || r.Frontend != cfg.Frontend {
					log, _ := os.ReadFile(filepath.Join(cfg.Directory, "build.log"))
					t.Fatalf("%s %s jobs=%d failure=%s: %v\n%s", id, r.State, r.RemoteJobs, r.Error, err, log)
				}
				if snapshots {
					if id == "cold" {
						if _, err := manager.Seal(t.Context(), r.Handles[0], workspace.TrustedScope); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() {
							if err := manager.DeleteTemplate(context.Background(), "cold"); err != nil {
								t.Error(err)
							}
						})
						if _, err := manager.Release(t.Context(), r.Handles[0]); err != nil {
							t.Fatal(err)
						}
					} else if (id == "warm" && r.Template != "cold") || (id == "cross" && r.Template != "") {
						t.Fatalf("%s selected unexpected template %q", id, r.Template)
					}
				}
				data, err := os.ReadFile(filepath.Join(cfg.Directory, "lake-outputs.jsonl"))
				parsed, parseErr := lakemap.Parse(data)
				if err != nil || parseErr != nil || parsed.Len() != rows || strings.Count(string(data), ".ltar") != rows {
					t.Fatalf("%s output map %s: %v", id, data, err)
				}
				active := 0
				for _, h := range r.Hosts {
					if h.Jobs > 0 {
						active++
					}
				}
				t.Logf("%s frontend=%s jobs=%d ms=%d hosts=%d map=%x", id, cfg.Frontend, r.RemoteJobs, elapsed.Milliseconds(), active, sha256.Sum256(data))
				if out := os.Getenv("CUENCA_TEST_PACKS"); id == "cold" && out != "" {
					dest := filepath.Join(out, string(selected))
					if err := os.Mkdir(dest, 0700); err != nil {
						t.Fatal(err)
					}
					names, e := parsed.ArtifactNames()
					if e != nil {
						t.Fatal(e)
					}
					for _, name := range names {
						b, err := os.ReadFile(filepath.Join(cfg.LakeCache.Directory, "artifacts", name))
						if err != nil {
							t.Fatal(err)
						}
						file(t, filepath.Join(dest, name), string(b))
					}
					file(t, filepath.Join(dest, "outputs.jsonl"), string(data))
				}
				return data
			}
			perModule := 2
			if deferred {
				perModule = 3
			}
			cold := run("cold", int64(perModule*n+deps), n)
			path := filepath.Join(cfg.Directory, "lake-outputs.jsonl")
			if snapshots {
				cfg.Output = OutputNone
				run("warm", 0, 0)
			}
			cfg.LakeCache.Mappings = []buildcontext.CacheMapping{{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(cold))}}
			cfg.Frontend = frontend.Default
			if len(names) == 1 {
				cfg.Spec.TemplateProject = ""
			} else if selected == frontend.Default {
				cfg.Frontend = names[1]
			}
			cfg.Spec.ToolchainRoot, err = cfg.Frontend.Root(installation)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Targets = []string{lib, "--wfail"}
			cfg.CriticalPath = true
			if deferred {
				// A cache restore can discard a stale archive when Lake
				// regenerates IR. The audit must still record the declared path.
				restored := run("cross", int64(2*n), n)
				got, _ := lakemap.Parse(restored)
				want, _ := lakemap.Parse(cold)
				if !bytes.Equal(got.Encode(), want.Encode()) {
					t.Fatal("deferred IR changed the canonical map after restore")
				}
				return
			}
			run("cross", int64(deps), 0)
			cfg.Spec.TemplateProject = ""
			// Compile just the base in a fresh store. The retry sees neither
			// the cold store nor any other pack from the first build.
			cfg.LakeCache.Directory = filepath.Join(dir, "partial")
			cfg.LakeCache.Mappings = nil
			cfg.Targets = []string{base}
			single := run("base", 2, 1)
			var row [2]string
			lines := strings.Split(strings.TrimSpace(string(single)), "\n")
			if len(lines) != 2 {
				t.Fatalf("unexpected base map: %s", single)
			}
			if err := json.Unmarshal([]byte(lines[1]), &row); err != nil {
				t.Fatal(err)
			}
			cfg.Targets = nil
			if lib == "Batteries" {
				cfg.Targets = []string{lib}
			}
			cfg.CriticalPath = true
			binding := retrymap.Binding{RequestID: "build", Attempt: "base", Project: "sample", CacheKey: cfg.Spec.CacheKey, SourceSHA256: digest, ToolchainSHA256: cfg.Spec.ToolchainSHA256, CatalogGeneration: strings.Repeat("f", 32)}
			cfg.LakeCache.CatalogGeneration = binding.CatalogGeneration
			retry, err := retrymap.Encode(binding, map[string]string{row[0]: row[1]})
			if err != nil {
				t.Fatal(err)
			}
			retryPath := filepath.Join(dir, "retry.json")
			file(t, retryPath, string(retry))
			cfg.LakeCache.RetryMap = &buildcontext.RetryMap{Path: retryPath, SHA256: fmt.Sprintf("%x", sha256.Sum256(retry)), Expect: binding}
			result := run("retry", int64(2*(n-1)+deps), n)
			// Insertion order depends on job completion. Compare the same
			// canonical encoding the publisher uses, retaining every row.
			got, _ := lakemap.Parse(result)
			want, _ := lakemap.Parse(cold)
			if !bytes.Equal(got.Encode(), want.Encode()) {
				t.Fatal("retry and cold maps differ")
			}
			if lib == "Main" && n == 2 && deps == 0 {
				// Failure in a dependent must preserve only the completed
				// base. A compiler error must not be reported as lost work.
				file(t, filepath.Join(src, "Main.lean"), "module\npublic import Main.Base\npublic def broken := missingConstant\n")
				failed := filepath.Join(dir, "broken.tar")
				sum, err := prep.CaptureRecipe(t.Context(), src, failed)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Spec.Source.Location, cfg.Spec.Source.SHA256 = failed, sum
				cfg.LakeCache.Directory, cfg.LakeCache.RetryMap = filepath.Join(dir, "failed-cache"), nil
				cfg.Directory, cfg.Spec.AttemptID = filepath.Join(dir, "failed"), "failed"
				cfg.Output, cfg.KeepFailedHead = OutputHead, true
				r, err := Run(t.Context(), cfg)
				if err == nil || r.Failure != FailureBuild || !r.HeadRetained || !r.Cleanup || r.RemoteJobs != 3 {
					t.Fatalf("partial failure: state=%s class=%s jobs=%d retained=%t err=%v", r.State, r.Failure, r.RemoteJobs, r.HeadRetained, err)
				}
				partial, err := os.ReadFile(filepath.Join(cfg.Directory, "lake-outputs.jsonl"))
				if err != nil || !bytes.Equal(partial, single) {
					t.Fatalf("partial failure lost the valid base: %v", err)
				}
				if _, err := manager.Release(t.Context(), r.Handles[0]); err != nil {
					t.Fatal(err)
				}
				t.Logf("failed frontend=%s retained exactly the valid base", cfg.Frontend)
			}
		})
	}
}
