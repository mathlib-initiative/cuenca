// Package client is cuenca-client, the standalone user client of a Cuenca
// service: exact repository builds, terminal results, native cache exports and
// brokered GitHub login.
//
// It is the only supported user client. It prints fixed client texts and the
// controller's error texts; see Failure. The exit code tells the caller what
// to do next (exit.go). Stock Lake commands read the published native caches.
package client

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/buildinfo"
)

// env holds the process boundaries, so that tests can replace them.
type env struct {
	stdout, stderr io.Writer
	// terminal: stdout is a terminal (logOutput).
	terminal  bool
	getenv    func(string) string
	configDir func() (string, error)
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
	// random returns a number in [0, 1) for the retry backoff.
	random  func() float64
	proxy   func(*http.Request) (*url.URL, error)
	rootCAs *x509.CertPool
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Main runs one command and returns the exit code (exit.go).
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	e := &env{stdout: stdout, stderr: stderr, terminal: isTerminal(stdout), getenv: os.Getenv, configDir: os.UserConfigDir}
	e.now, e.sleep, e.random, e.proxy = time.Now, sleepContext, rand.Float64, http.ProxyFromEnvironment
	return run(ctx, args, e)
}

type usageError string

func (u usageError) Error() string { return string(u) }

func run(ctx context.Context, args []string, e *env) int {
	o, err := parse(args, e.getenv)
	switch {
	case err != nil:
		return usage(e, args, err)
	case o.help:
		if err := writeHelp(e.stdout, o.topic); err != nil {
			return usage(e, args, err)
		}
		return exitOK
	case o.version:
		fmt.Fprintln(e.stdout, "cuenca-client "+buildinfo.Revision())
		return exitOK
	}
	o.args = args
	c, code, err := execute(ctx, o, e)
	var u usageError
	switch {
	case err == nil:
		return code
	case errors.As(err, &u):
		return usage(e, args, err)
	case ctx.Err() != nil:
		if o.buildID() != "" {
			fmt.Fprintf(e.stderr, "cuenca-client: interrupted; build %s continues\n", o.buildID())
			fmt.Fprintf(e.stderr, "cuenca-client: next: %s\n", command(c.origin, "follow", o.buildID()))
		} else {
			fmt.Fprintln(e.stderr, "cuenca-client: interrupted")
		}
		return exitInterrupted
	}
	fmt.Fprintln(e.stderr, "cuenca-client: "+message(err))
	if next := nextStep(err, o.project); next != "" {
		for line := range strings.SplitSeq(next, "\n") {
			fmt.Fprintln(e.stderr, "cuenca-client: next: "+line)
		}
	}
	return exitCode(err)
}

// usage prints a usage error and the help command to run. It returns 2.
func usage(e *env, args []string, err error) int {
	fmt.Fprintf(e.stderr, "cuenca-client: error: %s\n", err)
	if name := commandOf(args); name != "" {
		fmt.Fprintf(e.stderr, "Run \"cuenca-client %s --help\".\n", name)
	} else {
		fmt.Fprintln(e.stderr, `Run "cuenca-client help".`)
	}
	return exitUsage
}

// commandOf is the first argument that names a command, or "".
func commandOf(args []string) string {
	for _, arg := range args {
		if arg != "help" && topicOf(arg) != nil {
			return arg
		}
	}
	return ""
}

type options struct {
	url, tokenFile, audience string
	tokenSet, oidc, version  bool
	cacheOrigins             []string
	retrySeconds             int
	// retrySet is true when the command line names --retry-seconds.
	retrySet bool
	// args is the command line, for a next step that repeats it.
	args []string

	// help asks for the help of topic ("" is the top help).
	help  bool
	topic string

	op          string
	positionals []string
	requestID   string
	// project is the project of the command, for the next step of an error.
	project    string
	targets    []string
	warnings   bool
	clean      bool
	timeout    int
	quiet      bool
	errors     bool
	tail       int
	resultFile string
	output     string
	cache      bool
	repo       string
	base       string
	remote     string
	follow     bool
	session    string
}

