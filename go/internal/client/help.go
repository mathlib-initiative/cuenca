package client

import (
	"fmt"
	"io"
	"strings"
)

// commandHelp is the help of one command.
type commandHelp struct {
	name     string
	synopsis []string
	summary  string
	text     string
	options  []string
	examples []string
}

// globalOptions are valid before and after the command.
var globalOptions = []string{
	"--url ORIGIN           the cluster API origin (required unless CUENCA_URL is set)",
	"                       HTTPS, or http://127.0.0.1:PORT for a local tunnel",
	"--token-file FILE      use the private caller token in FILE",
	"--github-oidc          use the identity of this GitHub Actions run (HTTPS only)",
	"--audience AUDIENCE    the OIDC audience of the service; required with --github-oidc",
	"--cache-origin ORIGIN  an allowed HTTPS origin for cache downloads; repeat for more",
	"--retry-seconds N      the time in which the client tries a call again (default: 120; for a",
	"                       status poll of wait and follow: 300); 0: no retry",
	"--version              print the client revision",
	"-h, --help             print the help",
}

var followOptions = []string{
	"--follow               print the build log as it grows, then end as \"wait\"",
	"--timeout SECONDS      with --follow: stop after SECONDS (default: 0, no limit); the build continues",
	"--errors               with --follow: print only the failed jobs and the failure list",
	"--quiet                with --follow: print no state lines on stderr",
	"--result-file FILE     write the result JSON to FILE at the end; removes an old FILE first",
}

