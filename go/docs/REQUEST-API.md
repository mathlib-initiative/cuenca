# Build request API

Use this HTTP API to integrate a client with Cuenca. For the command line,
see [cuenca-client](../../docs/users/client.md). For GitHub authentication,
see [login routes](AUTH.md).

## Submit and follow a build

Send a bearer token to the cluster's public HTTPS origin. To build a pushed
commit, send a JSON body to `POST /v1/repo-builds`. Replace the project ID
and commit with values from the registered repository.

```json
{
  "request_id": "parity-42",
  "project": "parity",
  "commit": "0123456789abcdef0123456789abcdef01234567",
  "targets": ["+Parity.Add"]
}
```

1. If the reply is lost, repeat the same submission with the same ID.
2. Poll `GET /v1/repo-builds/parity-42`. Read the stable [result](#result)
   object. The `controller` field contains implementation details.
3. Check `result.state` for the build outcome. Wait for `result.settled`
   if you also need the final cache status. Only `succeeded` means success.
   Accept unknown `state`, `failure` and `reason` values and treat the result
   as unsuccessful.

A new submission after a failed build needs a new ID. See
[retry rules](../../docs/users/client.md#retries).

## Routes

The controller serves these routes on `--public-listen` behind the HTTPS
connector. Except for login routes, calls require a bearer token. A request
is visible to its owner. Other callers receive 404.

The controller accepts up to eight concurrent calls including login.
The normal request body limit is 16 KiB. A multipart patch can be larger.
At most two patch submissions can run concurrently, with a two-minute
limit to read each. See [patch limits](#patch-builds) and [errors](#error-reply).

| Resource | Operation |
|---|---|
| `POST /v1/repo-builds` | Submit a request. 201 for a new one, 200 for one that was there. A JSON body, or a `multipart/form-data` body for a patch build. |
| `GET /v1/repo-builds/{id}` | The status includes `request`, `state`, `result` and `controller`. The controller adds `source_sha256` after preparation. `result` is the stable view of the request ([Result](#result)). `controller` is the record without the GitHub evidence; its fields can change, and a caller must not depend on them. A submission and a cancellation answer the same object. |
| `POST /v1/repo-builds/{id}/cancel` | Ask for cancellation. |
| `GET /v1/repo-builds/{id}/log` | The build log of the last attempt that ended with one, or the diagnostic of the last ended preparation. |
| `GET /v1/repo-builds/{id}/log?from=N` | [Follow the current log](#follow-a-log) from byte position `N`. |
| `POST /v1/sessions` | Open a [build session](#build-sessions) with `session_id` and `project`. |
| `GET /v1/sessions/{id}` | Read the [session object](#session-object) and refresh the idle timer for an open session. |
| `DELETE /v1/sessions/{id}` | Close a session and return the session object. |
| `GET /v1/sessions` | List up to 100 sessions, newest first, without refreshing their idle timers. |
| `GET /v1/repo-builds/{id}/cache`, `GET .../cache/map`, `POST .../cache/read` | The client cache export of a published request: metadata, the accepted map, and read grants for 1 to 16 artifacts. The controller asks the cache service (`cache_service` in its configuration). 404 without a configured cache service; 503 while the request has no completed publication or the service cannot answer. |
| `/v1/auth/...` | The GitHub login routes ([AUTH.md](AUTH.md)). They take no bearer token. |

### Follow a log

`GET /v1/repo-builds/{id}/log?from=N` returns up to 1 MiB from the
running attempt, or the retained log when the attempt ends. Byte positions
refer to the original stream and survive log rotation.

1. Start at `N=0`. Read `Cuenca-Log-Attempt` (0 for a preparation
   diagnostic), `Cuenca-Log-Size` and `Cuenca-Log-Live`.
2. If the attempt changed or the size fell below your position, restart
   at zero. If `Cuenca-Log-Start` exceeds `N`, rotation removed earlier bytes.
3. Continue from `Cuenca-Log-Start` plus the number of bytes received.

## Request

A request says what to build and for whom. The controller chooses the source,
the supported archive, the machines and the limits from cluster policy. A
request is immutable, and the controller stores it before it answers.

| Field | Content |
|---|---|
| `request_id` | Use `[a-z0-9][a-z0-9-]{0,53}` for request and session IDs. A second submission with the same value and content by the same owner returns the first request. Other content, another owner, or the name of a removed request ([Retention](REQUEST-STORE.md#retention)) gets 409. |
| `project` | Use `[a-z0-9][a-z0-9-]{0,63}` to select the policy project, including its GitHub repository and build limits. |
| `commit` | The full lowercase 40-hex commit of the project's repository. |
| `targets` | The Lake targets. Each target is not empty, has at most 1,024 bytes, no leading `-`, no space and no control character. The targets and `--wfail` together are at most 256 arguments. |
| `warnings_as_errors` | Optional: pass `--wfail` to the selected build frontend. |
| `clean_project` | Optional: build without native cache map imports ([NATIVE_CACHE.md](NATIVE_CACHE.md)). Only a native cache project whose environment has the worker cache accepts it; another project gets 400. |
| `patch` | Optional: the SHA-256 of a patch object that the submission carries ([Patch builds](#patch-builds)). The build then runs on `commit` with the patch applied. A JSON submission that names a patch gets 400. |
| `session` | Optional: an open build session of the caller ([Build sessions](#build-sessions)). |
| `supersede` | Optional, with `session`: cancel the session's build that has not ended. Without it such a submission gets 409. |

A static token, GitHub Actions workload identity or GitHub user session
identifies the caller. Policy limits which projects and commits they may
build. The controller checks access again before preparation and placement.
Loss of access fails the request with `authorization`.

The caller cannot set the build frontend, machines or limits. The source
selects the Lean toolchain. An unsupported pin fails preparation with
reason `source` and code `toolchain_unsupported`, without an attempt or retry.
See [controller decisions](CONTROLLER.md#controller-decisions).

## Patch builds

Submit a patch to build local changes without a push. The patch object
(`prep.WritePatch`, [PREPARATION.md](PREPARATION.md#patched-sources)) is a
zstd stream of a tar archive: `patch.json` names the base commit, the added or
replaced files of the root package with their size, mode and SHA-256, and the
deleted files; the file bytes follow. A patch cannot change
`lake-manifest.json`, a dependency, or Git and Lake state. A patch may change
`lean-toolchain`.
The bounds are 8 MiB compressed, 32 MiB of file bytes and 2,000 entries.

- Only a GitHub user session, or the static token of a principal with
  `"patches": true` in the policy, can submit a patch
  (`identity.AuthorizePatch`). The record's evidence names the patch and the
  user or the principal (`revision_mode` `github_user_patch` or
  `principal_patch`).
- The submission is one `multipart/form-data` body: the `request` part (the
  JSON request), then the `patch` part. The controller checks the patch, its
  digest and its base before it stores the request, and keeps the patch in
  the request's directory until the request expires.
- The controller stores the patch on the preparing host as a source object
  before the preparation. The host derives the source from the verified
  pinned source of the commit (`prep.WritePatched`) before offline Lake
  resolution. A patch that does not apply fails with the reason `source`.
  The host includes the patch digest in the derived source's reuse key.
- Patch builds never publish cache entries. The observation and build
  record include `request.patch`. Check [patch visibility](CONTROLLER.md#patch-visibility)
  before submitting private changes.

## Build sessions

A session groups one caller's builds of one project. Anyone authorized
to submit patches can open one session per project. Session builds never
publish. They can reuse a compatible workspace across changes of commit.
Changes to dependencies or to the supported toolchain can prevent reuse.

1. Send `{"session_id":"parity-fix","project":"parity"}` to `POST /v1/sessions`.
   The controller returns 201 for a new session or 200 for your existing
   open session with that ID.
2. Add `"session":"parity-fix"` to each build request. A second active
   build gets 409 unless you set `"supersede":true`. That cancels the
   previous build with reason `superseded`. Builds run one at a time.
3. Close it with `DELETE /v1/sessions/parity-fix`. Closing cancels any
   active build with reason `session_closed`. A session also closes after
   30 minutes without a call or build, or eight hours after opening.

Reading or closing your closed session returns 200 with the state and
reason. The list response `{"sessions":[...]}` includes closed sessions
until the controller removes their records. It does so after
`request_retention_seconds` and at least eight hours, or after eight hours at a
[limit](#session-object).
Until then, reopening the name or submitting to it returns 410
`session_ended`. Once the record expires, the name is available again.

See [session placement](CONTROLLER.md#session-placement) for workspace
reuse, failover and cleanup.

### Session object

The reply of the session routes is
`{session_id, project, state, reason, request, request_state, builds, opened, used, idle_expires_at, expires_at}`.

| Field | Content |
|---|---|
| `state` | `open`, `closing` or `closed`. |
| `reason` | Why the session ended: `closed`, `idle` or `lifetime`. Absent while it is open. |
| `request`, `request_state` | The newest build of the session and its state. Absent before the first build. |
| `builds` | The count of builds that joined the session. |
| `opened`, `used` | The open, and the last call or build of the owner. |
| `idle_expires_at` | When the open session closes without a call or a build: 30 minutes after the later of `used` and the end of the newest build. Absent while a build of the session has not ended, and for a session that is not open. |
| `expires_at` | The end of the session's lifetime: 8 hours after `opened`. |

The controller keeps at most 1,024 session records, closed ones included, and
at most 128 of one owner. Every open and `GET /v1/sessions` reads all of them. At a limit, the open of a new session removes the
oldest record of a session that closed more than eight hours ago, whatever
`request_retention_seconds` is. That name is then available again. At the
owner's limit, the open removes only a record of that owner. Without such a
record the open gets 429 `busy`.

## Result

The [request state reference](REQUEST-STORE.md#record-and-states) describes
transitions, failures and cancellations. Use `result` to determine the
outcome. Its version 1 schema always includes every key. Missing values
are `null`. The diagnostic `controller` record and log text can change.

| Field | Type | Source in the record |
|---|---|---|
| `version` | 1 | Fixed |
| `request_id`, `project`, `commit` | string | `request` |
| `patch` | bool | `request.patch` is not empty |
| `session` | string or null | `request.session` |
| `state` | string | `state` |
| `failure`, `reason` | string or null | `failure`, `reason` |
| `code` | string or null | Machine-readable failure code, for example `toolchain_unsupported` |
| `toolchain` | string or null | The Lean toolchain pin recorded during preparation |
| `retryable` | bool | `retryable` |
| `error` | string or null | For a source failure (`failure` `preparation` with `reason` `source`), the record's `error`, at most 300 characters; a control character becomes a space. For each other failure, a fixed text for the `failure` and `reason`, for example `Lake reported errors in the sources; the build log has them` or `the build lost a machine that it used`. The record keeps its own text, which can hold texts of machines and services. Null for a request that has not failed. |
| `blocked_reason` | string or null | `blocked_reason`, a fixed controller text |
| `attempts` | int | The count of `attempts` |
| `start` | `live`, `snapshot`, `cold` or null | The last attempt's `result.template_start`; `cold` when that result has no `template`; null without a result |
| `start_miss` | string or null | The last attempt's `result.template_miss` |
| `workers` | int or null | Remote worker hosts assigned to the last attempt; null without an attempt |
| `remote_jobs` | int or null | The last attempt's [count of released assignments](SPEC.md#48-status--metrics), including the head worker |
| `submitted` | RFC 3339 time | `submitted` |
| `ended` | RFC 3339 time or null | `ended` |
| `queued_seconds` | int or null | The first attempt's `started` minus `submitted` |
| `build_seconds` | int or null | The last attempt's `ended` minus its `started` |
| `cache` | string or null | `cache.state`: `pending`, `published` or `refused` |
| `accepted_artifacts` | int or null | For a `published` cache, `cache.ack.accepted_artifacts`: the count of artifacts that the accepted map names, also 0. Null for another cache state and for an acknowledgment without the field. A count far below that of earlier builds of the project shows a map that does not cover the build. |
| `settled` | bool | The state is terminal, `cache.state` is not `pending`, and the last attempt has no `cache_preparation_pending` and no `head_recovery_required`. After this, the outcome and the cache do not change. |

## Error reply

Each reply outside 2xx of the public listener, other than the login routes,
is `{"error": TEXT, "code": WORD}` (`controller/refusal.go`). `session_limit`,
`session_ended` and `session_closing` also have `"session_id"`. TEXT is fixed
text plus values that the caller sent or owns: a request name, a session
name, a project name, a reason word. No text of the controller, a machine or
the cache service reaches the caller. A caller chooses its next step from the
code, not from the text. A caller that does not know a code uses the HTTP
status.

| HTTP | `code` | `error` |
|---|---|---|
| 400 | `invalid_request` | `invalid request`, or the validation text of the caller's own request, for example `commit must be a full lowercase Git commit SHA` or `unknown project P` |
| 400 | `invalid_patch` | `invalid patch: ...`, a text about the caller's patch |
| 400 | `session_project` | `session S is a session of project P` |
| 401 | `unauthorized` | `unauthorized` |
| 403 | `forbidden` | `project or commit is not allowed` |
| 403 | `login_required` | `a patch build and a build session need a GitHub login or a token with the patches permission` |
| 404 | `not_found` | `no request R for this caller`, or `not found` |
| 404 | `session_unknown` | `no session S for this caller` |
| 409 | `name_in_use` | `request ID has different content or owner` |
| 409 | `session_name_in_use` | `the session name S is not available; choose a new name` |
| 409 | `session_busy` | `session S has a build that has not ended (R); submit with supersede to cancel it` |
| 409 | `session_limit` | `you already have an open session of project P: S` |
| 409 | `session_closing` | `session S is closing; try again in a few seconds`, with `Retry-After` |
| 410 | `session_ended` | `session S has ended (REASON)`; REASON is `closed`, `idle` or `lifetime` |
| 410 | `session_closing` | `session S is closing; open a new session in a few seconds`, with `Retry-After` |
| 429 | `busy` | `the service takes no request at the moment`, or `the service is short of disk space and takes no request at the moment`, or `you opened too many build sessions in the last hours`, with `Retry-After` |
| 503 | `unavailable` | `temporarily unavailable`, `authentication temporarily unavailable`, `too many requests in flight` or `too many patch submissions in flight`, with `Retry-After` |
| 500 | `internal` | `internal error` |

Rules:

- `login_required`: a caller that is neither a GitHub user session nor a
  static token with the `patches` permission submits a patch, submits to a
  session or opens a session.
- `session_unknown` also covers another caller's session, and `not_found`
  another caller's request, so the reply does not show that they exist.
- An open of a session name gives `session_name_in_use` when another caller
  has the name, `session_ended` when the caller's session of that name has
  ended or is closing, and `session_project` when the caller's open session
  of that name is of another project.
- `session_closing`: the caller's session S of the project is closing. The
  close cancels its builds and deletes its state on its machines. An open of a
  new session of that project gets 409; try again when the close ends. A build
  that names S gets 410, because S takes no more builds; open a new session
  when the close ends. When S has closed, a build that names S gets
  `session_ended`.
- `invalid_request` has the generic text `invalid request` when the cause is
  not in the caller's request, for example a project without a build
  environment.
- `Retry-After` is 30 s for `busy`, 5 s for `session_closing`, for
  `unavailable` and for the patch submission limit, 10 s for an
  authentication outage, and 1 s for the in-flight limit.
