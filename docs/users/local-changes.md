# Local changes

Use a **patch** to send changes without pushing them. Use a
**build session** to reuse a workspace across edits. You can submit a patch
without a session or build an unchanged commit in a session.

Both need a GitHub login, or a token whose principal has the `patches`
permission (see [agent tokens](#agent-tokens)). A GitHub Actions identity cannot
use them. Without the permission, the service refuses with `login_required`,
and the client exits with 4.

Examples use the project `tauceti`; replace it with a project of your cluster.

## Patch builds

Review your changes, including untracked files, before you submit.
Dashboard users with access to the project can see its patches and logs.
Run these commands in the project checkout.

```sh
git fetch origin
cuenca-client submit-patch tauceti --follow
```

The top level of the checkout is the project root. `--repo DIR` names a
directory of the checkout; the default is the current directory.

The client sends the committed, staged, unstaged and untracked files that Git
does not ignore, as a patch against a base commit. The base is the newest commit
of the first-parent history of `HEAD` that a remote-tracking branch of
`--remote` (default `origin`) holds. Fetch first, so that the remote-tracking
branches are current. `--base COMMIT` names another base; the project
repository on the cluster must hold it.

Before it sends the patch, the client prints the request ID and a summary on
stderr:

```text
request_id=patch-20261204-101500-a1b2c3
request patch-20261204-101500-a1b2c3: base 0123456789abcdef0123456789abcdef01234567, 3 changed and 1 deleted files, 5120 bytes
```

With `--follow`, the client prints the build log as it grows and exits
with the same code as `wait`. `cuenca-client follow ID` does the same for any
request. Exit 1 covers a build failure and a patch that does not apply to its
base. The other options
(`--target`, `--warnings-as-errors`, `--clean-project`, `--request-id`,
`--errors`, `--result-file`) work as for `submit`; see
[the client reference](client.md#commands).

Patch builds can read the project cache. They never publish to it.

### What a patch can hold

- At most 2,000 changed and deleted files, at most 32 MiB of file content, and
  at most 8 MiB compressed.
- Regular files only. Symbolic links, submodules, nested repositories and
  unmerged files cannot be sent. The executable bit of a file is kept.
- Lean files and the Lake configuration (`lakefile.lean` or `lakefile.toml`).
  The patch cannot remove the root Lake configuration.
- No change to `lake-manifest.json` or a dependency. Push a
  commit with such a change and use it as the base.
- No path under `.git` or `.lake`.

A checkout without changes has no patch. With `--session`, the client sends a
build of the base commit in the session. Without `--session`, the client stops
with exit 7 and names the command for a commit build,
`cuenca-client submit PROJECT SHA`. Outside a session, a commit build can
publish to the project cache.

## Build sessions

A session lets Lake check the outputs of earlier builds in the same
workspace. The cluster can also start from a snapshot or a fresh workspace,
for example when a machine becomes unavailable. Lake checks which modules
need work on each build. See [the `start` field](client.md#following-a-build).

Use `--target` as in `lake build TARGET`. Replace `+My.Module` with a
module from your project, or omit the option for the default targets.

```sh
cuenca-client session open tauceti my-fix
cuenca-client submit-patch tauceti --session my-fix --follow
# edit, then build again
cuenca-client submit-patch tauceti --session my-fix --target +My.Module --follow
cuenca-client session close my-fix
```

Use 1–54 lowercase letters, digits or hyphens for the session ID, starting
with a letter or digit. Session IDs are unique across the cluster. A closed
session keeps its ID until the controller deletes its record. Once the session
closes, choose a new ID for the next session.

- A session belongs to the caller that opened it. Each caller has at most one
  open session of a project.
- One build of a session runs at a time. A new build with `--session` cancels
  the session's build that has not ended.
- A session closes by itself 30 minutes after its last call or build, and 8
  hours after it opened.
- The builds of a session publish no cache.
- A patch can change `lean-toolchain` to another supported pin. The session
  continues; workspace reuse stays separate for each toolchain. An unsupported
  pin ends the request with reason `source` and code `toolchain_unsupported`.
  It starts no build attempt and is not retryable.

Each session command prints the session JSON on stdout and one line for each
session on stderr:

```text
session my-fix (tauceti): open; idle limit in 24m; lifetime limit in 7h10m; 3 builds; last build patch-20261204-101500-a1b2c3 succeeded
```

`session open` says `opened`, or `is already open` when you opened that
session before. `session status` counts as a call, so it keeps the session open.
`session list` shows up to 100 of your sessions, also closed ones with the
reason of the end (`closed`, `idle` or `lifetime`). It does not count as a
call. `session close` says when it cancels a build that runs.

A closed session needs a few seconds to cancel its build and delete its state.
In that time, a build of the session and a new `session open` of the project get
the refusal `session_closing`. Wait a few seconds, then open a new session.

Common refusals and their next steps:

- `session_limit`: you already have an open session of the project. The next
  step names it: use `--session ID`, or close it.
- `session_ended` and `session_unknown`: the session has ended or does not
  exist. Open a new session with a new ID.
- `session_name_in_use`: another caller has used the ID. Choose a new ID.

## Agent tokens

An agent or a script has no GitHub login. The operator can give its principal
the `patches` permission. The token of that principal then builds patches and
opens build sessions, as a GitHub login does. The principal owns those requests
and sessions, and it has one open session of each project. Ask the operator for
a principal and a token for each agent, so that each agent has its own sessions.

```sh
cuenca-client --token-file ~/.config/cuenca-agent/token session open tauceti agent-fix
cuenca-client --token-file ~/.config/cuenca-agent/token submit-patch tauceti --session agent-fix --follow --errors
```

## Agent loop

An agent or a script that repairs Lean code can use this loop:

1. Run `cuenca-client auth status`. On exit 4, stop and show the `auth login`
   command to a person. An agent with a token file skips this step.
2. Run `cuenca-client session open PROJECT ID`. It opens the session, or reports
   that it is already open.
3. Run
   `cuenca-client submit-patch PROJECT --session ID --follow --errors --result-file result.json`.
4. Branch on the exit code:
   - 0: the build succeeded.
   - 1: read the errors on stdout, edit, and go to step 3.
   - 3: if `retryable` in `result.json` is `true`, go to step 3. Bound the
     number of repeats.
   - 4: stop and show the `auth login` command to a person. After the login,
     continue with the same session.
   - 5: run the `next:` line. Before the service accepted the build, it is the
     same `submit-patch` with `--request-id REQUEST_ID`. After that, it is
     `cuenca-client follow REQUEST_ID`.
   - 6: run `cuenca-client follow REQUEST_ID`, with the request ID of the
     `request_id=` line.
   - 7: read the message and the `next:` line. A session that has ended needs a
     new `session open`.
5. Run `cuenca-client session close ID` at the end.