// buildID is the request ID of a command that acts on one build, or "".
func (o *options) buildID() string {
	switch o.op {
	case "submit", "submit-patch", "follow", "wait", "collect", "log":
		return o.requestID
	}
	return ""
}

// sessionID is the build session of the command, or "".
func (o *options) sessionID() string {
	if o.op == "session" {
		return o.requestID
	}
	return o.session
}

type stringList []string

func (l *stringList) String() string {
	return strings.Join(*l, ",")
}

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// globals adds the global options to a flag set. They are valid before and
// after the command.
func globals(f *flag.FlagSet, o *options) {
	// The defaults are the present values: the second flag set keeps the
	// values that the first one read.
	f.StringVar(&o.url, "url", o.url, "")
	f.StringVar(&o.tokenFile, "token-file", o.tokenFile, "")
	f.BoolVar(&o.oidc, "github-oidc", o.oidc, "")
	f.StringVar(&o.audience, "audience", o.audience, "")
	f.Var((*stringList)(&o.cacheOrigins), "cache-origin", "")
	f.IntVar(&o.retrySeconds, "retry-seconds", o.retrySeconds, "")
	f.BoolVar(&o.version, "version", o.version, "")
}

func flagError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	return usageError(err.Error())
}

// parse reads the command line. Global options are valid before and after
// the command, and command options anywhere after it: "submit rh COMMIT
// --request-id X" is valid.
func parse(args []string, getenv func(string) string) (*options, error) {
	o := &options{url: getenv("CUENCA_URL"), retrySeconds: 120, targets: []string{}}
	g := flag.NewFlagSet("cuenca-client", flag.ContinueOnError)
	g.SetOutput(io.Discard)
	globals(g, o)
	if err := g.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			o.help = true
			return o, nil
		}
		return nil, flagError(err)
	}
	if o.version {
		return o, nil
	}
	if g.NArg() == 0 {
		return nil, usageError("a command is required")
	}
	o.op = g.Arg(0)
	f := flag.NewFlagSet(o.op, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	globals(f, o)
	follow := func() {
		f.BoolVar(&o.follow, "follow", false, "")
		f.IntVar(&o.timeout, "timeout", 0, "")
		f.StringVar(&o.resultFile, "result-file", "", "")
		f.BoolVar(&o.errors, "errors", false, "")
		f.BoolVar(&o.quiet, "quiet", false, "")
	}
	build := func() {
		f.StringVar(&o.requestID, "request-id", "", "")
		f.Var((*stringList)(&o.targets), "target", "")
		f.BoolVar(&o.warnings, "warnings-as-errors", false, "")
		f.BoolVar(&o.clean, "clean-project", false, "")
		follow()
	}
	// names describes the positionals of each form, for the usage error.
	names := map[string]string{"submit": "PROJECT and COMMIT", "submit-patch": "PROJECT", "help": "at most one COMMAND"}
	switch o.op {
	case "submit":
		build()
	case "submit-patch":
		build()
		f.StringVar(&o.repo, "repo", ".", "")
		f.StringVar(&o.base, "base", "", "")
		f.StringVar(&o.remote, "remote", "origin", "")
		f.StringVar(&o.session, "session", "", "")
	case "follow", "wait":
		f.IntVar(&o.timeout, "timeout", 0, "")
		f.BoolVar(&o.quiet, "quiet", false, "")
		f.StringVar(&o.resultFile, "result-file", "", "")
		if o.op == "follow" {
			f.BoolVar(&o.errors, "errors", false, "")
		}
	case "log":
		f.IntVar(&o.tail, "tail", 0, "")
		f.BoolVar(&o.errors, "errors", false, "")
	case "collect":
		f.StringVar(&o.output, "output", "", "")
		f.BoolVar(&o.cache, "cache", false, "")
	case "status", "result", "cancel", "auth", "session", "help":
	default:
		return nil, usageError(fmt.Sprintf("unknown command %q", o.op))
	}
	positionals, err := interleaved(f, g.Args()[1:])
	if errors.Is(err, flag.ErrHelp) {
		o.help, o.topic = true, o.op
		return o, nil
	}
	if err != nil {
		return nil, err
	}
	visit := func(fl *flag.Flag) {
		o.tokenSet = o.tokenSet || fl.Name == "token-file"
		o.retrySet = o.retrySet || fl.Name == "retry-seconds"
	}
	f.Visit(visit)
	g.Visit(visit)
	o.positionals = positionals
	if o.version {
		return o, nil
	}
	want := 1
	switch o.op {
	case "submit":
		want = 2
	case "help":
		if len(positionals) > 1 {
			return nil, usageError("help takes at most one COMMAND")
		}
		o.help = true
		if len(positionals) == 1 {
			o.topic = positionals[0]
		}
		return o, nil
	case "auth":
		if len(positionals) != 1 || (positionals[0] != "login" && positionals[0] != "status" && positionals[0] != "logout") {
			return nil, usageError("auth needs login, status or logout")
		}
		return o, nil
	case "session":
		if len(positionals) == 0 {
			return nil, usageError("session needs open, status, list or close")
		}
		action := positionals[0]
		switch action {
		case "open":
			names["session"], want = "PROJECT and ID", 3
		case "status", "close":
			names["session"], want = "ID", 2
		case "list":
			names["session"], want = "no argument", 1
		default:
			return nil, usageError("session needs open, status, list or close")
		}
		if len(positionals) != want {
			if action == "list" {
				return nil, usageError("session list takes no argument")
			}
			return nil, usageError("session " + action + " needs " + names["session"])
		}
	}
	if o.op != "session" && len(positionals) != want {
		name := names[o.op]
		if name == "" {
			name = "ID"
		}
		if len(positionals) > want {
			return nil, usageError(fmt.Sprintf("%s takes only %s", o.op, name))
		}
		return nil, usageError(o.op + " needs " + name)
	}
	switch {
	case o.op == "collect" && o.output == "":
		return nil, usageError("collect needs --output")
	case o.session != "" && !namePattern.MatchString(o.session):
		return nil, usageError("invalid session ID")
	case o.tail != 0 && o.errors:
		return nil, usageError("--tail and --errors cannot be used together")
	case o.op == "log" && (o.tail < 0 || o.tail > 10000):
		return nil, usageError("--tail must be from 1 to 10000")
	case o.timeout < 0:
		return nil, usageError("--timeout must be 0 or positive")
	case o.retrySeconds < 0 || o.retrySeconds > 86400:
		return nil, usageError("--retry-seconds must be from 0 to 86400")
	}
	switch o.op {
	case "submit", "submit-patch":
		o.project = positionals[0]
	case "session":
		if positionals[0] == "open" {
			o.project = positionals[1]
		}
		if positionals[0] != "list" {
			// The session ID has the form of a request ID.
			o.requestID = positionals[len(positionals)-1]
		}
	default:
		o.requestID = positionals[0]
	}
	return o, nil
}

