package buildcontext

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sandboxTestMounts lays out a store, a phase overlay and a build the way
// buildWithCache does. Paths need not exist for arguments and binds.
func sandboxTestMounts(root string) lakeMounts {
	store := filepath.Join(root, "store")
	return lakeMounts{
		readOnly: []string{filepath.Join(root, "toolchain"), filepath.Join(root, "packages.json"), filepath.Join(root, "result", "inputs")},
		writable: []string{filepath.Join(root, "work"), filepath.Join(root, "tmp"), filepath.Join(root, "result", "produced.log")},
		view:     filepath.Join(store, "projects", "tauceti", publicIndexWork),
		lowers:   []string{filepath.Join(store, "artifacts")},
		upper:    filepath.Join(store, BuildsDirectoryName, "s1", "upper"),
		work:     filepath.Join(store, BuildsDirectoryName, "s1", "work"),
		store:    store,
	}
}

// argumentIndex returns the index of the first occurrence of the sequence.
func argumentIndex(args []string, sequence ...string) int {
	for i := 0; i+len(sequence) <= len(args); i++ {
		if slices.Equal(args[i:i+len(sequence)], sequence) {
			return i
		}
	}
	return -1
}

func TestLakeSandboxArgumentsExposeOnlyNamedPaths(t *testing.T) {
	root := t.TempDir()
	rootfs := filepath.Join(root, "rootfs")
	writeCacheTestFile(t, filepath.Join(rootfs, "etc", "resolv.conf"), "", 0644)
	s := &LakeSandbox{Bubblewrap: "/usr/bin/bwrap", RootFS: rootfs}
	m := sandboxTestMounts(root)
	// A private view inside the frozen inputs must be bound after them.
	m.view = filepath.Join(root, "result", "inputs", "cache")
	env := []string{"LAKE_CACHE_DIR=" + m.view, "PATH=/bin", "HOST_TOKEN=secret", "LEAN_PATH=", "DECLARED=yes", "LAKE_X=old", "LAKE_X=new", "RUST_MIN_STACK=268435456"}
	args, err := s.options(m, sandboxEnvironment(env, map[string]string{"DECLARED": "yes"}, filepath.Join(root, "work")), filepath.Join(root, "work"), true)
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != "--die-with-parent" || argumentIndex(args, "--ro-bind", rootfs, "/") < 0 || argumentIndex(args, "--tmpfs", "/state") < 0 || argumentIndex(args, "--tmpfs", "/tmp") < 0 {
		t.Fatalf("missing base isolation: %q", args)
	}
	for _, flag := range []string{"--unshare-user", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--disable-userns", "--assert-userns-disabled", "--clearenv"} {
		if !slices.Contains(args, flag) {
			t.Fatalf("missing %s: %q", flag, args)
		}
	}
	// The sandbox keeps the host network, so no option names the network.
	if slices.Contains(args, "--unshare-net") || slices.Contains(args, "--share-net") {
		t.Fatalf("unexpected network option: %q", args)
	}
	if argumentIndex(args, "--ro-bind-try", "/etc/resolv.conf", "/etc/resolv.conf") < 0 || slices.Contains(args, "/etc/hosts") {
		t.Fatalf("name resolution binds follow the root's files: %q", args)
	}
	for _, path := range m.readOnly {
		if argumentIndex(args, "--ro-bind", path, path) < 0 || argumentIndex(args, "--bind", path, path) >= 0 {
			t.Fatalf("%s is not exactly read-only: %q", path, args)
		}
	}
	for _, path := range append(slices.Clone(m.writable), m.view) {
		if argumentIndex(args, "--bind", path, path) < 0 {
			t.Fatalf("%s is not writable: %q", path, args)
		}
	}
	if argumentIndex(args, "--ro-bind", filepath.Join(root, "result", "inputs"), filepath.Join(root, "result", "inputs")) > argumentIndex(args, "--bind", m.view, m.view) {
		t.Fatal("the view inside the frozen inputs is bound before its parent")
	}
	overlay := argumentIndex(args, "--overlay-src", m.lowers[0], "--overlay", m.upper, m.work, filepath.Join(m.view, "artifacts"))
	if overlay < 0 || overlay < argumentIndex(args, "--bind", m.view, m.view) {
		t.Fatalf("the artifact overlay is missing or precedes the view: %q", args)
	}
	for i, arg := range args {
		if arg == "/config" || strings.HasPrefix(arg, "/config/") || (arg == m.store && args[i-1] != "--overlay-src") {
			t.Fatalf("host path %s reaches the sandbox: %q", arg, args)
		}
		if (arg == "--bind" || arg == "--ro-bind") && within(m.store, args[i+1]) && args[i+1] != m.view {
			t.Fatalf("store path %s is bound: %q", args[i+1], args)
		}
	}
	tail := argumentIndex(args, "--chdir", filepath.Join(root, "work"), "--json-status-fd", "3", "--sync-fd", "5")
	if tail < 0 || tail+6 != len(args) || slices.Contains(args, "--") {
		t.Fatalf("wrong option tail: %q", args)
	}
	var set []string
	for i := range args {
		if args[i] == "--setenv" {
			set = append(set, args[i+1]+"="+args[i+2])
		}
	}
	want := []string{"DECLARED=yes", "GIT_ALLOW_PROTOCOL=", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LAKE_CACHE_DIR=" + m.view, "LAKE_X=new", "LEAN_PATH=", "PATH=/bin", "PWD=" + filepath.Join(root, "work"), "RUST_MIN_STACK=268435456"}
	if !slices.Equal(set, want) {
		t.Fatalf("sandbox environment = %q, want %q", set, want)
	}
}

// The build capability travels only through the args pipe. The launcher's
// own argument list, which every local user can read, never holds it.
func TestLakeSandboxCapabilityStaysOutOfTheLauncherArguments(t *testing.T) {
	root := t.TempDir()
	s := &LakeSandbox{Bubblewrap: "/usr/bin/bwrap", RootFS: filepath.Join(root, "rootfs")}
	m := sandboxTestMounts(root)
	token := strings.Repeat("7e", 32)
	work := filepath.Join(root, "work")
	options, err := s.options(m, sandboxEnvironment([]string{"LAKE_DIST_TOKEN=" + token, "PATH=/bin"}, nil, work), work, false)
	if err != nil {
		t.Fatal(err)
	}
	if argumentIndex(options, "--setenv", "LAKE_DIST_TOKEN", token) < 0 || slices.Contains(options, "--sync-fd") {
		t.Fatalf("the Lake environment lost the capability or gained a sync descriptor: %q", options)
	}
	encoded, err := encodeOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "\x00LAKE_DIST_TOKEN\x00"+token+"\x00") || !strings.HasSuffix(string(encoded), "\x00") {
		t.Fatalf("options are not NUL-terminated: %q", encoded)
	}
	public := sandboxCommandLine([]string{"/toolchain/bin/lake", "--packages=/p.json", "build"})
	if want := []string{"--args", "4", "--", "/toolchain/bin/lake", "--packages=/p.json", "build"}; !slices.Equal(public, want) {
		t.Fatalf("launcher arguments = %q, want %q", public, want)
	}
	for _, arg := range public {
		if strings.Contains(arg, token) || strings.Contains(arg, "LAKE_DIST_TOKEN") {
			t.Fatalf("the capability reaches the launcher arguments: %q", public)
		}
	}
	if _, err := encodeOptions([]string{"--setenv", "A", "nul\x00inside"}); err == nil {
		t.Fatal("an option with a NUL byte was encoded")
	}
}

