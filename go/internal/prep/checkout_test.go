package prep

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// workingFiles is sourceTree without Git's own files.
func workingFiles(t *testing.T, root string) map[string]sourceEntry {
	t.Helper()
	files := sourceTree(t, root)
	for name := range files {
		if strings.HasPrefix(name, ".git/") {
			delete(files, name)
		}
	}
	return files
}

func TestCheckoutUsesSharedMirrorForPrivateCheckouts(t *testing.T) {
	base, src, _ := fixture(t)
	put(t, filepath.Join(src, "Lib/Helper.lean"), "def helper := 2\n")
	if err := os.Symlink("Lib/Helper.lean", filepath.Join(src, "helper-link")); err != nil {
		t.Fatal(err)
	}
	committedRepository(t, src)
	url := "file://" + filepath.ToSlash(src)
	first := gitOutput(t, src, "rev-parse", "HEAD")
	pinned := workingFiles(t, src)
	mirrors := filepath.Join(base, "mirrors")
	pin := Repository{URL: url, Commit: first}

	one := filepath.Join(base, "one")
	if err := Checkout(t.Context(), mirrors, pin, one); err != nil {
		t.Fatal(err)
	}
	if got := gitOutput(t, one, "rev-parse", "HEAD"); got != first {
		t.Fatalf("HEAD is %s, want %s", got, first)
	}
	if err := exec.Command("git", "-C", one, "symbolic-ref", "-q", "HEAD").Run(); err == nil {
		t.Fatal("checkout HEAD is not detached")
	}
	if got := gitOutput(t, one, "config", "--get", "remote.origin.url"); got != url {
		t.Fatalf("origin is %q, want the repository URL", got)
	}
	if got := gitOutput(t, one, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Fatal("checkout does not record its shallow commit")
	}
	alternates, err := os.ReadFile(filepath.Join(one, ".git/objects/info/alternates"))
	if err != nil {
		t.Fatal(err)
	}
	objects := strings.TrimSuffix(string(alternates), "\n")
	if !filepath.IsAbs(objects) || !strings.HasPrefix(objects, mirrors+"/") || filepath.Base(objects) != "objects" {
		t.Fatalf("alternates does not name the mirror's objects: %q", alternates)
	}
	mirror := filepath.Dir(objects)
	// Every object comes from the mirror; the private store holds none.
	counts := "\n" + gitOutput(t, one, "count-objects", "-v") + "\n"
	if !strings.Contains(counts, "\ncount: 0\n") || !strings.Contains(counts, "\nin-pack: 0\n") {
		t.Fatalf("checkout copied objects:\n%s", counts)
	}
	if got := workingFiles(t, one); !reflect.DeepEqual(pinned, got) {
		t.Fatalf("checkout files differ from the commit:\nwant %v\ngot  %v", pinned, got)
	}

	// Changes in one checkout, including new objects, stay out of the mirror
	// and out of other checkouts.
	two := filepath.Join(base, "two")
	if err := Checkout(t.Context(), mirrors, pin, two); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(one, "Main.lean"), "def x := 99\n")
	put(t, filepath.Join(one, "New.lean"), "def fresh := 3\n")
	runGit(t, one, "add", ".")
	added := gitOutput(t, one, "rev-parse", ":New.lean")
	if err := exec.Command("git", "-C", mirror, "cat-file", "-e", added).Run(); err == nil {
		t.Fatal("a checkout wrote an object into the shared mirror")
	}
	if got := workingFiles(t, two); !reflect.DeepEqual(pinned, got) {
		t.Fatal("editing one checkout changed another")
	}
	if got := gitOutput(t, two, "status", "--porcelain"); got != "" {
		t.Fatalf("second checkout is not clean: %s", got)
	}

	// The capture of a mirror checkout equals the capture of the clone that
	// the controller makes for the same pin.
	plain := filepath.Join(base, "plain")
	runGit(t, base, "init", "-q", plain)
	runGit(t, plain, "fetch", "-q", "--depth=1", "--no-tags", url, first)
	runGit(t, plain, "remote", "add", "origin", url)
	runGit(t, plain, "checkout", "-q", "--detach", "FETCH_HEAD")
	plainDigest, err := CaptureRecipe(t.Context(), plain, filepath.Join(base, "plain.tar"))
	if err != nil {
		t.Fatal(err)
	}
	mirrorDigest, err := CaptureRecipe(t.Context(), two, filepath.Join(base, "two.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if mirrorDigest != plainDigest {
		t.Fatalf("mirror checkout captures as %s, plain clone as %s", mirrorDigest, plainDigest)
	}

	// A later commit is fetched into the same mirror.
	put(t, filepath.Join(src, "Main.lean"), "def x := 2\n")
	runGit(t, src, "-c", "user.name=Recipe Test", "-c", "user.email=recipe@example.invalid", "commit", "-qam", "later")
	second := gitOutput(t, src, "rev-parse", "HEAD")
	later := filepath.Join(base, "later")
	if err := Checkout(t.Context(), mirrors, Repository{URL: url, Commit: second}, later); err != nil {
		t.Fatal(err)
	}
	if got := gitOutput(t, later, "rev-parse", "HEAD"); got != second {
		t.Fatalf("later HEAD is %s, want %s", got, second)
	}
	if data, err := os.ReadFile(filepath.Join(later, "Main.lean")); err != nil || string(data) != "def x := 2\n" {
		t.Fatalf("later checkout has old contents: %q %v", data, err)
	}

	// Mirrored commits need no origin. A missing commit fails without a
	// network fallback and leaves no destination.
	if err := os.Rename(src, src+"-offline"); err != nil {
		t.Fatal(err)
	}
	offline := filepath.Join(base, "offline")
	if err := Checkout(t.Context(), mirrors, pin, offline); err != nil {
		t.Fatal("mirrored commit needed the origin: ", err)
	}
	if got := workingFiles(t, offline); !reflect.DeepEqual(pinned, got) {
		t.Fatal("offline checkout files differ from the commit")
	}
	missing := filepath.Join(base, "missing")
	if err := Checkout(t.Context(), mirrors, Repository{URL: url, Commit: strings.Repeat("1", 40)}, missing); err == nil {
		t.Fatal("checked out a commit that neither mirror nor origin has")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("failed checkout left its destination")
	}
}