// interleaved parses flags and positionals in any order. Go's flag package
// stops at the first positional, so parsing resumes after each one.
func interleaved(f *flag.FlagSet, args []string) ([]string, error) {
	var positionals []string
	for {
		if err := f.Parse(args); err != nil {
			return nil, flagError(err)
		}
		rest := f.Args()
		if used := len(args) - len(rest); used > 0 && args[used-1] == "--" {
			positionals = append(positionals, rest...)
			break
		}
		if len(rest) == 0 {
			break
		}
		positionals, args = append(positionals, rest[0]), rest[1:]
	}
	for _, p := range positionals {
		if strings.HasPrefix(p, "-") {
			return nil, usageError("an argument must not start with '-'")
		}
	}
	return positionals, nil
}

// cli is one command run against one origin.
type cli struct {
	env          *env
	origin       Origin
	cacheOrigins cacheOrigins
	apiClient    *http.Client
	objects      *http.Client
	budget       time.Duration
	// pollBudget is the retry budget of one status poll of wait and follow.
	pollBudget time.Duration
	// status is the newest status reply that the command read, for
	// --result-file.
	status []byte
}

// api is the API of the origin with cred. login marks the stored GitHub
// login.
func (c *cli) api(cred credential, login bool) *api {
	return &api{origin: c.origin, cred: cred, login: login, client: c.apiClient, env: c.env, budget: c.budget,
		notice: func(line string) { fmt.Fprintln(c.env.stderr, "cuenca-client: "+line) }}
}

