// Command cuenca-workspace runs one operation of the local workspace manager:
// prepare, inspect or release a workspace.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/buildcontext"
	"github.com/mathlib-initiative/cuenca/go/internal/prep"
	"github.com/mathlib-initiative/cuenca/go/internal/workspace"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cuenca-workspace:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cuenca-workspace prepare|inspect|release --state DIR [--request FILE | --handle ID]")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	root := f.String("state", "", "workspace manager state directory on this host")
	requestFile := f.String("request", "", "preparation request JSON, or - for stdin")
	handle := f.String("handle", "", "workspace handle returned by prepare")
	format := f.String("source-format", prep.RecipeFormat, "source format; only git-recipe-v2 is supported")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	mirrors, err := filepath.Abs(filepath.Join(*root, "git-mirrors"))
	if err != nil {
		return err
	}
	materialize, err := workspace.SelectMaterializer(*format, mirrors, false)
	if err != nil {
		return err
	}
	p, err := workspace.NewLocal(*root, materialize)
	if err != nil {
		return err
	}
	var record workspace.Record
	switch args[0] {
	case "prepare":
		if *requestFile == "" || *handle != "" {
			return fmt.Errorf("prepare requires --request")
		}
		input := os.Stdin
		if *requestFile != "-" {
			input, err = os.Open(*requestFile)
			if err != nil {
				return err
			}
			defer input.Close()
		}
		var spec workspace.Spec
		if err := buildcontext.Decode(io.LimitReader(input, 128<<10), &spec); err != nil {
			return err
		}
		record, err = p.Prepare(ctx, spec)
	case "inspect", "release":
		if *handle == "" || *requestFile != "" {
			return fmt.Errorf("inspect/release requires --handle")
		}
		if args[0] == "inspect" {
			record, err = p.Inspect(ctx, *handle)
		} else {
			record, err = p.Release(ctx, *handle)
		}
	default:
		return fmt.Errorf("unknown operation %q", args[0])
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(record)
}
