# Client reference

`cuenca-client` submits builds to a Cuenca cluster, follows them, and reads
their results, logs and native Lake caches. `cuenca-client help` and
`cuenca-client help COMMAND` show the same commands and options as this
document. The examples here and in the help use the project `tauceti`; replace
it with a project of your cluster.

```text
cuenca-client [GLOBAL OPTIONS] COMMAND [ARGUMENTS] [OPTIONS]
```

Global options are valid before and after the command. Command options are
valid anywhere after the command, so `submit tauceti COMMIT --request-id X` is
valid. An argument must not start with `-`.

## Commands

- `submit PROJECT COMMIT`: build a full commit of the project repository. Outside
  a session, this can publish successful modules even when another module
  fails. Patch and session builds never publish. The commit can be any commit
  that GitHub serves for the repository, not only one of its branches. That
  includes commits of pull requests from forks. Read a commit that you did not
  write before you submit it: its cache entries go to the users of the project.
- `submit-patch PROJECT`: build the local changes of a checkout without a push.
  See [local changes](local-changes.md).
- `session open PROJECT ID`, `session status ID`, `session list`,
  `session close ID`: manage build sessions. See
  [build sessions](local-changes.md#build-sessions).
- `follow ID`: print the build log as it grows, then exit with the same code as `wait`.
- `wait ID`: wait for the end of a build. At the end, print the status JSON on
  stdout.
- `status ID`: print the full status reply of the service.
- `result ID`: print the stable result of a build.
- `log ID`: print the build log of the newest attempt, or the diagnostic of the
  preparation.
- `cancel ID`: ask the service to cancel the build, and print its status.
- `collect ID --output NEW_DIRECTORY [--cache]`: save the result, the log and,
  with `--cache`, the native cache of an ended build.
- `auth login`, `auth status`, `auth logout`: log in with GitHub, show the
  login, log out.
- `help [COMMAND]`: print the help of the client or of a command.

Options of `submit` and `submit-patch`:

- `--request-id ID`: the request ID. The default is a new ID,
  `build-DATE-TIME-RANDOM` for `submit` and `patch-DATE-TIME-RANDOM` for
  `submit-patch`.
- `--target TARGET`: a Lake target. Repeat it for more targets. The default is
  the default targets of the project.
- `--warnings-as-errors`: fail the build on a warning.
- `--clean-project`: build the project's own modules again.
- `--follow`: print the build log as it grows, then exit with the same code as `wait`.
- `--timeout SECONDS`, `--errors`, `--quiet`, `--result-file FILE`: as for
  `follow`. They apply with `--follow`; `--result-file` applies also without it.

Options of `follow` and `wait`:

- `--timeout SECONDS`: stop after SECONDS. The build continues. The default,
  0, sets no limit: the client waits until the build and its cache
  publication end.
- `--errors` (`follow` only): print only the failed jobs and the failure list.
- `--quiet`: print no state lines on stderr.
- `--result-file FILE`: write the result JSON to FILE at the end.

Options of `log`: `--tail N` (the last N lines, 1 to 10000) or `--errors`. You
cannot use both.

A log can hold any bytes that the build printed. When stdout is a terminal, the
client prints a control character in a visible form, for example `^[` for the
escape character. A file or a pipe gets the control
characters unchanged.

## Global options

- `--url ORIGIN` selects the [cluster](#another-cluster). It overrides
  `CUENCA_URL`. Use HTTPS or a loopback HTTP address for a local tunnel,
  for example `http://127.0.0.1:8080`.
- `--token-file FILE`: use the private caller token in FILE.
- `--github-oidc`: use the identity of this GitHub Actions run. It needs HTTPS.
- `--audience AUDIENCE`: the OIDC audience of the service. It is required with
  `--github-oidc`.
- `--cache-origin ORIGIN`: an allowed HTTPS origin for cache downloads. Repeat
  it for more origins.
- `--retry-seconds N`: the time in which the client tries a call again (default
  120; for a status poll of `wait` and `follow`, 300). 0 means no retry. The
  maximum is 86400.
- `--version`: print the client revision.
- `-h`, `--help`: print the help.

## Credentials

The client uses one credential for each command:

- With `--token-file FILE`, the token in FILE.
- With `--github-oidc`, the identity of the GitHub Actions run. See
  [CI](ci.md#github-workload-identity).
- Otherwise, the GitHub login that `auth login` stored for the origin.

`--token-file` and `--github-oidc` cannot be used together. The `auth` commands
take neither.

An operator issues tokens. The client reads the token file at each request, so
a replaced file takes effect at the next request. If the file
breaks one of these rules, the command stops with exit 4:

- It is a regular file with no group or other permission bits, for example mode
  `0600`.
- No component of its path is a symbolic link. On macOS, `/tmp` and `/var` are
  symbolic links; use a private directory under your home directory.
- It holds at most 4096 bytes. The token, without surrounding white space, has
  at least 32 visible ASCII characters.

### GitHub login

`auth login` runs the GitHub device flow through the service. It prints a GitHub
address and a code on stderr. Enter the code only for a login that you started.
Press Ctrl-C to stop the login. The client sends no GitHub token to Cuenca, and
it never opens a browser.

If the service does not have GitHub login enabled, `auth login` stops with
exit 7 and the message `GitHub login is not enabled on this service`. A login that
GitHub refuses, or a GitHub account that the allowlist does not name, gives
exit 4 and `login denied: GitHub refused it or this account is not allowed`. A
code that expires and a failed login also give exit 4. When the service has too
many logins at the same time, the client stops with exit 5 and says when to try
again.

The client stores the login in a private file `cuenca/logins/SHA256-OF-ORIGIN.json`
in the user configuration directory: `$XDG_CONFIG_HOME` or `~/.config` on
Linux, `~/Library/Application Support` on macOS. The `cuenca` and `logins`
directories must be private directories of the user. Each API origin has its
own login, and a login file works only for the origin that it names.

The operator sets the lifetime of a login (12 hours by default). A login does
not refresh. Each GitHub user keeps at most 16 logins; a new login removes the
oldest one. Each command that uses the login prints a warning when less than
one hour is left:

```text
cuenca-client: warning: the GitHub login expires in 42m; run "cuenca-client auth login" to renew it
```

`auth status` prints the service's view of the login on stdout, with
`expires_in_seconds` added: the user, the projects of the user and the expiry.
It prints one line on stderr, for example
`Logged in as octocat; the login expires in 10h41m`. It exits with 0 for a valid
login, with 4 without a valid login (no login, an expired or revoked login, or
a login file that is not private), and with 5 when the service does not answer.

`auth logout` revokes the login at the service, then deletes the file. If the
service cannot confirm the revocation, the client keeps the file and exits with
the code of the failure; run `auth logout` again.

In the client, "login" always means this GitHub login, and "session" always
means a build session.

## Requests

A request names a configured project and a full commit: 40 lowercase
hexadecimal characters. The commit must be in the project repository that the
cluster has configured. The client cannot send another repository or a source
archive.

The request ID identifies the build. It has 1 to 54 characters: lowercase
letters, digits and `-`, and it starts with a letter or a digit. The request ID
makes a submit idempotent: the same ID with the same content and the same owner
gives the same build. Use the same ID only to retry an uncertain submit, and a
new ID for each new build.

Request IDs are shared by all callers of a cluster. An ID that another caller
uses, or that you used for other content, gives HTTP 409, exit 7 and the next
step `use a new --request-id`. Give your request IDs a prefix of your own, for
example your login name or the name of your CI job.

Each submit prints `request_id=ID` on stderr before it sends the request, so an
interrupted submit still names its ID.

A request belongs to the caller that submitted it. Only that caller can read,
cancel or collect it:

- A GitHub login owns its requests as the GitHub user. Each login of the same
  user owns the same requests.
- A static token owns its requests as its principal.
- A GitHub Actions run owns its requests for one run attempt. A new attempt of
  the same run cannot read them.

Requests of another caller answer "not found". The cluster keeps a request for a
retention time after its end (seven days by default; the operator sets it).
After that time, the request answers "not found", and its ID cannot be used
again.

## Following a build

`wait` and `follow` read the status every 2 seconds. They end when the build
ends and its cache publication settles. `follow` also prints the build log on
stdout as it grows. It starts with the diagnostic of the preparation and
continues with the log of each attempt. When a new attempt starts, it prints the
state line `log of attempt N`.

Both commands print state lines on stderr: a line when the state changes, and
the same line again after 60 seconds without output. `--quiet` removes the state
lines. For example:

```text
[0m12s] queued (waiting for a preparation place)
[0m40s] preparing
[1m02s] running; attempt 1
[18m30s] tauceti-ci-42: succeeded; attempt 1; start live; 2 workers; 1534 remote jobs; exit 0
```

The last line reports the outcome, any failure reason, attempt count,
workspace start, workers, job count, retry advice and exit code.

- `workers` counts remote machines assigned to the last attempt.
- `remote jobs` also counts jobs on the machine running Lake. It can be
  positive with zero remote machines. The [exact count](../../go/docs/SPEC.md#48-status--metrics)
  includes released assignments on workers still registered at the end.

Neither count measures completion percentage. The `start` field explains
how the workspace began.

| `start` | Workspace the build started from |
| --- | --- |
| `live` | An existing workspace from the session |
| `snapshot` | A writable copy of a saved workspace template |
| `cold` | A fresh workspace, which can still use the native artifact cache |

State lines omit URLs, tokens and log text. If the build has ended while
publication is pending, the client adds `; the cache is not settled`.

After the last line, the client prints a next step for some outcomes:
`cuenca-client: next: cuenca-client log ID --errors` after a build failure, and
`cuenca-client: next: submit again with a new request ID` after a result with
`retryable: true`.

`wait` prints the full status JSON on stdout at the end. The server ends each
build at the project's deadline. The client's `--timeout` is a separate,
optional limit. When it passes, the client stops with exit 6 and the build
continues.

## Exit codes

Use the exit code and the result, not the log text, to learn the outcome. The
client's top help shows the same table:

```text
Exit codes:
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
```

Exit 1 covers a build failure and a patch that does not apply to its base.
Exit 3 covers an infrastructure failure, a cancellation and an unknown failure.
Exit 5 also covers a reply that is not valid. Exit 130 follows SIGINT and
SIGTERM.

`status`, `result`, `log`, `cancel`, the `session` commands and `submit`
without `--follow` exit with 0 when the call worked, whatever the state of the
build. Always bound the number of repeats in a script.

## Errors and next steps

An error prints one line on stderr, `cuenca-client: MESSAGE`. For a refusal of
the service, the message is the service's text and the HTTP status, for
example:

```text
cuenca-client: session my-fix has ended (idle) (HTTP 410)
cuenca-client: next: cuenca-client session open tauceti NEW_ID
```

Where a next step exists, one or more lines `cuenca-client: next: STEP` follow.
A script can search for `cuenca-client: next: `. A step that repeats a submit
keeps the options that you gave. Every other step that names a client command
includes `--url ORIGIN`. The examples in this document omit it.

A usage error prints `cuenca-client: error: MESSAGE` and the help command to
run, for example `Run "cuenca-client submit --help".`, and exits with 2.

## The result

`cuenca-client result ID` prints the stable summary of a build: the `result`
object of the status reply, plus `exit_code`. `exit_code` is the code that
`wait` gives, or `null` while the build has not settled. Unknown fields pass
through. The main fields are:

- `state`: `queued`, `preparing`, `running`, `finalizing`, `succeeded`,
  `failed` or `cancelled`.
- `failure` and `reason`: why a build failed or was cancelled.
- `retryable`: `true` when a new submit can give another outcome.
- `error`: a short text about the failure.
- `settled`: `true` when the outcome and the cache cannot change.
- `cache`: the state of the cache publication.

[The request API](../../go/docs/REQUEST-API.md#result) lists every
field. `status ID` prints the full status reply. Its `controller` field is the
controller's record and can change without notice; do not depend on it.

`--result-file FILE` on `wait`, `follow`, `submit` and `submit-patch` writes
the same JSON to FILE at the end of the command. The client removes an old FILE
when the command starts, before it reads the credentials. FILE must not be a
directory, and its directory must exist and take new files. Otherwise the
command stops with exit 2. The client writes FILE when it read a status at
least once, also at exit 3, 5, 6 and 130. If that last write fails, the client
prints a warning and keeps the exit code of the command.

## Logs

`log ID` prints the log so far of a running build, then exits without polling.

- `log ID --tail N` prints the last N lines of the log. It reads at most the
  last 1 MiB.
- `log ID --errors` prints only the failed Lake jobs with their messages, each
  `error:` line outside a job, and Lake's list of failed targets.

`--errors` also works with `follow`, `submit --follow` and
`submit-patch --follow`. When a build failed and the filter finds no failed
job, the client prints the last 50 lines of the log and says so on stderr.

## Retries

The client tries a call again after a network error and after HTTP 408, 429,
502, 503, 504 and 520 to 530. It tries HTTP 500 again one time only. The backoff
is 2, 4, 8, 16 and then 30 seconds. The client waits for the longer of the
backoff and the `Retry-After` time of the reply (1 to 60 seconds), with a random
change of up to 20 percent.

The client starts no new try more than 120 seconds after the first failure of a
call; `--retry-seconds N` changes this time. A status poll of `wait` and
`follow` accepts 300 seconds of continuous failure, or N seconds with
`--retry-seconds N`. Each wait prints one line, also with `--quiet`, for
example:

```text
cuenca-client: service unavailable (HTTP 530); retry in 4 s
```

A retry sends the same bytes, so a repeated submit changes nothing. When a
submit ends with exit 5, the service possibly did not accept the build. The
`next:` line is then the same submit command with `--request-id ID`. It is safe
to run: the service answers a known request ID with its build. After the service
accepted the build, a failure of `--follow` gives the `next:` line
`follow ID`.

## Collecting results and caches

`collect ID --output NEW_DIRECTORY` saves an ended build into a new directory:

- `result.json`: the status reply.
- `build.log`: the build log, if the build has one.
- `cache/`: with `--cache`, the published native cache of the build.
- `collection.json`: the receipt, written last. It lists the files with their
  sizes and SHA-256 digests, the state of the build, `log` (`available` or
  `unavailable`) and `cache_state`.

`collect` exits with the exit code of the build after it saves the files, so run
it also after a failed build. A build that has not ended gives exit 7 and the
next step `wait ID`. An existing output directory gives exit 7. When `collect`
fails, it removes the directory that it made, so the same command can run again.
The presence of `collection.json` confirms that collection finished.

`--cache` downloads the accepted Lake output map and its artifacts through the
authenticated API when `cache_state` is `published`. It needs `--cache-origin`
with the cache origin that the operator gives you: the endpoint of the
cluster's bucket, where the download grants point. The `cache` directory
holds `outputs.jsonl` (the output map), `artifacts/` and `manifest.json`. The
`accepted_artifacts` field of the result gives the count of artifacts that the
map names. The client checks each artifact against the map.

To restore a collected cache, run these commands from the same project checkout
at the requested commit and Lean pin. Use a fresh cache directory and keep the
exported variables for subsequent Lake commands. Replace `build-result` with
the collection directory. Restore any [dependency
caches](ci.md#public-native-cache-reads) into that environment before the final
check.

```sh
export LAKE_CACHE_DIR="$(mktemp -d)"
export LAKE_ARTIFACT_CACHE=true
export LAKE_RESTORE_ARTIFACTS=true
mkdir -p "$LAKE_CACHE_DIR/artifacts"
cp -R build-result/cache/artifacts/. "$LAKE_CACHE_DIR/artifacts/"
lake cache add build-result/cache/outputs.jsonl
lake build --no-build
```

For a targeted build, pass the same targets to the final command. A partial
map may require a normal `lake build` to compile missing modules.

The client never sends the API token to object storage. The service gives a
download grant for each artifact, with a lifetime of at most 300 seconds.
The client requests up to 16 grants at once and downloads that batch in parallel.
It also batches renewed grants for failed downloads. When the object store
does not serve an artifact after one renewed grant, `collect` exits with 5.
The client checks for enough free disk space for the batch plus 64 MiB; with
less space, it stops.

Lake can also [read a public cache directly](ci.md#public-native-cache-reads).

## Another cluster

Each cluster has its own API origin. Give `--url ORIGIN`, or set `CUENCA_URL`.
Without either, the client exits with code 2 before it reads credentials or
connects. Help and version commands work without a cluster. Each origin has
its own GitHub login. Run `auth login` once for each origin.

Plain HTTP is valid only with a loopback IP address, for example a local tunnel
to `http://127.0.0.1:8080`. Over plain HTTP, the client uses no proxy, so a
bearer token goes only to the tunnel. Over HTTPS, the client uses the proxy of
the environment (`HTTPS_PROXY` and `NO_PROXY`). The client follows no redirect.