func execute(ctx context.Context, o *options, e *env) (*cli, int, error) {
	c := &cli{env: e, budget: time.Duration(o.retrySeconds) * time.Second, pollBudget: pollBudget}
	if o.retrySet {
		c.pollBudget = c.budget
	}
	if o.resultFile != "" {
		// An old file must not look like the result of this command, also
		// when the command stops before its first request.
		if err := prepareResultFile(o.resultFile); err != nil {
			return c, exitCode(err), err
		}
	}
	if o.op == "collect" && o.cache && len(o.cacheOrigins) == 0 {
		return c, exitUsage, usageError("private cache downloads need --cache-origin")
	}
	origins, err := parseCacheOrigins(o.cacheOrigins)
	if err != nil {
		return c, exitUsage, usageError(message(err))
	}
	if o.url == "" {
		return c, exitUsage, usageError("set CUENCA_URL or pass --url with your cluster's API origin")
	}
	origin, ok := parseOrigin(o.url)
	if !ok {
		return c, exitUsage, usageError("--url must be a service origin")
	}
	if origin.Scheme == "http" && !origin.loopback() {
		return c, exitUsage, usageError("plain HTTP --url must name a loopback IP address")
	}
	c.origin, c.cacheOrigins, c.objects = origin, origins, e.httpClient(e.proxy, true)
	// A plain local tunnel must not send a bearer token to an environment proxy.
	if origin.Scheme == "https" {
		c.apiClient = e.httpClient(e.proxy, false)
	} else {
		c.apiClient = e.httpClient(nil, false)
	}
	if o.op == "auth" {
		if o.tokenSet || o.oidc || o.audience != "" {
			return c, exitUsage, usageError("auth commands take no --token-file, --github-oidc or --audience")
		}
		code, err := c.auth(ctx, o.positionals[0])
		return c, code, err
	}
	var cred credential
	switch {
	case o.tokenSet && o.oidc:
		return c, exitUsage, usageError("--github-oidc is not allowed with --token-file")
	case o.oidc:
		if origin.Scheme != "https" || o.audience == "" {
			return c, exitUsage, usageError("GitHub OIDC requires HTTPS and --audience")
		}
		if cred, err = newOIDC(o.audience, e); err != nil {
			return c, exitCode(err), err
		}
	case o.audience != "":
		return c, exitUsage, usageError("--audience requires --github-oidc")
	case o.tokenSet:
		cred = tokenFile(o.tokenFile)
	}
	if (o.op == "submit-patch" || o.op == "submit") && o.requestID == "" {
		o.requestID = newRequestID(o.op, e.now())
	}
	if o.requestID != "" && !namePattern.MatchString(o.requestID) {
		if o.op == "session" {
			return c, exitUsage, usageError("invalid session ID")
		}
		return c, exitUsage, usageError("invalid request ID")
	}
	login := cred == nil
	if login {
		l, err := e.activeLogin(origin)
		if err != nil {
			return c, exitCode(err), err
		}
		// The controller builds only a full commit for a GitHub login; a short
		// one would get a misleading 403.
		if o.op == "submit" && !commitPattern.MatchString(o.positionals[1]) {
			return c, exitUsage, usageError("a GitHub login builds only a full 40-character lowercase commit")
		}
		e.warnExpiry(origin, l)
		cred = staticToken(l.Token)
	}
	code, err := c.build(ctx, c.api(cred, login), o)
	if o.resultFile != "" && c.status != nil {
		// The exit code stays the code of the build.
		if c.writeResult(o.resultFile) != nil {
			fmt.Fprintln(e.stderr, "cuenca-client: warning: cannot write the result file "+o.resultFile)
		}
	}
	return c, code, err
}

