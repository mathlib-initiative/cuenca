// Command cuenca-client submits exact repository builds to a Cuenca service,
// waits for them, and collects results and native cache exports. It also logs
// a person in with GitHub through the service's device-flow broker.
//
// It uses only the Go standard library. Run "cuenca-client help" for the
// commands and the exit codes.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/client"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := client.Main(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