func TestLakeSandboxMountsRefuseStoreAndReservedPaths(t *testing.T) {
	root := t.TempDir()
	for name, change := range map[string]func(*lakeMounts){
		"store writable":         func(m *lakeMounts) { m.writable = append(m.writable, m.store) },
		"artifacts writable":     func(m *lakeMounts) { m.writable = append(m.writable, m.lowers[0]) },
		"builds read-only":       func(m *lakeMounts) { m.readOnly = append(m.readOnly, filepath.Join(m.store, BuildsDirectoryName)) },
		"store parent":           func(m *lakeMounts) { m.readOnly = append(m.readOnly, root) },
		"other project index":    func(m *lakeMounts) { m.readOnly = append(m.readOnly, filepath.Join(m.store, "projects", "rh")) },
		"proc":                   func(m *lakeMounts) { m.readOnly = append(m.readOnly, "/proc/1") },
		"tmp root":               func(m *lakeMounts) { m.writable = append(m.writable, "/tmp") },
		"relative":               func(m *lakeMounts) { m.writable = append(m.writable, "work") },
		"both modes":             func(m *lakeMounts) { m.readOnly = append(m.readOnly, m.writable[0]) },
		"view in artifacts":      func(m *lakeMounts) { m.view = filepath.Join(m.lowers[0], "view") },
		"view in builds":         func(m *lakeMounts) { m.view = filepath.Join(m.store, BuildsDirectoryName, "view") },
		"view containing store":  func(m *lakeMounts) { m.view = root },
		"upper inside artifacts": func(m *lakeMounts) { m.upper = filepath.Join(m.lowers[0], "upper") },
	} {
		t.Run(name, func(t *testing.T) {
			m := sandboxTestMounts(root)
			m.readOnly, m.writable = slices.Clone(m.readOnly), slices.Clone(m.writable)
			change(&m)
			s := &LakeSandbox{Bubblewrap: "/usr/bin/bwrap", RootFS: filepath.Join(root, "rootfs")}
			if _, err := s.options(m, nil, filepath.Join(root, "work"), false); err == nil {
				t.Fatal("unsafe mount set was accepted")
			}
		})
	}
}

