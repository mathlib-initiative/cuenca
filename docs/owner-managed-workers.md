# Lend a machine to a Cuenca cluster

This guide is for the machine owner: a person who lends a Linux machine to a
Cuenca cluster as an owner-managed worker. In this guide, "you" is the machine
owner. The operator is the person who runs the cluster. You keep root on the
machine. The operator has no SSH access to it and never gets its WireGuard
private key.

The operator's steps are in [Workers](operators/workers.md#owner-managed-workers).

## What the machine gives

The worker runs compiler jobs for the builds of the cluster. It gives:

- The CPUs and the memory that you declare (`--cpus`, `--memory-mb`). A systemd
  slice (`cuenca.slice`) limits all build processes to these values, with no
  swap.
- A number of concurrent compiler jobs (`--slots`). The slots must not be more
  than the CPUs.
- A data image of `--data-gib` GiB at `/var/lib/cuenca-data.img`. The install
  reserves the full size at once. The worker keeps its build state in this
  image, mounted at `/var/lib/cuenca`.
- About 13 GiB for the runtime and about 12 GiB for each toolchain in
  `/opt/cuenca/software`.
- Network traffic: the machine downloads the runtime and the toolchains from
  the cluster's public bucket, and exchanges build inputs and outputs with the
  other cluster machines.

## Requirements

- A dedicated machine. A VM is suitable if you can administer the guest
  and the network permits incoming WireGuard traffic. An unprivileged
  account on a shared host cannot install a worker.
- HTTPS access to `deb.debian.org` for the pinned Bubblewrap package,
  the release and toolchain origins, and the cluster's storage endpoint.
- Debian 13 or Ubuntu 26.04 on amd64, with systemd and cgroup v2. Debian 13 on
  arm64 works only with an arm64 release of the cluster.
- Root access, and console or rescue access in case the firewall locks out
  your SSH connection.
- An IPv4 address that the other cluster machines can reach, and inbound
  UDP port 51820 for WireGuard. Open this port in the firewall of your provider.
- Free disk space on the filesystem of `/var/lib`: the size of the data image
  plus 32 GiB.
- The kernel's ephemeral port range (`net.ipv4.ip_local_port_range`) within
  32768-60999. This is the Linux default.
- An SSH port that is not 8090 and not in 32768-60999.

The install changes the machine:

- It installs these packages from the distribution if they are missing:
  Docker, WireGuard tools, nftables, Btrfs tools, Python 3 with venv support,
  curl, git, zstd, jq, OpenSSL and the CA certificates. On Ubuntu it also
  installs AppArmor. It starts Docker. A worker does not use Docker.
