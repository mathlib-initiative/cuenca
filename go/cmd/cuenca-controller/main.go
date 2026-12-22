// Command cuenca-controller accepts build requests, places each on a build
// machine, follows its attempt, and keeps its result
// (go/docs/CONTROLLER.md, "Request controller").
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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/identity"
	"github.com/mathlib-initiative/cuenca/go/internal/policy"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cuenca-controller:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "policy" {
		return policyCommand(os.Args[2:])
	}
	configFile := flag.String("config", "", "configuration file: limits, environments, machines, credentials and the policy file")
	state := flag.String("state", "", "the controller's store; one process owns it")
	listen := flag.String("listen", "127.0.0.1:8095", "HTTPS listen address of the private API (mutual TLS): cache publisher, observer and admin")
	publicListen := flag.String("public-listen", "", "listen address of the public API (/v1/repo-builds, /v1/sessions, /v1/auth); empty serves none")
	check := flag.Bool("check", false, "read the configuration, the identity, the trust file and the token files it names, report a fault, and end")
	flag.Parse()
	retire := ""
	if flag.NArg() == 2 && flag.Arg(0) == "retire-machine" {
		retire = flag.Arg(1)
	} else if flag.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flag.Args(), " "))
	}
	if *configFile == "" || (*state == "" && !*check) {
		return fmt.Errorf("--config and --state are required")
	}
	file, err := controller.ReadFile(*configFile)
	if err != nil {
		return err
	}
	loaded, err := file.Load()
	if err != nil {
		return err
	}
	config, machines := loaded.Config, loaded.Machines
	receiver, err := servicetls.NewReceiver(loaded.Identity, file.Trust)
	if err != nil {
		return fmt.Errorf("trust file: %w", err)
	}
	if *check {
		if file.CacheService != nil {
			if _, err := controller.NewHTTPCacheExports(loaded.Identity, *file.CacheService); err != nil {
				return fmt.Errorf("cache service: %w", err)
			}
		}
		fmt.Printf("configuration: %d projects, %d machines, %d public principals\n", len(config.Projects), len(machines), len(loaded.Credentials.Tokens))
		return nil
	}
	store, err := controller.OpenStore(*state)
	if err != nil {
		return err
	}
	defer store.Close()
	if retire != "" {
		return retireMachine(store, machines, retire)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	c, err := controller.New(store, config, machines, log)
	if err != nil {
		return err
	}
	if err := c.SetDrain(file.Drained()); err != nil {
		return err
	}
	if file.CacheService != nil {
		exports, err := controller.NewHTTPCacheExports(loaded.Identity, *file.CacheService)
		if err != nil {
			return fmt.Errorf("cache service: %w", err)
		}
		c.SetCacheExports(exports)
	}
	var login *identity.GitHubLogin
	if loaded.Policy.Access.GitHubLogin != nil {
		// The sessions live in the controller's private state; a clean
		// redeployment logs people out.
		dir := filepath.Join(*state, "auth")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if login, err = identity.NewGitHubLogin(loaded.Policy, loaded.ClientSecret, filepath.Join(dir, "github-sessions.json")); err != nil {
			return err
		}
	}
	var oidc *identity.GitHubOIDC
	if loaded.Policy.Access.GitHubOIDC != nil {
		oidc = identity.NewGitHubOIDC(loaded.Policy)
	}
	auth, err := identity.NewAuthenticator(loaded.Policy, loaded.Credentials, login, oidc)
	if err != nil {
		return err
	}
	// The current policy decides before each preparation and placement.
	c.SetAccess(auth.StillAllowed)
	api := controller.API{Controller: c, Store: store, Publisher: loaded.Publisher, Observer: loaded.Observer, Role: receiver.RequestRole}
	handler, err := api.Handler()
	if err != nil {
		return err
	}
	// The zero Protocols is HTTP/1.1 only.
	server := &http.Server{Addr: *listen, Handler: handler, TLSConfig: receiver.TLSConfig(), Protocols: new(http.Protocols), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: time.Minute, WriteTimeout: 10 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	served := make(chan error, 2)
	// The TLS configuration holds the identity; no file names are needed.
	go func() { served <- server.ListenAndServeTLS("", "") }()
	var public *http.Server
	if *publicListen != "" {
		publicAPI := controller.PublicAPI{Controller: c, Auth: auth}
		publicHandler, err := publicAPI.Handler()
		if err != nil {
			return err
		}
		// Its own server and mux: no route of the private API is reachable.
		public = &http.Server{Addr: *publicListen, Handler: publicHandler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: controller.PublicTimeout,
			WriteTimeout: 4 * controller.PublicTimeout, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
		go func() { served <- public.ListenAndServe() }()
	}
	steps := make(chan struct{})
	go func() {
		defer close(steps)
		c.Run(ctx)
	}()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
serve:
	for {
		select {
		case <-reload:
			next, e := controller.ReadFile(*configFile)
			var change controller.FleetChange
			if e == nil {
				change, e = file.Reload(next)
			}
			if e == nil {
				e = c.ApplyFleet(change)
			}
			// The operator's tools read the result from the private status.
			c.RecordReload(e)
			if e != nil {
				log.Error("fleet reload rejected", "error", e)
			} else {
				file = next
				log.Info("fleet reloaded", "added", len(change.Added), "draining", len(change.Draining), "removed", len(change.Removed))
			}
		case err = <-served:
			cancel()
			_ = server.Close()
			if public != nil {
				_ = public.Close()
			}
			break serve
		case <-ctx.Done():
			shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if e := server.Shutdown(shutdown); e != nil {
				_ = server.Close()
			}
			if public != nil {
				if e := public.Shutdown(shutdown); e != nil {
					_ = public.Close()
				}
			}
			err = <-served
			break serve
		}
	}
	// An attempt keeps running on its machine. The store has every decision,
	// and the next start goes on from it.
	<-steps
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// retireMachine runs the offline retire-machine operation: the controller
// must be stopped (the store's lock proves it) and the machine must be out of
// the configuration (go/docs/CONTROLLER.md, "Retired machines").
func retireMachine(store *controller.Store, machines []controller.Machine, name string) error {
	var configured []string
	for _, m := range machines {
		configured = append(configured, m.Name())
	}
	done, err := controller.RetireMachine(store, configured, name, time.Now())
	for _, p := range done.Released {
		fmt.Printf("dropped pending release: attempt %s on %s\n", p.Attempt, p.Machine)
	}
	for _, a := range done.Resolved {
		fmt.Printf("resolved head recovery hold: attempt %s\n", a)
	}
	for _, r := range done.Unpublished {
		fmt.Printf("left unpublished cache work of request %s: its head is %s; restore publication or resolve it separately\n", r, name)
	}
	return err
}

// policyCommand runs `cuenca-controller policy views --policy FILE --out DIR`:
// it validates the typed project policy and writes every restricted view
// (policy.WriteViews) for the deployment to install.
func policyCommand(args []string) error {
	f := flag.NewFlagSet("policy views", flag.ContinueOnError)
	file := f.String("policy", "", "typed project policy")
	out := f.String("out", "", "existing directory for the views")
	if len(args) == 0 || args[0] != "views" {
		return fmt.Errorf("usage: cuenca-controller policy views --policy FILE --out DIR")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if *file == "" || *out == "" || f.NArg() != 0 {
		return fmt.Errorf("policy views requires --policy and --out")
	}
	p, err := policy.Load(*file)
	if err != nil {
		return err
	}
	return p.WriteViews(*out)
}
