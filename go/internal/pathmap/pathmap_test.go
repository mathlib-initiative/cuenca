package pathmap

import "testing"

var (
	headWorkspace     = "/Users/example/mathlib4"
	headLakeDir       = "/Users/example/mathlib4/.lake"
	headToolchain     = "/Users/example/.elan/toolchains/v4/bin"
	headToolchainRoot = "/Users/example/.elan/toolchains/v4"

	workerRoots = WorkerRoots{
		Workspace:     "/Users/example/mathlib4",
		LakeDir:       "/tmp/worker-1/lake-dir",
		Toolchain:     "/Users/example/.elan/toolchains/v4/bin",
		ToolchainRoot: "/Users/example/.elan/toolchains/v4",
	}
)

func mk() *PathTranslator {
	return New(headWorkspace, headLakeDir, headToolchain, headToolchainRoot, workerRoots)
}

func TestEmpty(t *testing.T) {
	if got := mk().TranslateString(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
}

func TestExactRoot(t *testing.T) {
	if got := mk().TranslateString(headLakeDir); got != workerRoots.LakeDir {
		t.Fatalf("got %q want %q", got, workerRoots.LakeDir)
	}
}

func TestPrefix(t *testing.T) {
	in := headLakeDir + "/build/lib/lean/Mathlib/Init.olean"
	want := workerRoots.LakeDir + "/build/lib/lean/Mathlib/Init.olean"
	if got := mk().TranslateString(in); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLakeDirUnderWorkspaceWinsByLength(t *testing.T) {
	// .lake is nested under workspace; the longer prefix must win.
	in := headLakeDir + "/packages/batteries/.lake/build/lib/lean/X.olean"
	want := workerRoots.LakeDir + "/packages/batteries/.lake/build/lib/lean/X.olean"
	if got := mk().TranslateString(in); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestNoRootInPath(t *testing.T) {
	if got := mk().TranslateString("/etc/passwd"); got != "/etc/passwd" {
		t.Fatalf("unrelated path mutated: %q", got)
	}
}

func TestLeanPathColonJoinedAllEntriesTranslated(t *testing.T) {
	// Every entry of LEAN_PATH must be rewritten, not only the leading one.
	tr := mk()
	in := headLakeDir + "/build/lib/lean:" +
		headLakeDir + "/packages/batteries/.lake/build/lib/lean:" +
		"/some/other/path"
	want := workerRoots.LakeDir + "/build/lib/lean:" +
		workerRoots.LakeDir + "/packages/batteries/.lake/build/lib/lean:" +
		"/some/other/path"
	if got := tr.TranslateString(in); got != want {
		t.Fatalf("\n got=%q\nwant=%q", got, want)
	}
}

func TestNoRecursionWhenWorkerContainsHead(t *testing.T) {
	// worker_workspace contains head_workspace as a substring. The pass must
	// write the worker bytes without scanning them again.
	tr := New("/foo", "", "", "", WorkerRoots{
		Workspace: "/foo/bar", LakeDir: "/x", Toolchain: "/y", ToolchainRoot: "/z",
	})
	in := "/foo/Mathlib/Init.lean"
	want := "/foo/bar/Mathlib/Init.lean"
	if got := tr.TranslateString(in); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestTranslateArgs(t *testing.T) {
	tr := mk()
	in := []string{
		headWorkspace + "/Mathlib/Init.lean",
		"-o",
		headLakeDir + "/build/lib/lean/Mathlib/Init.olean",
	}
	got := tr.TranslateArgs(in)
	want := []string{
		workerRoots.Workspace + "/Mathlib/Init.lean",
		"-o",
		workerRoots.LakeDir + "/build/lib/lean/Mathlib/Init.olean",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("args[%d]: got %q want %q", i, got[i], want[i])
		}
	}
}

func TestTranslateEnvLeanPath(t *testing.T) {
	tr := mk()
	in := map[string]string{
		"LEAN_PATH": headLakeDir + "/build/lib/lean:" + headLakeDir + "/packages/p/lib",
		"PATH":      "/usr/bin:/bin",
	}
	got := tr.TranslateEnv(in)
	wantLP := workerRoots.LakeDir + "/build/lib/lean:" + workerRoots.LakeDir + "/packages/p/lib"
	if got["LEAN_PATH"] != wantLP {
		t.Errorf("LEAN_PATH: got %q want %q", got["LEAN_PATH"], wantLP)
	}
	if got["PATH"] != "/usr/bin:/bin" {
		t.Errorf("PATH should not change: %q", got["PATH"])
	}
}

func TestNew_DropsEmptyHeadRoots(t *testing.T) {
	// Empty head roots would otherwise match everywhere.
	tr := New("", "", "", "", WorkerRoots{
		Workspace: "/w", LakeDir: "/lh", Toolchain: "/tc", ToolchainRoot: "/tcr",
	})
	if got := tr.TranslateString("/etc/passwd"); got != "/etc/passwd" {
		t.Fatalf("empty-roots case mutated path: %q", got)
	}
}

func TestTranslationRespectsPathBoundaries(t *testing.T) {
	tr := New("/head", "", "", "", WorkerRoots{Workspace: "/worker"})
	for input, want := range map[string]string{
		"/head-other/x":   "/head-other/x",
		"/other/head/x":   "/other/head/x",
		"--root=/head":    "--root=/worker",
		"/head:/head/lib": "/worker:/worker/lib",
		"cat '/head/a b'": "cat '/worker/a b'",
	} {
		if got := tr.TranslateString(input); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
}
