# Authentication routes

The request controller serves the `/v1/auth/` routes on its public listener
(`go/internal/identity`, `AuthHandler`). They run the GitHub login: the device
flow for command-line clients, and the web flow with PKCE for the dashboard.
The operator side is in
[docs/operators/github-login.md](../../docs/operators/github-login.md).

The GitHub device code, the client secret, the PKCE verifier and the GitHub
user token stay on the server. The controller drops the user token after one
`GET /user` call. It issues its own login token, `cuenca_gh_` followed by 43
URL-safe characters.

## Callers of the public API

The public API (`/v1/repo-builds`, `/v1/sessions`, `/v1/auth`) resolves the
`Authorization` header in this order:

1. A static token of a policy principal.
2. A `cli` login token (`Bearer cuenca_gh_...`).
3. A GitHub Actions OIDC token of a configured workflow.

A `dashboard` login token gives `401` on the build routes. No login token
works on the private API, which takes only the certificates of its trust file
(mutual TLS).

A GitHub login acts through the policy's `github_login.principal` with the
owner `github:user:ID`. Every login of the same user owns the same requests.
The principal's own token, workload identities and other users cannot read
them. A GitHub user cannot read the requests of the principal's token or of
workload identities. A `cli` login builds a full 40-character commit of an
allowed project's repository; it can also build patches and open build
sessions. The request record keeps `github_user` (the ID, and the login name at
submission) and `source_authority` with `"revision_mode": "github_user"` and
the commit. A patch build has `"revision_mode": "github_user_patch"` and the
patch.

## General rules

- Every reply is JSON with `"version": 1` and `Cache-Control: no-store`. An
  error reply has a fixed `error` text and no upstream detail.
- Each route accepts one method. Another method gives `405` with an `Allow`
  header.
- An unknown path, a query string or an escaped path gives `404`. Login IDs,
  web-flow codes and states, and login tokens never appear in a URL.
- A request body is one JSON object of at most 4096 bytes with
  `Content-Type: application/json` exactly, a `Content-Length` and
  `"version": 1`. It has exactly the keys of the route. Duplicate keys, unknown
  keys, another version and a chunked body give `400`. A route without a body
  refuses a body with `400`.
- Request headers larger than 16 KiB give `431`.

Without `github_login` in the policy, `GET /v1/auth/config` reports
`"enabled": false`, and every other auth route gives `404`.

## `GET /v1/auth/config`

Public. It names no user.

```json
{"version": 1, "provider": "github", "enabled": true, "client_id": "Iv23liEXAMPLE", "scopes": ["cli", "dashboard"],
 "browser": true}
```

`scopes` lists the login scopes that the controller issues. `dashboard` appears
only when the policy has an `observer`. `browser` is `true` when the web flow is
configured. Without `github_login`, the reply is
`{"version": 1, "provider": "github", "enabled": false, "scopes": []}`.

## `POST /v1/auth/device`

Starts a device-flow login. Body: `{"version": 1, "scope": "cli"}` or
`"scope": "dashboard"`. A scope that the controller does not issue gives `400`.
With the web flow configured, `"scope": "dashboard"` gives `400`.

```json
{"version": 1, "state": "pending", "login_id": "43 URL-safe characters", "user_code": "WDJB-MJHT",
 "verification_uri": "https://github.com/login/device", "expires_in": 899, "interval": 5}
```

Show `user_code` and `verification_uri` to the person. `login_id` is a random
256-bit polling secret; keep it private. The interval is at least 5 seconds.

## `POST /v1/auth/device/poll`

Body: `{"version": 1, "login_id": "..."}`. Each reply is `200` with one
`state`:

- `pending`: `{"version": 1, "state": "pending", "interval": 5, "expires_in": 880}`.
  Wait `interval` seconds and poll again. A faster poll gets the same reply
  without a call to GitHub. The interval grows when GitHub asks for a slower
  poll, up to 60 seconds.
- `complete`: the person approved the login, and the allowlist grants the
  scope.

  ```json
  {"version": 1, "state": "complete", "token_type": "Bearer", "token": "cuenca_gh_...",
   "scope": "cli", "expires_at": 1800043200, "owner": "github:user:583231",
   "user": {"id": "583231", "login": "octocat"}}
  ```

  `expires_at` is in Unix seconds. The token appears in this reply only.
- `denied`: the person refused at GitHub, or the allowlist does not grant this
  user the scope. A `cli` login needs at least one project; a `dashboard` login
  needs `dashboard: true`.
- `expired`: the login expired before approval.
- `failed`: GitHub refused the login in a way that a new poll cannot fix, the
  read of the GitHub user failed, or the login store is full.