var commands = []commandHelp{
	{
		name:     "submit",
		synopsis: []string{"submit PROJECT COMMIT [--request-id ID] [--target TARGET]... [--warnings-as-errors] [--clean-project] [--follow ...]"},
		summary:  "build a commit of the project repository",
		text: `Submits a build of a full commit. A commit build publishes the cache of the
project. The first stderr line is "request_id=ID". Without --request-id, the
client makes an ID (build-DATE-TIME-RANDOM). Send the same ID again to retry
an uncertain submit: the ID makes the submit idempotent. When the submit ends
with exit 5, the "next:" line is the same command with --request-id ID.`,
		options: append([]string{
			"--request-id ID        the request ID (default: a new ID)",
			"--target TARGET        a Lake target; repeat for more (default: the default targets)",
			"--warnings-as-errors   fail the build on a warning",
			"--clean-project        build the project's own modules again",
		}, followOptions...),
		examples: []string{
			"cuenca-client submit tauceti 0123456789abcdef0123456789abcdef01234567",
			"cuenca-client submit tauceti FULL_COMMIT --request-id tauceti-ci-42 --follow --result-file result.json",
		},
	},
	{
		name: "submit-patch",
		synopsis: []string{"submit-patch PROJECT [--request-id ID] [--repo DIR] [--base COMMIT | --remote NAME] [--session ID]",
			"             [--target TARGET]... [--warnings-as-errors] [--clean-project] [--follow ...]"},
		summary: "build the local changes of a checkout without a push",
		text: `Builds the committed, staged, unstaged and untracked files of the checkout
against a base commit that the remote holds. The base is the newest commit of
HEAD's first-parent history on a remote-tracking branch of --remote; fetch
first. The build publishes no cache. It needs a GitHub login, or a
--token-file whose principal has the patches permission (an agent).
A patch holds at most 2,000 files and 32 MiB of file bytes, and at most 8 MiB
compressed. It cannot change lake-manifest.json or a
dependency: push a commit with such a change and use it as the base.
A patch can select another supported toolchain in lean-toolchain.
With --session, the build runs in the build session ID: it starts from the
state of the session's previous build. A build of the session that has not
ended is cancelled first. A checkout without changes is valid with --session;
without --session, use "submit PROJECT COMMIT".`,
		options: append([]string{
			"--request-id ID        the request ID (default: patch-DATE-TIME-RANDOM)",
			"--repo DIR             a directory of the checkout (default: .)",
			"--base COMMIT          the base commit (default: found through --remote)",
			"--remote NAME          the remote of the base (default: origin)",
			"--session ID           build in the open build session ID",
			"--target TARGET        a Lake target; repeat for more (default: the default targets)",
			"--warnings-as-errors   fail the build on a warning",
			"--clean-project        build the project's own modules again",
		}, followOptions...),
		examples: []string{
			"git fetch origin && cuenca-client submit-patch tauceti --follow",
			"cuenca-client submit-patch tauceti --session my-fix --follow --errors --result-file result.json",
		},
	},
	{
		name: "session",
		synopsis: []string{"session open PROJECT ID", "session status ID", "session list",
			"session close ID"},
		summary: "open, show, list and close build sessions",
		text: `A build session keeps the head workspace between the builds of a repair loop,
so each build compiles only what changed. A user has one open session of a
project at a time. A session closes by itself 30 minutes after its last call
or build, and 8 hours after it opened. "session list" shows your sessions,
also closed ones, and does not count as a call. Each command prints the
session JSON on stdout and one line for a person on stderr. Sessions need a
GitHub login, or a token whose principal has the patches permission.`,
		examples: []string{
			"cuenca-client session open tauceti my-fix",
			"cuenca-client session close my-fix",
		},
	},
	{
		name:     "follow",
		synopsis: []string{"follow ID [--timeout SECONDS] [--errors] [--quiet] [--result-file FILE]"},
		summary:  "print the build log as it grows; end as wait",
		text: `Prints the build log on stdout as it grows, and state lines on stderr. It
ends when the build ends and its cache settles, with the exit code of the
build.`,
		options: []string{
			"--timeout SECONDS      stop after SECONDS (default: 0, no limit); the build continues",
			"--errors               print only the failed jobs and the failure list",
			"--quiet                print no state lines on stderr",
			"--result-file FILE     write the result JSON to FILE at the end; removes an old FILE first",
		},
		examples: []string{
			"cuenca-client follow patch-20261204-101500-a1b2c3",
			"cuenca-client follow ID --errors --result-file result.json",
		},
	},
	{
		name:     "wait",
		synopsis: []string{"wait ID [--timeout SECONDS] [--quiet] [--result-file FILE]"},
		summary:  "wait for the end of a build",
		text: `Waits until the build ends and its cache settles. It prints the status JSON
on stdout at the end, and state lines on stderr. The exit code is the code of
the build.`,
		options: []string{
			"--timeout SECONDS      stop after SECONDS (default: 0, no limit); the build continues",
			"--quiet                print no state lines on stderr",
			"--result-file FILE     write the result JSON to FILE at the end; removes an old FILE first",
		},
		examples: []string{
			"cuenca-client wait tauceti-ci-42",
			"cuenca-client wait tauceti-ci-42 --timeout 14400 --quiet --result-file result.json",
		},
	},
	{
		name:     "status",
		synopsis: []string{"status ID"},
		summary:  "print the full status of a build",
		text: `Prints the status reply of the service. Its "controller" field is the
controller's record; it can change without notice. Use "result" for the
stable view.`,
		examples: []string{"cuenca-client status tauceti-ci-42", "cuenca-client status tauceti-ci-42 --url http://127.0.0.1:8080"},
	},
	{
		name:     "result",
		synopsis: []string{"result ID"},
		summary:  "print the stable result of a build",
		text: `Prints the "result" object of the build with "exit_code": the exit code that
"wait" would give, or null while the build has not settled. This is the
stable contract for scripts.`,
		examples: []string{"cuenca-client result tauceti-ci-42", "cuenca-client result ID | jq .exit_code"},
	},
	{
		name:     "log",
		synopsis: []string{"log ID [--tail N | --errors]"},
		summary:  "print the build log",
		text: `Prints the build log of the newest attempt, or the diagnostic of the
preparation.`,
		options: []string{
			"--tail N               print only the last N lines (1 to 10000)",
			"--errors               print only the failed jobs and the failure list",
		},
		examples: []string{"cuenca-client log ID --errors", "cuenca-client log ID --tail 50"},
	},
	{
		name:     "cancel",
		synopsis: []string{"cancel ID"},
		summary:  "cancel a build",
		text:     `Asks the service to cancel the build and prints its status.`,
		examples: []string{"cuenca-client cancel tauceti-ci-42", "cuenca-client cancel patch-20261204-101500-a1b2c3"},
	},
	{
		name:     "collect",
		synopsis: []string{"collect ID --output NEW_DIRECTORY [--cache]"},
		summary:  "save the result, the log and the cache of an ended build",
		text: `Saves result.json, build.log and, with --cache, the native cache of an
ended build into a new directory. collection.json is written last. The exit
code is the code of the build. When collect fails, it removes the directory
that it made, so the same command can run again.`,
		options: []string{
			"--output DIR           a directory that does not exist yet",
			"--cache                also download the published cache; needs --cache-origin",
		},
		examples: []string{
			"cuenca-client collect tauceti-ci-42 --output tauceti-ci-42-result",
			"cuenca-client --cache-origin https://objects.example collect ID --output out --cache",
		},
	},
	{
		name:     "auth",
		synopsis: []string{"auth login", "auth status", "auth logout"},
		summary:  "log in with GitHub, show the login, log out",
		text: `"auth login" prints a GitHub device code and an address; enter the code
only for a login that you started. "auth status" prints the login, its
projects and expires_in_seconds; it exits with 4 without a valid login.
"auth logout" revokes the login. Each origin has its own login.`,
		examples: []string{"cuenca-client auth login", "cuenca-client auth status"},
	},
	{
		name:     "help",
		synopsis: []string{"help [COMMAND]"},
		summary:  "print the help of the client or of a command",
		examples: []string{"cuenca-client help", "cuenca-client help submit-patch"},
	},
}

