# devboxd

A small web service, reachable only on the tailnet, that creates Incus
containers on one of several Incus hosts and provisions them with:

- Tailscale, logged in with a fresh single-use, pre-authorized, tagged auth
  key minted through an OAuth client (optionally with Tailscale SSH);
- Nix and this repository's Home Manager configuration
  (`bootstrap.sh` with `THOM_NO_SECRETS=1`);
- Claude Code (native installer), logged in with a `claude setup-token`
  token through the existing `/run/user/$UID/claude-oauth-token` convention
  (`modules/zsh.nix`, `modules/claude.nix`);
- `gh` and git, with GitHub App installation tokens that cover only the
  repositories given for that container and expire after an hour,
  refreshed every 20 minutes from devboxd.

## Security model

- **Access control.** devboxd joins the tailnet with tsnet and listens only
  there. Every request is checked with `WhoIs`: the peer must be an
  untagged node owned by one of `allowed_users`. Tagged nodes, including
  the containers themselves, are refused. The `Host` header must be one of
  devboxd's own names or addresses (DNS rebinding), and Go's
  `CrossOriginProtection` rejects cross-site browser POSTs (the tailnet
  identity would otherwise act as an ambient credential).
- **GitHub.** No GitHub credential lives in a container for more than an
  hour. devboxd holds the App's private key and mints an installation
  token per request, restricted to the container's repositories (one
  owner) and to `github.permissions`; GitHub enforces both. The one
  endpoint containers may call, `POST /v1/github-token`, requires all of:
  a node with one of `tailscale.tags`; the container's secret (random,
  root-only in `/var/lib/devbox`, its SHA-256 in the instance config), so
  sandboxed processes in the container can't ask; and a source address
  that Incus sees on that container's `tailscale0`, so a copied secret
  is useless elsewhere. Deleting the container stops new tokens.
- **Secrets.** Configuration only holds paths; files are read per request.
  The Tailscale key, devboxd secret and Claude token are pushed into the
  stopped container as root-only files in `/var/lib/devbox` before first
  boot, so they never land in the instance's `cloud-init.user-data`
  (`incus config show`). The auth key is deleted after use; the Claude
  token stays root-only there and is copied into the user's runtime
  directory whenever it is created.
- The container user has passwordless sudo (bootstrap.sh needs it), so
  "root-only" protects against Claude Code's sandbox, not the user. Every
  container gets the same Claude token.
- devboxd only lists and deletes containers it created
  (`user.devboxd.managed=true`).

## Setup

### Tailscale

Policy (adjust the login name):

```jsonc
"tagOwners": {
  "tag:devboxd": ["autogroup:admin"],
  "tag:devbox":  ["autogroup:admin", "tag:devboxd"],
},
"grants": [
  { "src": ["thomwiggers@github"], "dst": ["tag:devboxd", "tag:devbox"], "ip": ["*"] },
  // GitHub token refresh (use 443 with "https": true, 80 without).
  { "src": ["tag:devbox"], "dst": ["tag:devboxd"], "ip": ["tcp:443"] },
],
"ssh": [
  { "action": "accept", "src": ["thomwiggers@github"], "dst": ["tag:devbox"], "users": ["thom"] },
],
```

Create an OAuth client (admin console → Settings → Trust credentials) with
the **Auth Keys** write scope for `tag:devbox` and `tag:devboxd`, and
**Devices Core** write if `delete_devices` is on (removes a container's
node when the container is deleted).

devboxd itself joins on first start with that client (`service_tags`), or
with `TS_AUTHKEY` if set. Enable HTTPS in the tailnet for `"https": true`.

### Incus hosts

A profile per host, e.g. `devbox`, with the network, root disk and
limits, plus what Tailscale and Claude Code's sandbox need in an
unprivileged container:

```bash
incus profile create devbox
```

```bash
incus profile set devbox security.nesting=true
```

```bash
incus profile device add devbox tun unix-char source=/dev/net/tun path=/dev/net/tun
```

(plus `eth0` and `root` devices, or `incus profile copy default devbox`
first). For each host, trust devboxd's client certificate, ideally
restricted to a project:

```bash
incus config trust add-certificate devboxd.crt --restricted --projects devbox
```

Generate the certificate with e.g.
`openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-384 -nodes -days 3650 -subj /CN=devboxd -keyout client.key -out client.crt`.
`server_cert` is the host's `/var/lib/incus/server.crt`. A local host can
use `unix:///var/lib/incus/unix.socket` instead, which gives full admin
access (the service then needs `SupplementaryGroups=incus-admin`).

The default image is `ubuntu/24.04/cloud` from images.linuxcontainers.org;
it must be a `cloud` variant (with cloud-init) and run systemd.

### GitHub App

Create a private GitHub App (Settings → Developer settings → GitHub Apps):
no webhook, the repository permissions you want containers to be able to
get (e.g. Contents, Pull requests, Issues: read and write; Workflows if
they should push workflow changes), installable only on your account.
Install it on the account (all or selected repositories) and on any
organization whose repositories containers should reach. Generate a
private key; `app_id` is the App ID or client ID. `github.permissions` is
what every container token gets, at most what the App has.

Trade-offs of installation tokens:

- They act as the App (`<app>[bot]`): pull requests and comments made with
  `gh` show the bot as author. Commits keep the git author.
- Endpoints about the user (`gh auth status`, `/user`, gists,
  notifications) don't work with them.
- One owner per container (one installation per token).

### Claude Code

`claude setup-token`.

### Running

`nix build .#devboxd`, then for instance:

```ini
[Service]
ExecStart=/path/to/devboxd -config /etc/devboxd/config.json
DynamicUser=yes
StateDirectory=devboxd
LoadCredential=ts-oauth-secret:/etc/devboxd/ts-oauth-secret
LoadCredential=github-app.pem:/etc/devboxd/github-app.pem
LoadCredential=claude-token:/etc/devboxd/claude-token
```

See `example.config.json`; `devboxd -config … -print-user-data` shows the
cloud-init document a container gets.

## Use

Open `https://devboxd.<tailnet>.ts.net/`, pick a host and a name, list
the GitHub repositories (`owner/a, owner/b`; empty for none), Create.
devboxd checks right away that it can mint a token for them.
The name is the container's and the tailnet hostname, unique across hosts.
The page shows provisioning progress (`/var/lib/devbox/status` in the
container; output in `/var/log/cloud-init-output.log`). Tailscale comes up
first; Nix and Home Manager take several minutes.

JSON API, same access rules:

```bash
curl https://devboxd.example.ts.net/api/instances
```

```bash
curl -X POST -H 'Content-Type: application/json' -d '{"host":"nuc","name":"scratch","repos":"thomwiggers/foo"}' https://devboxd.example.ts.net/api/instances
```

```bash
curl -X DELETE https://devboxd.example.ts.net/api/instances/nuc/scratch
```

## Not tested

Unit tests cover config validation, the rendered user-data (including
shellcheck of the scripts), the access checks of both the UI and the token
endpoint, and minting against a fake GitHub API. `devbox-gh-token` was run
against a fake devboxd, and gh 2.105 reads the hosts.yml it writes (also
as git's credential helper). Creating a
container against a real Incus host and tailnet has not been run yet.
