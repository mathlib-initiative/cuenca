package policy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const examplePath = "../../../examples/deployment/policy-reference.json"

func example(t *testing.T) Policy {
	t.Helper()
	p, err := Load(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Every written view loads back, and no view carries access data.
func TestViewsCarryNoAccessData(t *testing.T) {
	p := example(t)
	dir := t.TempDir()
	if err := p.WriteViews(dir); err != nil {
		t.Fatal(err)
	}
	host, err := LoadHostView(filepath.Join(dir, HostViewFile))
	if err != nil || !reflect.DeepEqual(host, p.HostView()) {
		t.Fatalf("host view %+v %v", host, err)
	}
	cache, err := LoadCacheView(filepath.Join(dir, CacheViewFile))
	if err != nil || !reflect.DeepEqual(cache, p.CacheView()) {
		t.Fatalf("cache view %+v %v", cache, err)
	}
	if want := (CacheProject{Scope: "leanprover-community/riemann-hypothesis", RevisionMaps: true, PlatformIndependent: true}); cache.Projects["rh"] != want {
		t.Fatalf("rh cache view %+v", cache.Projects["rh"])
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("views %v %v", entries, err)
	}
	a := p.Access
	secrets := []string{"principal", "\"ci\"", a.GitHubOIDC.Audience, a.GitHubLogin.ClientID, "583231", "example-org", "callback", "100000001"}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets {
			if strings.Contains(string(data), s) {
				t.Fatalf("%s contains access data %q", e.Name(), s)
			}
		}
	}
}

// The view loaders check their own fields without the rest of a project.
func TestViewRefusals(t *testing.T) {
	dir := t.TempDir()
	for name, c := range map[string]struct {
		file, data string
	}{
		"host toolchain":       {HostViewFile, `{"version":1,"projects":{"a":{"repository":"https://github.com/o/r","toolchain":"stable"}}}`},
		"host repository":      {HostViewFile, `{"version":1,"projects":{"a":{"repository":"https://gitlab.com/o/r","toolchain":"o/r:v1"}}}`},
		"cache scope suffix":   {CacheViewFile, `{"version":1,"projects":{"a":{"scope":"o/r.git"}}}`},
		"cache flags":          {CacheViewFile, `{"version":1,"projects":{"a":{"scope":"o/r","platform_independent":true}}}`},
		"cache scope repeated": {CacheViewFile, `{"version":1,"projects":{"a":{"scope":"o/r"},"b":{"scope":"O/R"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			if err := os.WriteFile(path, []byte(c.data), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			if c.file == HostViewFile {
				_, err = LoadHostView(path)
			} else {
				_, err = LoadCacheView(path)
			}
			if err == nil {
				t.Fatal("accepted an invalid view")
			}
		})
	}
}

func TestPolicyRefusals(t *testing.T) {
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(f func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		data, _ := json.Marshal(m)
		return data
	}
	obj := func(m map[string]any, path ...string) map[string]any {
		for _, key := range path {
			m = m[key].(map[string]any)
		}
		return m
	}
	for name, data := range map[string][]byte{
		"duplicate project key": []byte(strings.Replace(string(raw), `"tauceti": {`, `"rh": {`, 1)),
		"unknown field":         edit(func(m map[string]any) { obj(m, "projects", "rh")["native_cache"] = true }),
		"principal unknown project": edit(func(m map[string]any) {
			obj(m, "access", "principals", "ci")["projects"] = []any{"rh", "mathlib"}
		}),
		"repository not GitHub": edit(func(m map[string]any) { obj(m, "projects", "rh")["repository"] = "https://gitlab.com/a/b" }),
		"shared repository": edit(func(m map[string]any) {
			obj(m, "projects", "tauceti")["repository"] = "https://github.com/leanprover-community/riemann-hypothesis.git"
		}),
		"non-canonical toolchain": edit(func(m map[string]any) { obj(m, "projects", "rh")["toolchain"] = "stable" }),
		"platform independent without revision maps": edit(func(m map[string]any) {
			obj(m, "projects", "rh", "cache")["revision_maps"] = false
		}),
		"duplicate key in another case": []byte(strings.Replace(string(raw), `"remote_workers": 2,`, `"remote_workers": 2, "Remote_Workers": 64,`, 1)),
		"caller_sha from another repository": edit(func(m map[string]any) {
			delete(obj(m, "access", "github_oidc", "projects", "rh"), "revision_mode")
		}),
		"unpinned reusable workflow": edit(func(m map[string]any) {
			obj(m, "access", "github_oidc", "projects", "rh")["job_workflow_ref"] = "example-org/cuenca-ci/.github/workflows/cuenca-build.yml@refs/heads/main"
		}),
		"login user outside principal": edit(func(m map[string]any) {
			obj(m, "access", "principals", "ci")["projects"] = []any{"rh"}
		}),
		"dashboard without observer": edit(func(m map[string]any) {
			delete(obj(m, "access"), "observer")
			delete(obj(m, "access", "github_login"), "browser")
		}),
		"non-canonical callback": edit(func(m map[string]any) {
			obj(m, "access", "github_login", "browser")["callback_url"] = "https://dashboard.example.org:443/auth/callback"
		}),
		"short session": edit(func(m map[string]any) { obj(m, "access", "github_login")["session_seconds"] = 60 }),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(data)
			if err == nil {
				t.Fatal("accepted an invalid policy")
			}
			t.Log(err)
		})
	}
}

func TestLargeProjectCatalog(t *testing.T) {
	p := example(t)
	principal := p.Access.Principals["ci"]
	user := p.Access.GitHubLogin.Users["583231"]
	for i := range 64 {
		name := fmt.Sprintf("package-%d", i)
		project := p.Projects["rh"]
		project.PackageDir = name
		workflow := p.Access.GitHubOIDC.Projects["rh"]
		workflow.WorkflowRef = strings.Replace(workflow.WorkflowRef, "cuenca.yml", name+".yml", 1)
		p.Access.GitHubOIDC.Projects[name] = workflow
		p.Projects[name] = project
		principal.Projects = append(principal.Projects, name)
		user.Projects = append(user.Projects, name)
		p.Access.Observer.Projects = append(p.Access.Observer.Projects, name)
	}
	p.Access.Principals["ci"] = principal
	p.Access.GitHubLogin.Users["583231"] = user
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := p.WriteViews(dir); err != nil {
		t.Fatal(err)
	}
	host, err := LoadHostView(filepath.Join(dir, HostViewFile))
	if err != nil || !reflect.DeepEqual(host, p.HostView()) {
		t.Fatalf("host view does not round trip: %v", err)
	}
	cache, err := LoadCacheView(filepath.Join(dir, CacheViewFile))
	if err != nil || !reflect.DeepEqual(cache, p.CacheView()) {
		t.Fatalf("cache view does not round trip: %v", err)
	}
	p.Access.Observer.Projects = append(p.Access.Observer.Projects, "package-63")
	if err := p.Validate(); err == nil {
		t.Fatal("accepted duplicate project at end of large allowlist")
	}
}

func TestMonorepoProjects(t *testing.T) {
	p := example(t)
	sibling := p.Projects["rh"]
	sibling.Repository = sibling.RepositoryURL() + ".git"
	sibling.PackageDir = "packages/second"
	p.Projects["second"] = sibling
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := p.WriteViews(dir); err != nil {
		t.Fatal(err)
	}
	host, err := LoadHostView(filepath.Join(dir, HostViewFile))
	if err != nil || !reflect.DeepEqual(host, p.HostView()) {
		t.Fatalf("package roots: %+v %v", host, err)
	}
	cache, err := LoadCacheView(filepath.Join(dir, CacheViewFile))
	if err != nil || cache.Projects["second"] != cache.Projects["rh"] {
		t.Fatalf("repository cache: %+v %v", cache, err)
	}
	for name, change := range map[string]func(*Project){
		"duplicate directory":   func(s *Project) { s.PackageDir = p.Projects["rh"].PackageDir },
		"case alias":            func(s *Project) { s.Repository = strings.Replace(s.Repository, "leanprover", "LeanProver", 1) },
		"different publication": func(s *Project) { s.Cache.PlatformIndependent = !s.Cache.PlatformIndependent },
	} {
		t.Run(name, func(t *testing.T) {
			bad := sibling
			change(&bad)
			p.Projects["second"] = bad
			if err := p.Validate(); err == nil {
				t.Fatal("accepted conflicting projects")
			}
		})
	}
}

func TestProjectLayout(t *testing.T) {
	for _, dir := range []string{"", "/root", "../outside", "a/../b", "a//b", "a/.git", "a/.lake/b", "a\nb", "a\\b"} {
		if validLayout(dir, "locked") {
			t.Errorf("accepted package_dir %q", dir)
		}
	}
	if validLayout(".", "") || validLayout("lean", "lake update") || !validLayout(".", "locked") || !validLayout("dir/lean", "post_update") {
		t.Fatal("wrong preparation policy")
	}
}

func TestProjectFrontend(t *testing.T) {
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if p.Projects["rh"].Build.Frontend != "default" || p.Projects["tauceti"].Build.Frontend.Effective() != "default" {
		t.Fatal("unexpected frontend")
	}
	p, err = Parse([]byte(strings.Replace(string(data), `"default"`, `"alternative"`, 1)))
	if err != nil || p.Projects["rh"].Build.Frontend != "alternative" || p.Projects["tauceti"].Build.Frontend.Effective() != "default" {
		t.Fatalf("independent frontends: %v", err)
	}
	for _, value := range []string{`"bad.name"`, `"../bin/lake"`, `""`, `null`, `false`} {
		input := strings.Replace(string(data), `"default"`, value, 1)
		if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), "frontend") {
			t.Errorf("frontend %s: %v", value, err)
		}
	}
}