- It adds its own nftables table `inet cuenca` and disables
  `nftables.service`. The table drops the inbound traffic that it does not
  accept (see [trust](#trust)). A drop rule in another table still applies, so
  remove rules that block the traffic of the cluster.
- It adds the user and the group `cuenca-runtime` (UID and GID 10001).
- When Ubuntu restricts user namespaces, it adds an AppArmor profile that
  lets only the pinned sandbox program use them.

## Commands

Run all commands as root. If you connect over SSH and use sudo, start a
root shell with `sudo env SSH_CONNECTION="$SSH_CONNECTION" bash -l`.
The installer uses this information to check that the firewall will allow
you to reconnect. At a console, verify the SSH sources and port yourself.

1. Get the tools release from the operator: the URL of its manifest and the
   SHA-256 of the manifest. This information is public, so you can get it
   through any channel. Install the tools:

   ```sh
   MANIFEST_URL=REPLACE_WITH_MANIFEST_URL
   MANIFEST_SHA256=REPLACE_WITH_MANIFEST_SHA256
   curl -fsSLo manifest.json "$MANIFEST_URL"
   echo "$MANIFEST_SHA256  manifest.json" | sha256sum -c
   python3 -I -c 'import json; a = json.load(open("manifest.json"))["artifacts"]["installer"]; print(a["url"], a["sha256"])'
   ```

   Download the installer from the printed URL to `install.py`. Check it with
   the printed SHA-256 and the same `sha256sum -c` command. Then run it:

   ```sh
   python3 -I install.py --manifest "$MANIFEST_URL" --sha256 "$MANIFEST_SHA256"
   export PATH="/opt/cuenca/tools/current/bin:$PATH"
   apt-get install wireguard-tools openssl
   ```

   The machine needs OpenSSL 3.5 or later (Debian 13, Ubuntu 26.04). With an
   older OpenSSL, the request stops when it makes the identity.

2. Make the request. Agree on the name with the operator.

   ```sh
   cuenca worker request --name NAME --public-ipv4 ADDRESS \
     --cpus 8 --memory-mb 16384 --slots 6 --data-gib 200 --output request.json
   ```

   The free-space reserve (`--min-free-bytes`, default 10 GiB) must be below
   one quarter of `--data-gib`, and below 60 GiB. For a data image of 40 GiB or
   less, give a smaller reserve, for example `--min-free-bytes 536870912`
   (512 MiB).

   The command first runs the prerequisite check of the install. It stops with
   one line when the machine does not pass, for example when the disk is too
   small for the data image. It names the packages that the install adds. Then
   it makes the installation UUID, the WireGuard private key
   (`/etc/wireguard/cuenca.key`) and the service identity of the machine
   (`/etc/cuenca/identity`: a key and a certificate). The keys do not leave the
   machine. The request holds the public key and the certificate.

   Send `request.json` to the operator through any channel. It holds no secret.

3. Get the invitation from the operator: the file `invitation.json` and its
   SHA-256. The invitation holds no secret, but its SHA-256 must come from the
   operator through a channel that you trust. Copy the file without changes,
   for example with `scp` or a download. Do not paste its text into a terminal:
   one changed byte changes the SHA-256. The operator can also give you a
   presigned HTTPS URL of the file.

4. Install the worker. Give the IPv4 networks from which you connect with SSH
   (each a /24 or smaller), and your SSH port if it is not 22:

   ```sh
   cuenca worker install --auto-peers --invitation invitation.json --sha256 DIGEST \
     --ssh-cidr YOUR_ADDRESS/32
   ```

   For a URL, use `--invitation-url URL` in place of `--invitation`. After the
   install, the firewall accepts SSH only from these networks, and not over
   IPv6.

   When a step fails, the command prints the cause on one line, and the next
   line names the step. Correct the cause and run the same command again.

   After a complete installation, the host service of the worker reports the
   installed invitation. Tell the operator that the installation is complete.
   The operator then activates the worker.

5. After the activation, your worker receives peer changes automatically. You
   can take it offline and bring it back without another invitation.
   Check `systemctl status cuenca-topology.timer` and
   `journalctl -u cuenca-topology.service` if updates stop.

`--auto-peers` accepts the operator's public signing key in the invitation.
With this key, the operator can add or remove WireGuard peers and authorize new
heads to run builds on your machine. A root service checks the signature and
applies the network settings. It keeps your SSH settings, private keys and local
administrator identity. An offline worker keeps its old permissions until
it reconnects. If you lose the connection to the controller itself, ask the
operator for a fresh invitation.

## See what the worker does

```sh
systemctl list-units 'cuenca*' 'wg-quick@cuenca*'
systemctl status cuenca-host.service cuenca.slice
journalctl -u cuenca-host.service
```

`systemctl status cuenca.slice` shows the CPU time and the memory of all build
processes. The host service reports its build workers and its free space. As
root, ask it with the key of the machine:

```sh
sudo python3 -c 'import json, sys; sys.path.insert(0, "/opt/cuenca/deployment/host"); import hostapi
print(json.dumps(hostapi.call(json.load(open("/etc/cuenca/config.json")), "GET", "observation/status"), indent=1))'
```

Disk use:

```sh
ls -lh /var/lib/cuenca-data.img   # the data image, reserved in full
df -h /var/lib/cuenca             # the use inside the data image
du -sh /opt/cuenca/software       # the runtime and the toolchains
```

## Pause the worker

```sh
systemctl stop cuenca-host.service
```

This command stops the host service and all build processes on the machine.
The builds that use the machine continue on the other workers. The cluster
cannot reach the host service and gives the machine no work. To continue, run
`systemctl start cuenca-host.service`. A restart of the machine also starts
the host service again. Tell the operator before a long pause.

## Leave the cluster

Tell the operator first. The operator removes the worker from the cluster.
Then run:

```sh
cuenca worker remove
```

The command stops the units and removes them. It also removes the user and the
group `cuenca-runtime`, the firewall table, the WireGuard interface with its
configuration and key, `/opt/cuenca` (also the tools), `/etc/cuenca`,
`/etc/cuenca-worker`, the AppArmor profile and the data image. It prints each
item that it removes. A second run removes nothing. The command acts only when
`/etc/cuenca-worker` exists, and it refuses a control node. It keeps the
packages.

After `remove`, the machine has no inbound firewall from Cuenca, and
`nftables.service` stays disabled. Restore your own firewall, for example with
`systemctl enable --now nftables.service` and your own rules.

To change the CPUs, the memory, the slots or the data image, leave the cluster
and make a new request.

## Trust

Root on your machine runs only the code that you install:

- The tools release runs as root during `request`, `install` and `remove`. It
  is the release whose SHA-256 you checked in step 1. The installer refuses an
  invitation that names another tools release.
- The invitation is JSON data. The installer runs no file, script or command
  from it.
- After the install, root runs only the files that the install put in
  `/opt/cuenca/deployment/host` and `/etc/systemd/system`: a check before each
  start of the host service, the units of the data image and its balance
  timer, the firewall and WireGuard. Root does not run a file of
  `/opt/cuenca/software`.

The operator's code runs as the build user (UID 10001, `cuenca-runtime`):

- The host service, the build workers, the projects' Lake configuration and
  the dependency preparation run as this user, with network access.
- The compilers run in a Bubblewrap sandbox without network.
- The user has a locked password and no capabilities. Its group has no other
  member, so it cannot use Docker. Its units have `NoNewPrivileges`, a
  read-only system (`ProtectSystem=strict`) and an empty `/home` and `/root`.
  They write only to the data image, to `/opt/cuenca/software` and to
  temporary folders.
- The user can read the key of the host service in `/etc/cuenca/identity`.

The boundary of UID 10001 protects root and your other files. It does not
protect the software folder: a program that leaves the sandbox as UID 10001
can change the runtime and the toolchains, and the change stays. A flaw in
the Linux kernel can break the boundary. Keep the kernel up to date.

Only your root can:

- install the worker, and install a new invitation;
- change a root-installed file. When a release of the cluster changes such a
  file, the worker leaves service until you install a new invitation;
- remove the worker.

The invitation and subsequent signed updates specify which callers the host
service accepts. Each caller has one role.

- The cluster's controller chooses the software of the worker. It sends an
  update pin: the URL and the SHA-256 of a runtime archive, and a set of
  toolchains. The build user downloads them, checks the SHA-256 and runs the
  new runtime. The operator can therefore run any program as UID 10001 at any
  time.
  The controller can deliver network updates signed by the operator. It has no
  signing key.
- The cluster's heads start build workers on the machine.
- The cache service takes build outputs from the machine.
- The observer only reads the status.

Each call uses mutual TLS 1.3 with a hybrid post-quantum key exchange.

The firewall accepts this inbound traffic and drops all other inbound traffic:

- the loopback interface, and the replies of connections that the machine
  opened;
- ICMP and ICMPv6;
- DHCP replies (UDP from port 67 to port 68);
- SSH from the networks of `--ssh-cidr`, on your SSH port;
- WireGuard (UDP port 51820) from the cluster machines;
- on the WireGuard interface, TCP port 8090 (the host service) and ports
  32768-60999 (the build workers) from the cluster machines. These include the
  machines of other machine owners.
