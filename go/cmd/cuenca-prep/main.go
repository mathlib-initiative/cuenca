// Command cuenca-prep captures sources as a repository recipe, makes private
// checkouts from shared Git mirrors, captures pinned commits in the
// preparation sandbox and runs Lake on a prepared head workspace.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// The exit statuses of `cuenca-prep pinned`. They are the whole contract
// with the preparation launcher: it never reads the diagnostic text.
const (
	// exitInfrastructure: the capture did not finish (usage, fetch, Git,
	// disk, cancellation); another try can pass.
	exitInfrastructure = 1
	// exitSourceRefused: the commit is not a pinned source (prep.ErrUnpinned);
	// another try fails too.
	exitSourceRefused = 2
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	err := run(ctx, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "cuenca-prep:", err)
	}
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	os.Exit(exitStatus(command, err))
}

// exitStatus maps the result of a command to the process status. pinned has
// the fixed contract above and never passes a Git status on. The other
// commands pass on the status of a failed child process (build: Lake's own
// status), else 1.
func exitStatus(command string, err error) int {
	switch {
	case err == nil:
		return 0
	case command == "pinned" && errors.Is(err, prep.ErrUnpinned):
		return exitSourceRefused
	case command == "pinned":
		return exitInfrastructure
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode()
	}
	return 1
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cuenca-prep capture|checkout|pinned|build [options]")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "capture":
		format := f.String("format", "", "git-recipe-v2 repository recipe")
		source := f.String("source", "", "resolved Lake project to capture")
		out := f.String("output", "", "new bundle file outside the source tree")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if *source == "" || *out == "" || f.NArg() != 0 {
			return fmt.Errorf("capture requires --source and --output")
		}
		if *format != prep.RecipeFormat {
			return fmt.Errorf("unsupported capture format")
		}
		digest, err := prep.CaptureRecipe(ctx, *source, *out)
		if err != nil {
			return err
		}
		fmt.Println(digest)
		return nil
	case "checkout":
		mirrors := f.String("mirrors", "", "shared Git mirror directory")
		url := f.String("url", "", "repository URL; becomes the checkout's origin")
		commit := f.String("commit", "", "full commit object ID")
		destination := f.String("destination", "", "new private checkout directory")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if *mirrors == "" || *url == "" || *commit == "" || *destination == "" || f.NArg() != 0 {
			return fmt.Errorf("checkout requires --mirrors, --url, --commit and --destination")
		}
		return prep.Checkout(ctx, *mirrors, prep.Repository{URL: *url, Commit: *commit}, *destination)
	case "pinned":
		// The preparation sandbox runs this command. It prints the verified
		// source identity as one JSON line; the host verifies the output again.
		var c prep.PinnedCapture
		f.StringVar(&c.Source.PackageDir, "package-dir", ".", "Lake package directory in the repository")
		f.StringVar(&c.Source.Repository, "repository", "", "configured public HTTPS repository URL")
		f.StringVar(&c.Source.Commit, "commit", "", "full commit object ID")
		f.StringVar(&c.Mirrors, "mirrors", "", "persistent Git mirror directory")
		f.StringVar(&c.Work, "work", "", "private scratch directory")
		f.StringVar(&c.Output, "output", "", "directory that receives "+prep.PinnedArchive+" and "+prep.PinnedEvidence)
		control := f.String("control", "", "read-only control directory of a host preparation; runs the preparation protocol (lock, cancel, log and done in --output)")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if c.Source.Repository == "" || c.Source.Commit == "" || c.Mirrors == "" || c.Work == "" || c.Output == "" || f.NArg() != 0 {
			return fmt.Errorf("pinned requires --repository, --commit, --mirrors, --work and --output")
		}
		// The recipe records checkout modes; Git's 0644 and 0755 need umask 022.
		syscall.Umask(0o022)
		if *control != "" {
			// The outcome is in --output/done; the host verifies the source.
			return preparation.Capture(ctx, preparation.Dirs{Control: *control, Output: c.Output, Mirrors: c.Mirrors, Work: c.Work}, c.Source)
		}
		c.Log = os.Stderr
		v, err := prep.CapturePinned(ctx, c)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(v)
	case "build":
		filename := f.String("workspace-file", "", "workspace.json of the prepared head workspace")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		return buildcontext.Build(ctx, *filename, f.Args(), os.Environ(), os.Stdout, os.Stderr)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
