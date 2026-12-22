# GitHub login

The request controller can let people log in with their GitHub account. The
controller calls GitHub, reads the numeric GitHub user ID once, and issues its
own login token. The client never sends a GitHub token to Cuenca. GitHub login
is optional. Static principal tokens and GitHub workload identity
(`github_oidc`) work without it.

There are two login flows:

- The device flow is for command-line clients. The person enters a user code
  on the GitHub device page. It needs no client secret and no callback URL.
- The web flow is for the dashboard. The browser goes to GitHub and comes back
  to the dashboard's callback. It needs the optional `browser` configuration
  and the GitHub App client secret. It issues only `dashboard` logins.

With the web flow, the device flow issues only `cli` logins, so a device code
from another person cannot open the dashboard. Without `browser`, the device
flow can also issue `dashboard` logins.

The [client reference](../users/client.md) gives the user's steps. The route
contract is in [go/docs/AUTH.md](../../go/docs/AUTH.md).

## GitHub App

Use one GitHub App for each cluster. A personal GitHub App is enough.

1. Create a GitHub App in your account settings.
2. Select "Enable Device Flow". The command-line client needs it.
3. Clear "Active" under "Webhook". The controller needs no webhook.
4. For the dashboard web flow, set the callback URL to the dashboard origin
   plus `/auth/callback`, for example
   `https://dashboard.example.org/auth/callback`. Then generate a client
   secret. Without the web flow, set no callback URL and create no client
   secret. Create no private key; the controller does not use one.
5. Give the app no repository, organization or account permission. The
   controller reads only `GET /user`, which needs no permission.
6. If other people log in, let any account use the app. The allowlist in the
   policy decides who gets access.

The client ID is public. The client secret is a secret: keep it in the
secrets directory as `github-client-secret` (mode 0600), outside every
repository.

The controller drops the GitHub user token after it reads the user ID. It does
not revoke that token at GitHub. A GitHub App user token expires after eight
hours by default, and a person can revoke the authorization in their GitHub
settings.

## Configuration

The policy of a first installation has no `github_login`
([write the cluster directory](install.md#write-the-cluster-directory)).
To add GitHub login, add `github_login` to the `access` of `policy.json`. The
[policy reference](../../examples/deployment/policy-reference.json) shows it
with the other access blocks:

```json
"github_login": {
  "client_id": "Iv23liEXAMPLE",
  "principal": "ci",
  "session_seconds": 43200,
  "users": {
    "583231": {"projects": ["tauceti"], "dashboard": true}
  }
}
```

- `client_id`: the GitHub App's client ID.
- `principal`: an existing policy principal. A request of a GitHub user
  belongs to the user; the principal sets its priority.
- `session_seconds`: the login lifetime, from 600 seconds to 7 days, for
  example 43200 (12 hours). A login does not refresh; the person logs in again
  after it expires.
- `users`: 1 to 256 numeric GitHub user IDs. A login name can change, so the
  controller authorizes only by ID. Get an ID from
  `https://api.github.com/users/LOGIN`.
- `projects`: the projects that the user can build and read. Each one must be
  a project of the principal. A commit build publishes to the cache of the project,
  and the user names the commit. It can be any commit that GitHub serves for
  the repository, which includes commits of pull requests from forks. Give a
  project only to people whom you trust with its cache.
- `dashboard`: `true` lets the user log in to the dashboard. It needs the
  policy's `observer`.
- `browser` (optional): turns on the dashboard web flow. It needs the policy's
  `observer`.

A user needs at least one project or dashboard access. The policy is the whole
allowlist.

A changed policy needs `apply --full`, which restarts the controller
([apply modes](operations.md#apply-modes)). Commit the change, then apply it
with the deployed release directory `RELEASE`:

```sh
cd ~/cuenca-deployment
git commit -am "Add GitHub login"
cuenca cluster --deployment production apply "$RELEASE" --full
```

### Dashboard web flow

```json
"browser": {
  "callback_url": "https://dashboard.example.org/auth/callback"
}
```

`callback_url` is the callback URL of the GitHub App. It must be
`https://HOST[:PORT]/auth/callback`, with a lowercase host, no port 443, no
query and no fragment. It must equal the dashboard's `public_origin` plus
`/auth/callback`. A controller has one callback URL, so it serves one dashboard
origin.

Write the client secret to `github-client-secret` in the secrets directory,
with mode 0600, and add `github-client-secret` to `secrets.json`. When the
policy has `browser`, `apply` needs this secret. It installs the secret only in
the controller's configuration directory on the control node
(`/etc/cuenca-controller/credentials`, readable by the controller's user).
`apply` stages the payload of the control node in a temporary directory of
the state directory and deletes it after the transfer. The next `apply` deletes
a staging directory that a crash left. The state directory keeps no other copy.
The secret never appears on a command line, in a receipt or in the policy.

To turn on the web flow:

1. Set the callback URL and create the client secret in the GitHub App.
2. Write the secret file (above).
3. Add `browser` to `github_login`, commit, run `apply --full` with the
   secrets directory, and install the dashboard.

A dashboard against a controller without `browser` reports that the sign-in
service is unavailable.

To rotate the secret, generate a new one in the GitHub App, write it to the
file, and run `apply`. Every `apply` installs the control node again. To
remove the secret from the control node, remove `browser`, commit, and run
`apply --full`.

Do not write access logs for the dashboard path `/auth/callback`: its URL holds
the GitHub code and state. The dashboard repository has proxy examples.

### What a dashboard grant means

A dashboard login is for the dashboard only. It cannot build, read, cancel or
export a build. A dashboard grant exposes the observer data of every observed
project. The user's `projects` list does not filter the dashboard.

### Revocation

The controller reads the policy at start. To revoke a user, a project or
dashboard access, change `policy.json` and run `apply --full`. After the
controller restarts, the next request of a login uses the new
policy:

- A removed user's logins stop working. The controller deletes them at start.
- A removed project hides the user's earlier requests of that project. Status,
  log, cancel and cache export answer "not found".
- The controller checks the current policy again before it prepares a source
  and before it places a build. A waiting request of a removed user or project
  fails. A running build continues to its end.
- A removed dashboard grant stops the dashboard logins of that user.

A logout deletes one login at once, with no restart.

## Request IDs

Request IDs are shared by all callers of one controller. A request ID that
another caller already uses gives `409`. Give people a request ID prefix of
their own, for example their login name.

## Storage and network

The controller stores logins in `auth/github-sessions.json` in its store
(`/var/lib/cuenca-control/controller` on the control node), with mode 0600. It
stores the SHA-256 digest of each token, not the token. A new store, for
example after a clean reinstallation, logs everyone out.

For login, the controller connects only to `https://github.com` and
`https://api.github.com`. It verifies TLS, follows no redirect and reads no
proxy setting. The control node needs outbound HTTPS to these hosts. The
browser reaches GitHub and the dashboard callback directly; it never calls the
controller.