func TestCheckoutRejectsInvalidInputsWithoutRemovingExistingFiles(t *testing.T) {
	base, src, _ := fixture(t)
	committedRepository(t, src)
	mirrors := filepath.Join(base, "mirrors")
	pin := Repository{URL: "file://" + filepath.ToSlash(src), Commit: gitOutput(t, src, "rev-parse", "HEAD")}
	existing := filepath.Join(base, "existing")
	put(t, filepath.Join(existing, "keep.txt"), "keep\n")
	short := pin
	short.Commit = pin.Commit[:12]
	credentials := pin
	credentials.URL = "https://user:secret@example.invalid/repository.git"
	for name, c := range map[string]struct {
		mirrors, destination string
		r                    Repository
	}{
		"existing destination":   {mirrors, existing, pin},
		"abbreviated commit":     {mirrors, filepath.Join(base, "short"), short},
		"URL credentials":        {mirrors, filepath.Join(base, "credentials"), credentials},
		"relative mirrors":       {"mirrors", filepath.Join(base, "relative"), pin},
		"unclean destination":    {mirrors, base + "/x/../unclean", pin},
		"destination in mirrors": {mirrors, filepath.Join(mirrors, "nested"), pin},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Checkout(t.Context(), c.mirrors, c.r, c.destination); err == nil {
				t.Fatal("accepted invalid checkout input")
			}
		})
	}
	if data, err := os.ReadFile(filepath.Join(existing, "keep.txt")); err != nil || string(data) != "keep\n" {
		t.Fatal("a rejected checkout changed an existing directory")
	}
	for _, name := range []string{"short", "credentials", "relative", "unclean", "mirrors/nested"} {
		if _, err := os.Stat(filepath.Join(base, name)); !os.IsNotExist(err) {
			t.Fatalf("a rejected checkout created %s", name)
		}
	}
}
