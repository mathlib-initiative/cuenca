//go:build linux

package hostservice

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/attempt"
	"github.com/mathlib-initiative/cuenca/go/internal/btrfs"
	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/diskspace"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

// btrfsFilesystem mounts a new Btrfs filesystem of size bytes in a loop
// device, as the data filesystem of a host. It needs root and btrfs-progs;
// without them the test is skipped.
func btrfsFilesystem(t *testing.T, size int64) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("a loop-mounted Btrfs filesystem needs root")
	}
	if _, err := exec.LookPath("mkfs.btrfs"); err != nil {
		t.Skip("a loop-mounted Btrfs filesystem needs btrfs-progs")
	}
	dir := t.TempDir()
	image, mount := filepath.Join(dir, "data.img"), filepath.Join(dir, "data")
	if err := os.Mkdir(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(image)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, command := range [][]string{{"mkfs.btrfs", "-q", image}, {"mount", "-o", "loop,user_subvol_rm_allowed", image, mount}} {
		if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
			t.Skipf("%v: %v %s", command, err, out)
		}
	}
	// The sources keep their directories open: a lazy unmount.
	t.Cleanup(func() { exec.Command("umount", "--lazy", mount).Run() })
	return mount
}

// fill writes n files of size bytes, the oldest first, one second apart
// from start, and returns their names.
func fill(t *testing.T, dir, ext string, n, size int, start time.Time) []string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, min(size, 1<<20))
	var names []string
	for i := range n {
		name := fmt.Sprintf("%016x.%s", start.UnixNano()+int64(i), ext)
		data[0], data[1] = byte(i), byte(i>>8)
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for written := 0; written < size; written += len(data) {
			if _, err := f.Write(data[:min(len(data), size-written)]); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		at := start.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

// The local simulation of the free-space rule on a small Btrfs filesystem:
// two native stores with more files than one window, a Mathlib cache that a
// build holds, an ended attempt that is not yet released, and two templates.
// The loop brings the free space back above the target. The oldest files and
// the older template go; the held store and the outputs of the attempt stay;
// the status shows complete runs.
func TestFreeSpaceLoopOnBtrfs(t *testing.T) {
	state := btrfsFilesystem(t, 3<<30)
	root := filepath.Join(state, "host")
	key := environment
	workspaces, err := workspace.NewLocal(filepath.Join(root, "workspaces"), nil)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := attempt.Open(filepath.Join(root, "attempts"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	day := 24 * time.Hour

	// The head's store: the oldest files. The worker's native cache: newer.
	head := filepath.Join(state, "native-lake-cache", key)
	worker := workspaces.NativeCacheDirectory(key)
	headFiles := fill(t, filepath.Join(head, "artifacts"), "olean", WindowNames+1000, 48<<10, now.Add(-3*day))
	workerFiles := fill(t, filepath.Join(worker, "artifacts"), "olean", WindowNames+1000, 48<<10, now.Add(-2*day))
	mathlib := filepath.Join(state, "artifact-cache", "mathlib", key)
	mathlibFiles := fill(t, mathlib, "ltar", 50, 1<<20, now.Add(-4*day))
	for _, dir := range []string{head, worker, mathlib} {
		if err := os.WriteFile(filepath.Join(dir, "cuenca.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A build holds the Mathlib cache.
	held, err := buildcontext.Lock(filepath.Join(mathlib, "cuenca.lock"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	// An ended attempt that the controller has not released names some of
	// the oldest files of the head's store.
	spec := attempt.Spec{Version: attempt.Version, Name: "r-a1", SourceFormat: "git-recipe-v2", SourceSHA256: fmt.Sprintf("%064x", 1),
		CacheKey: key, LakeArguments: []string{"Main"}, DeadlineSeconds: 600, ToolchainSHA256: fmt.Sprintf("%064x", 2)}
	attempts.MaxRunningAttempts, attempts.StartLimit = 1, time.Minute
	if _, err := attempts.Accept(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	run, err := attempts.Begin(spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	published := headFiles[:20]
	var outputs strings.Builder
	outputs.WriteString("\"2026-03-17\"\n")
	for i, name := range published {
		fmt.Fprintf(&outputs, "[\"%016x\",{\"o\":%q}]\n", i, name)
	}
	if err := os.MkdirAll(attempts.ResultDirectory(spec.Name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attempts.ResultDirectory(spec.Name), "lake-outputs.jsonl"), []byte(outputs.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.End(); err != nil {
		t.Fatal(err)
	}

	// Two templates: one sealed before every file, one now.
	templates := filepath.Join(root, "workspaces", "templates")
	for i, sealed := range []time.Time{now.Add(-5 * day), now} {
		id := fmt.Sprintf("build-%d", i)
		dir := filepath.Join(templates, workspace.Spec{AttemptID: id, ParticipantID: workspace.HeadParticipant}.Handle())
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := btrfs.Create(filepath.Join(dir, "data")); err != nil {
			t.Fatal(err)
		}
		fill(t, filepath.Join(dir, "data", "work"), "olean", 1, 256<<20, sealed)
		record, _ := json.Marshal(workspace.Template{Version: 1, ID: id, Key: workspace.TemplateKey{Project: "demo", CacheKey: key, Format: workspace.TemplateFormat,
			DependencySourcesSHA256: strings.Repeat("e", 64), RootConfigSHA256: strings.Repeat("f", 64)}, SealedAt: sealed})
		if err := os.WriteFile(filepath.Join(dir, "record.json"), record, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Other data takes the free space to 300 MiB below the target.
	exec.Command("sync").Run()
	free, total, err := diskspace.Measure(state)
	if err != nil {
		t.Fatal(err)
	}
	target := diskspace.Target(total)
	if free < target+(300<<20) {
		fill(t, filepath.Join(state, "other"), "bin", 1, 1<<20, now)
	} else {
		fill(t, filepath.Join(state, "other"), "bin", 1, int(free-target+(300<<20)), now)
	}
	exec.Command("sync").Run()
	if free, _, _ = diskspace.Measure(state); free >= target {
		t.Fatalf("free %d is not below the target %d", free, target)
	}

	tasks := CacheTasks(key, Stores{Head: head, WorkerNative: worker, Mathlib: MathlibGlob(state, key)}, attempts)
	loop := &diskspace.Loop{Path: root, Tasks: append([]diskspace.Task{{Name: "templates", Source: workspaces.TemplateSource()}}, tasks...)}
	// Btrfs counts the space of removed files and of a deleted subvolume
	// at a later commit; the loop runs once a minute. The test commits and
	// waits for the deleted subvolumes after each pass.
	for range 5 {
		loop.Pass(t.Context())
		for _, command := range [][]string{{"btrfs", "filesystem", "sync", state}, {"btrfs", "subvolume", "sync", state}, {"btrfs", "filesystem", "sync", state}} {
			if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v %s", command, err, out)
			}
		}
		if free, _, _ = diskspace.Measure(state); free >= target {
			break
		}
	}
	status := loop.Status()
	if free < target {
		t.Fatalf("free %d is below the target %d after the passes: %+v", free, target, status)
	}
	// The older template went; the new one stays.
	ids := []string{}
	list, err := workspaces.Templates()
	if err != nil {
		t.Fatal(err)
	}
	for _, tpl := range list {
		ids = append(ids, tpl.ID)
	}
	if !slices.Equal(ids, []string{"build-1"}) {
		t.Fatalf("templates %v", ids)
	}
	// The held store and the outputs of the attempt stay.
	if got := present(t, mathlib); len(got) != len(mathlibFiles)+1 {
		t.Fatalf("the held Mathlib cache lost files: %d", len(got))
	}
	left := present(t, filepath.Join(head, "artifacts"))
	for _, name := range published {
		if !slices.Contains(left, name) {
			t.Fatalf("the output %s of the retained attempt went", name)
		}
	}
	// Inside each store the oldest files went first: Btrfs lists a
	// directory in the order of creation. Between stores the order holds
	// only inside a round.
	for dir, all := range map[string][]string{filepath.Join(head, "artifacts"): headFiles[len(published):], filepath.Join(worker, "artifacts"): workerFiles} {
		stays := map[string]bool{}
		for _, name := range present(t, dir) {
			stays[name] = true
		}
		// all is in the order of time.
		kept := false
		for _, name := range all {
			if stays[name] {
				kept = true
			} else if kept {
				t.Fatalf("%s went from %s while an older file stays", name, dir)
			}
		}
	}
	if len(left) == len(headFiles) {
		t.Fatal("no file of the head's store went")
	}
	if status.LastComplete.IsZero() {
		t.Fatalf("status %+v", status)
	}
	for _, task := range status.Tasks {
		if busy := task.Name == "mathlib/"+key; busy != (task.Skip == "store_busy") || busy && task.Skips == 0 {
			t.Fatalf("status %+v", task)
		}
	}
	t.Logf("free %d MiB, target %d MiB, status %+v", free>>20, target>>20, status)
}