const topHelp = `usage: cuenca-client [GLOBAL OPTIONS] COMMAND [ARGUMENTS] [OPTIONS]

Client of the Cuenca build service: exact Lean builds of a project
repository, their results, logs and native Lake caches.
Set CUENCA_URL to the cluster API origin or pass --url ORIGIN.

Workflows:
  Commit build:  cuenca-client submit tauceti FULL_COMMIT --follow
  Patch build:   git fetch origin && cuenca-client submit-patch tauceti --follow
  Session loop:  cuenca-client session open tauceti my-fix
                 cuenca-client submit-patch tauceti --session my-fix --follow --errors
                 (edit, then submit-patch again)
                 cuenca-client session close my-fix

Without --token-file or --github-oidc, the client uses the GitHub login that
"auth login" stored for the origin.
`

const exitHelp = `Exit codes:
  0    the command did its work; for wait, follow, --follow and collect: the build succeeded
  1    the build ended and the sources are wrong: read the errors, edit, submit again
  2    usage error; the client sent no request
  3    the build ended without an answer about the sources: read "retryable" in the result
  4    the credentials are missing, expired or refused: a person runs "auth login"
  5    the service did not answer after the retries: wait, then run the "next:" line, else the
       same command. Before the service accepted a submit: submit again with the same
       request ID. After it accepted the submit: run "follow ID"
  6    the client's timeout passed; the build continues: run "follow ID"
  7    the service or the client refused the request: read the message and its "next:" line
  130  interrupted; the build continues: run "follow ID" or "cancel ID"
`

// topicOf is the help of a command, or nil.
func topicOf(name string) *commandHelp {
	for i := range commands {
		if commands[i].name == name {
			return &commands[i]
		}
	}
	return nil
}

// writeHelp prints the top help, or the help of the command topic.
func writeHelp(w io.Writer, topic string) error {
	var b strings.Builder
	if topic == "" {
		b.WriteString(topHelp + "\nCommands:\n")
		for _, h := range commands {
			fmt.Fprintf(&b, "  %-14s %s\n", h.name, h.summary)
		}
		b.WriteString("\nGlobal options:\n")
		for _, line := range globalOptions {
			b.WriteString("  " + line + "\n")
		}
		b.WriteString("\n" + exitHelp + "\nRun \"cuenca-client help COMMAND\" for the options and examples of a command.\n")
	} else {
		h := topicOf(topic)
		if h == nil {
			return usageError(fmt.Sprintf("unknown command %q", topic))
		}
		b.WriteString("usage:\n")
		for _, line := range h.synopsis {
			b.WriteString("  cuenca-client " + line + "\n")
		}
		if h.text != "" {
			b.WriteString("\n" + h.text + "\n")
		}
		if len(h.options) > 0 {
			b.WriteString("\nOptions:\n")
			for _, line := range h.options {
				b.WriteString("  " + line + "\n")
			}
		}
		b.WriteString("\nExamples:\n")
		for _, line := range h.examples {
			b.WriteString("  " + line + "\n")
		}
		b.WriteString("\nGlobal options are valid before and after the command; run \"cuenca-client help\".\n")
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fail("cannot write output")
	}
	return nil
}
