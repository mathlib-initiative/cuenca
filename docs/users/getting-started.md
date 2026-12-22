# Getting started

Use `cuenca-client` to build a pushed commit on a Cuenca cluster.
Replace `parity` in the examples with the project ID from your operator.

## What you need

- The client for Linux x86-64 or macOS arm64.
- The name of a project that the cluster builds for you. The operator gives it
  to you.
- Credentials. Use one of these:
  - A GitHub login. The operator adds your numeric GitHub user ID to the
    allowlist of the cluster. Get your ID from
    `https://api.github.com/users/YOUR_LOGIN`.
  - A token file. The operator issues the token. Use it for scripts and agents.
  - GitHub workload identity, for GitHub Actions jobs. See [CI](ci.md).
- The API origin of your cluster. Ask your operator for this address.

## Install the client

The standalone executable needs no Lean, Python, SSH key or provider
credentials. Linux requires a system CA bundle for HTTPS.

Get `MANIFEST_URL` and `MANIFEST_SHA256` from your operator. The release
manifest lists each executable's URL, SHA-256 and size. This download
example uses Bash, curl and Python 3 on Linux. On macOS, select
`darwin-aarch64` and replace `sha256sum -c -` with `shasum -a 256 -c -`.
Run the checks in a subshell so a failed check stops the installation.

```bash
(
set -e
curl --proto '=https' -fsS -o manifest.json "$MANIFEST_URL"
echo "$MANIFEST_SHA256  manifest.json" | sha256sum -c -
read -r url sha < <(python3 -I -c 'import json; a = json.load(open("manifest.json"))["artifacts"]["linux-x86_64"]; print(a["url"], a["sha256"])')
curl --proto '=https' -fsS -o cuenca-client "$url"
echo "$sha  cuenca-client" | sha256sum -c -
chmod 755 cuenca-client
)
```

You can also build the client from a source checkout with Go 1.27.3:

```sh
cd go
go build -o cuenca-client ./cmd/cuenca-client
```

After a successful download or build, put `cuenca-client` in a directory on your `PATH`.
`cuenca-client --version` prints the source revision of the client.
`cuenca-client help` lists the commands, and `cuenca-client help COMMAND` shows
the options and examples of one command.

## Choose the cluster

Set `CUENCA_URL` to the API origin from your operator, in the shell where
you run the client.

```sh
export CUENCA_URL=https://cuenca.example.org
```

For a single command, `--url ORIGIN` overrides `CUENCA_URL`. Without either
setting, the client stops before it reads credentials or connects.

## Log in

For GitHub access, run:

```sh
cuenca-client auth login
```

Open the GitHub address the client prints. Enter the code and approve only
a login you started. Run `auth login` again when the login expires
(after 12 hours by default).

To check your GitHub login, run:

```sh
cuenca-client auth status
```

With a token file, skip the login and give `--token-file FILE` to each command.
[The client reference](client.md#credentials) describes the rules for the file.

## Submit a first build

A build names a project and a full 40-character commit. The commit must be in
the project repository that the cluster has configured, so push it first.

```sh
cuenca-client submit parity "$(git rev-parse HEAD)" --follow
```

Save the request ID from the first line on stderr. The examples below use
`build-20261206-101500-a1b2c3`. Replace it with your ID. With `--follow`,
the client streams the log to stdout and [progress to stderr](client.md#following-a-build).

The command ends when the build ends and its cache publication settles. Its exit
code tells you the outcome: 0 for a successful build, 1 for errors in the
sources, 3 for a build that ended without an answer about the sources.
[The client reference](client.md#exit-codes) lists all exit codes.

If you stop the client with Ctrl-C, the build continues on the cluster. Run
`cuenca-client follow ID` to follow it again.

## Read the result

```sh
cuenca-client result build-20261206-101500-a1b2c3
cuenca-client log build-20261206-101500-a1b2c3 --errors
```

`result` prints the stable result object of the build as JSON. `log --errors`
prints only the failed Lake jobs and their messages. To keep the result and the
log as files, run:

```sh
cuenca-client collect build-20261206-101500-a1b2c3 --output build-result
```

## Next steps

- [The client reference](client.md): all commands, options, exit codes, the
  result object, retries, logs and caches.
- [Local changes](local-changes.md): build changes that you have not pushed,
  and keep a workspace between builds with a build session.
- [CI](ci.md): submit builds from CI jobs.