// prepareResultFile removes an old result file at path. The directory of
// path must exist and take new files, so that the last write can work. A
// directory at path is a usage error.
func prepareResultFile(path string) error {
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		return usageError("--result-file names a directory")
	}
	probe, err := os.CreateTemp(filepath.Dir(path), ".result-")
	if err != nil {
		return usageError("the directory of --result-file must exist and be writable")
	}
	probe.Close()
	os.Remove(probe.Name())
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail("cannot remove the old result file")
	}
	return nil
}

func (c *cli) build(ctx context.Context, a *api, o *options) (int, error) {
	path := buildsPath + "/" + o.requestID
	var raw []byte
	var err error
	switch o.op {
	case "submit":
		value := map[string]any{"request_id": o.requestID, "project": o.positionals[0],
			"commit": o.positionals[1], "targets": o.targets}
		// Omission keeps the original request shape for idempotent retries.
		if o.warnings {
			value["warnings_as_errors"] = true
		}
		if o.clean {
			value["clean_project"] = true
		}
		fmt.Fprintln(c.env.stderr, "request_id="+o.requestID)
		return c.submitted(ctx, a, o, func() ([]byte, error) { return a.call(ctx, "POST", buildsPath, value) })
	case "submit-patch":
		return c.buildPatch(ctx, a, o)
	case "session":
		return c.sessionCommand(ctx, a, o)
	case "follow":
		return c.follow(ctx, a, o)
	case "wait":
		return c.wait(ctx, a, o)
	case "status":
		raw, err = a.call(ctx, "GET", path, nil)
	case "result":
		return c.result(ctx, a, o.requestID)
	case "cancel":
		raw, err = a.call(ctx, "POST", path+"/cancel", nil)
	case "log":
		return c.log(ctx, a, o)
	case "collect":
		receipt, code, err := c.collect(ctx, a, o.requestID, o.output, o.cache)
		if err != nil {
			return exitCode(err), err
		}
		return code, printJSON(c.env.stdout, receipt)
	}
	if err != nil {
		return exitCode(err), err
	}
	return exitOK, printRaw(c.env.stdout, raw)
}

// submitted sends a submit and, with --follow, follows the build. Without
// --follow it prints the reply.
func (c *cli) submitted(ctx context.Context, a *api, o *options, send func() ([]byte, error)) (int, error) {
	raw, err := send()
	if exitCode(err) == exitUnavailable {
		// The service may not have the build. A new send with the same
		// request ID is safe: the service answers a known ID with its build.
		err = note(err, "", repeatWith(o.args, o.requestID))
	}
	if err != nil {
		return exitCode(err), err
	}
	if _, err := statusResult(raw, o.requestID); err == nil {
		c.status = raw
	}
	if !o.follow {
		return exitOK, printRaw(c.env.stdout, raw)
	}
	return c.follow(ctx, a, o)
}

// repeatWith is the command line args with --request-id id, for a next step
// that sends the same submit again.
func repeatWith(args []string, id string) string {
	parts := []string{"cuenca-client"}
	named := false
	for _, arg := range args {
		named = named || arg == "--request-id" || arg == "-request-id" ||
			strings.HasPrefix(arg, "--request-id=") || strings.HasPrefix(arg, "-request-id=")
		parts = append(parts, shellWord(arg))
	}
	if !named {
		parts = append(parts, "--request-id", id)
	}
	return strings.Join(parts, " ")
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellWord quotes s for a POSIX shell when it is not a plain word.
func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