func TestLakeSandboxCheckNeedsRealPathsAndMountPoints(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := sandboxTestMounts(root)
	for _, path := range append(append(slices.Clone(m.readOnly), m.writable...), m.view, m.lowers[0], m.upper, m.work) {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	rootfs := filepath.Join(root, "rootfs")
	needsMountPoint := !within("/tmp", root) && !within("/state", root)
	if needsMountPoint {
		if err := m.check(rootfs); err == nil || !strings.Contains(err.Error(), "mount point") {
			t.Fatalf("a bind without a mount point in the root was accepted: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(rootfs, root), 0755); err != nil {
			t.Fatal(err)
		}
		for _, path := range append(append(slices.Clone(m.readOnly), m.writable...), m.view) {
			if err := os.MkdirAll(filepath.Join(rootfs, path), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := m.check(rootfs); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(m.writable[0], link); err != nil {
		t.Fatal(err)
	}
	if needsMountPoint {
		if err := os.MkdirAll(filepath.Join(rootfs, link), 0755); err != nil {
			t.Fatal(err)
		}
	}
	linked := m
	linked.writable = append(slices.Clone(m.writable), link)
	if err := linked.check(rootfs); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a redirected bind source was accepted: %v", err)
	}
	if err := os.RemoveAll(m.upper); err != nil {
		t.Fatal(err)
	}
	if err := m.check(rootfs); err == nil {
		t.Fatal("a missing overlay upper directory was accepted")
	}
}

func TestLakeSandboxExitStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		exit   int
		ok     bool
	}{
		{"{\"child-pid\": 12}\n{\"exit-code\": 3}\n", 3, true},
		{"{\"child-pid\": 12}\n", -1, true},
		{"", -1, true},
		{"{\"exit-code\": 0}{\"exit-code\": 1}", 0, false},
		{"not json", 0, false},
	} {
		exit, err := sandboxExit([]byte(tc.status))
		if (err == nil) != tc.ok {
			t.Fatalf("%q: error %v", tc.status, err)
		}
		if tc.ok && (tc.exit < 0) != (exit == nil) || exit != nil && *exit != tc.exit {
			t.Fatalf("%q: exit %v, want %d", tc.status, exit, tc.exit)
		}
	}
	if _, err := sandboxExit([]byte(strings.Repeat(" ", 4097))); err == nil {
		t.Fatal("an oversized status was accepted")
	}
}

func TestCreateSandboxFiles(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing")
	writeCacheTestFile(t, existing, "kept", 0600)
	fresh := filepath.Join(dir, "fresh")
	if err := CreateSandboxFiles(existing, fresh); err != nil {
		t.Fatal(err)
	}
	if got := readIndexTestText(t, existing); got != "kept" {
		t.Fatalf("an existing file changed: %q", got)
	}
	if info, err := os.Lstat(fresh); err != nil || !info.Mode().IsRegular() || info.Size() != 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("fresh file: %v, %v", info, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(existing, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, dir, "relative"} {
		if err := CreateSandboxFiles(path); err == nil {
			t.Fatalf("%s was accepted as a sandbox file", path)
		}
	}
}

func TestCacheProfileRuntimeFieldsStayOutOfTheRecord(t *testing.T) {
	dir := t.TempDir()
	p := CacheProfile{CacheKey: strings.Repeat("b", 64), Directory: filepath.Join(dir, "cache"), Config: filepath.Join(dir, "config.toml"), ConfigSHA256: mappingPin(""), Service: "cuenca", Scope: "cuenca/test"}
	plain, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	p.Project, p.Writable = "tauceti", []string{filepath.Join(dir, "tmp")}
	p.Sandbox = &LakeSandbox{Bubblewrap: "/usr/bin/bwrap", RootFS: "/opt/rootfs"}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	withContext, err := json.Marshal(p)
	if err != nil || string(withContext) != string(plain) {
		t.Fatalf("build context changed the recorded profile: %s, %v", withContext, err)
	}
	if p.IndexDirectory() != filepath.Join(dir, "cache", "projects", "tauceti") {
		t.Fatalf("index directory = %s", p.IndexDirectory())
	}
	var frozen CacheProfile
	frozen.InheritRuntime(&p)
	p.Writable[0], p.Sandbox.RootFS = "/changed", "/changed"
	if frozen.Project != "tauceti" || frozen.Writable[0] != filepath.Join(dir, "tmp") || frozen.Sandbox == nil || frozen.Sandbox.RootFS != "/opt/rootfs" {
		t.Fatalf("frozen copy shares or lost the build context: %+v", frozen)
	}
	legacy := CacheProfile{Directory: p.Directory}
	if legacy.IndexDirectory() != p.Directory {
		t.Fatal("a profile without a project moved the legacy index")
	}
	for name, change := range map[string]func(*CacheProfile){
		"project path":      func(p *CacheProfile) { p.Project = "../rh" },
		"project uppercase": func(p *CacheProfile) { p.Project = "RH" },
		"writable relative": func(p *CacheProfile) { p.Writable = []string{"tmp"} },
		"writable root":     func(p *CacheProfile) { p.Writable = []string{"/"} },
		"sandbox relative":  func(p *CacheProfile) { p.Sandbox = &LakeSandbox{Bubblewrap: "bwrap", RootFS: "/opt/rootfs"} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := p
			change(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatal("invalid build context was accepted")
			}
		})
	}
}

// A configured sandbox that cannot start stops the build before Lake runs.
// Nothing falls back to the unsandboxed path.
func TestSandboxedBuildHasNoUnsandboxedFallback(t *testing.T) {
	for name, isolate := range map[string]bool{"invalid sandbox": true, "shared mappings": false} {
		t.Run(name, func(t *testing.T) {
			desc, p, outputs, _ := cacheBuildFixture(t)
			dir := filepath.Dir(desc)
			calls := filepath.Join(dir, "calls")
			p.IsolateMappings = isolate
			p.Sandbox = &LakeSandbox{Bubblewrap: filepath.Join(dir, "missing-bwrap"), RootFS: filepath.Join(dir, "missing-rootfs")}
			base := append(os.Environ(), "LAKE_DIST_PRODUCED_LOG="+filepath.Join(dir, "produced.log"), "CACHE_TEST_CALLS="+calls)
			if err := buildWithCache(t.Context(), desc, nil, base, p, outputs, io.Discard, io.Discard); err == nil {
				t.Fatal("the build ran without its configured sandbox")
			}
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("Lake ran: %v", err)
			}
			if _, err := os.Stat(filepath.Join(p.Directory, BuildsDirectoryName)); !os.IsNotExist(err) {
				t.Fatalf("a build overlay was created: %v", err)
			}
		})
	}
}

func TestNativeLakeWorkspace(t *testing.T) {
	c := Description{Workspace: "/state/source", LakeDir: "/state/source/lean/.lake", ToolchainRoot: "/opt/toolchain"}
	r := newHeadRunner(c, &LakeSandbox{}, nil)
	if r.workspace != "/state/source/lean" || !slices.Equal(r.mounts.readOnly, []string{c.ToolchainRoot}) ||
		!slices.Equal(r.mounts.writable, []string{c.Workspace}) {
		t.Fatalf("native Lake working directory %s, mounts %+v", r.workspace, r.mounts)
	}
}