After `complete`, `denied`, `expired` or `failed`, the login ID is gone, and a
further poll gives `404` with `"error": "unknown login"`. An unknown login ID
also gives `404`. Pending logins are in memory; a controller restart ends them.

## `POST /v1/auth/web/start`

Starts a web-flow login, for the dashboard server only. Without the web flow,
both web routes give `404`. Body:
`{"version": 1, "redirect_uri": "https://dashboard.example.org/auth/callback"}`.
`redirect_uri` must equal the configured `callback_url`, else `400`.

```json
{"version": 1, "state": "pending", "login_id": "43 URL-safe characters", "expires_in": 600,
 "authorization_url": "https://github.com/login/oauth/authorize?client_id=...&redirect_uri=...&state=...&code_challenge=...&code_challenge_method=S256"}
```

The controller makes three random 256-bit values: the login ID, the OAuth
`state` and the PKCE verifier. The URL has the state and the S256 challenge of
the verifier. The verifier stays on the server. The dashboard keeps the login
ID in an `HttpOnly` cookie and sends the browser to `authorization_url`. The
login ID is not in the URL, so a leaked callback URL cannot complete a login.
This call does not contact GitHub.

## `POST /v1/auth/web/complete`

Body: `{"version": 1, "login_id": "...", "state": "...", "code": "..."}`. The
dashboard sends the login ID from its cookie, and `state` and `code` from the
callback URL. `code` has 1 to 256 characters of `A-Z a-z 0-9 . _ ~ -`; other
values give `400`.

- An unknown or expired login ID, or a state that does not match it, gives
  `404` with `"error": "unknown login"`. A wrong state does not end the login.
- Otherwise the controller ends the login first. Then it exchanges the code at
  GitHub once, with the client secret, the PKCE verifier and the callback URL,
  reads the user ID, and drops the GitHub user token.

The reply is `200` with one `state`:

- `complete`: the same object as a completed device login, with
  `"scope": "dashboard"`.
- `denied`: the allowlist does not give this user the dashboard.
- `failed`: GitHub refused the code or the user read, or the login store is
  full.

A GitHub outage gives `503`. After every reply other than `400`, `404` and
`429`, the login is gone; the person starts a new login. A web login expires
after 600 seconds.

## `GET /v1/auth/session`

Header: `Authorization: Bearer cuenca_gh_...`. It accepts both scopes.

```json
{"version": 1, "provider": "github", "scope": "cli", "owner": "github:user:583231",
 "user": {"id": "583231", "login": "octocat"}, "projects": ["example"], "dashboard": false,
 "expires_at": 1800043200}
```

`projects` and `dashboard` come from the loaded policy. A dashboard login has
`"projects": []` and `"dashboard": true`. A login whose user does not have the
scope in the loaded policy, a static principal token and a workload identity
token give `401`.

## `POST /v1/auth/logout`

Header: `Authorization: Bearer cuenca_gh_...`. No body. It deletes the login
and returns `{"version": 1, "state": "logged_out"}`. A repeated logout gives
the same reply.

## Limits

- `429`: too many logins. The body is
  `{"version": 1, "error": "too many login requests", "interval": N}`, and the
  `Retry-After` header is `N` (1 to 60). The controller accepts at most 20
  device login starts of all callers together in 60 seconds and at most 32
  pending device logins. A device start that waits for GitHub counts as
  pending. A web start makes no call to GitHub and is not refused. The
  controller keeps at most 4096 pending web logins; a new one replaces the
  oldest. It exchanges at most 60 web codes of all callers together in 60
  seconds. A refused exchange keeps the login, so the same request can succeed
  later.
- The controller does not know the address of a caller behind an edge proxy, so
  these limits are not per caller. Set a rate limit for each client address on
  `/v1/auth/` at the edge.
- `503`: GitHub or the login store is unavailable. The body is
  `{"version": 1, "error": "GitHub login is temporarily unavailable", "interval": 10}`.
  A pending device login stays pending. A web login ends.
- Each user keeps at most 16 logins; a new login removes the oldest. The
  controller keeps at most 8192 logins; when it holds that many, a new login
  ends as `failed`.

## Storage and network

The controller stores logins in `auth/github-sessions.json` in its store, with
mode 0600. It stores the SHA-256 digest of each token, not the token. It drops
expired logins when it stores a new login. At start it deletes expired logins
and the logins of users that the policy does not list.

The controller connects only to `https://github.com` and
`https://api.github.com` for login, and to
`https://token.actions.githubusercontent.com` for workload identity keys. It
verifies TLS, follows no redirect and reads no proxy setting.
