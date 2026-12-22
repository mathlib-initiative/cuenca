// Command cuenca-cache is the cache service (go/docs/NATIVE_CACHE.md): it
// publishes accepted native Lake artifacts and maps, advances the installed
// profiles' accepted map, serves the private read gateway and, on a loopback
// listener with mutual TLS, client cache exports, and releases outbox copies
// after publication.
//
//	cuenca-cache serve --config FILE
//	cuenca-cache once --config FILE
//	cuenca-cache check --config FILE
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheservice"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

const exportListen = "127.0.0.1:8101" // deploy/host/control_install.py EXPORT_LISTEN

var errExportListen = errors.New("this release requires export_listen " + exportListen)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "cuenca-cache:", err)
		// control_install.py can reconcile an otherwise valid configuration.
		if errors.Is(err, errExportListen) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cuenca-cache serve|once|check --config FILE")
	}
	command := args[0]
	f := flag.NewFlagSet(command, flag.ContinueOnError)
	configFile := f.String("config", "", "cache service configuration (cache.json)")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if *configFile == "" || f.NArg() != 0 {
		return fmt.Errorf("--config is required and no other argument is accepted")
	}
	config, err := cacheservice.LoadConfig(*configFile)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	switch command {
	case "check", "once", "serve":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	identity, err := config.Identity.Load(servicetls.ServiceCache)
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	// Only the export listener of serve needs the trust file.
	var receiver *servicetls.Receiver
	if command != "once" {
		if receiver, err = servicetls.NewReceiver(identity, config.ExportTrust); err != nil {
			return fmt.Errorf("export trust: %w", err)
		}
	}
	if command == "check" {
		// Reads every credential, the identity and the trust file, and
		// opens nothing else.
		for _, store := range config.Stores {
			if _, err := cacheservice.ReadCredentials(store.CredentialsFile); err != nil {
				return err
			}
		}
		// The clients warn about a certificate that is not valid.
		cacheservice.NewControllerClient(identity, config.Controller)
		cacheservice.NewHostClient(identity, config.Hosts)
		// Older deployment clients also check the staged file before replacing cache.json.
		if config.ExportListen != exportListen {
			return errExportListen
		}
		fmt.Printf("configuration: %d projects, %d hosts\n", len(config.Projects), len(config.Hosts))
		return nil
	}
	unlock, err := cacheservice.LockState(config.State)
	if err != nil {
		return err
	}
	defer unlock()
	service, err := cacheservice.Open(config, identity, log)
	if err != nil {
		return err
	}
	defer service.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if command == "once" {
		service.Once(ctx)
		return nil
	}
	handler, err := service.Handler()
	if err != nil {
		return err
	}
	server, export := service.Server(handler), service.ExportServer(receiver)
	served := make(chan error, 2)
	go func() { served <- server.ListenAndServe() }()
	// The TLS configuration holds the identity; no file names are needed.
	go func() { served <- export.ListenAndServeTLS("", "") }()
	loop := make(chan struct{})
	go func() {
		defer close(loop)
		service.Serve(ctx)
	}()
	select {
	case err = <-served:
		cancel()
		_ = server.Close()
		_ = export.Close()
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		for _, s := range []*http.Server{server, export} {
			if e := s.Shutdown(shutdown); e != nil {
				_ = s.Close()
			}
		}
		err = <-served
	}
	<-loop
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
