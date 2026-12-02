# devboxd

A small web service, reachable only on the tailnet, to create and manage
Incus containers on several Incus hosts. Each container is provisioned with:

- Tailscale, logged in with a fresh single-use, pre-authorized, tagged auth
  key minted through an OAuth client (optionally with Tailscale SSH);
- Nix and this repository's Home Manager configuration
  (`bootstrap.sh` with `THOM_NO_SECRETS=1`);
- Claude Code (native installer), optionally signed in with a
  `claude setup-token` token through the existing
  `/run/user/$UID/claude-oauth-token` convention (`modules/zsh.nix`,
  `modules/claude.nix`);
- `gh` and git with GitHub App installation tokens that cover only the
  repositories and permissions chosen for that container, expire after an
  hour, and are refreshed every 20 minutes from devboxd.

## Web UI

- **Create**: name, host and profile, image, CPU/memory/disk limits,
  Tailscale SSH, Claude Code login, GitHub repositories (one owner) and a
  level per GitHub permission (up to `github.permissions`).
- **Per container** (`/c/<host>/<name>`): state, provisioning progress and
  log, tailnet node and addresses, GitHub scope and live tokens; start,
  stop, restart; change or remove GitHub access (revokes the tokens issued
  so far and makes the container fetch a new one); delete.
- **Delete** revokes every GitHub token devboxd issued to the container,
  deletes the container, and removes its node from the tailnet.

The same is available as JSON (same access rules):

```bash
curl https://devboxd.example.ts.net/api/instances
```

```bash
curl -X POST -H 'Content-Type: application/json' -d '{"host":"nuc","name":"scratch","cpu":"4","memory":"8GiB","github_repos":"thomwiggers/foo","github_permissions":{"contents":"write"}}' https://devboxd.example.ts.net/api/instances
```

```bash
curl -X POST https://devboxd.example.ts.net/api/instances/nuc/scratch/restart
```

```bash
curl -X POST -H 'Content-Type: application/json' -d '{"github_repos":""}' https://devboxd.example.ts.net/api/instances/nuc/scratch/github
```

```bash
curl -X DELETE https://devboxd.example.ts.net/api/instances/nuc/scratch
```

## Security model

- **Access control.** devboxd listens only on its host's tailnet
  addresses and asks the host's tailscaled (LocalAPI `whois`) who each peer
  is: the UI and API need an untagged node owned by one of
  `allowed_users`. Tagged nodes, the containers included, are refused. The
  `Host` header must be one of devboxd's own names or addresses (DNS
  rebinding), and Go's `CrossOriginProtection` rejects cross-site browser
  POSTs (the tailnet identity would otherwise act as an ambient
  credential).
- **Container identity.** Each container gets a random secret (root-only
  file, SHA-256 in the instance config) that names it. Right after
  `tailscale up` the container calls `POST /v1/register` with it; devboxd
  records the StableID of the node tailscaled reports for that connection.
  Deleting the container removes exactly that node (and only if it carries
  one of `tailscale.tags`), not one picked by a hostname the container
  controls.
- **GitHub.** devboxd holds the App's private key and mints an
  installation token per request, restricted to the container's
  repositories and permissions; GitHub enforces both. `POST
  /v1/github-token` requires a tagged node, the container's secret (so
  Claude Code's sandbox in the container can't ask) and the registered
  node (so a copied secret is useless elsewhere). Every token issued is
  recorded in `state_dir/github-tokens.json` (0600); a container keeps its
  two newest, older ones are revoked, and all are revoked when its access
  changes or it is deleted. Allowed owners and maximum permissions are
  re-checked on every refresh.
- **Secrets.** Configuration only holds paths, read when needed. The
  Tailscale key, devboxd secret and Claude token are pushed into the
  stopped container as root-only files in `/var/lib/devbox` before first
  boot, so they never land in the instance's `cloud-init.user-data`
  (`incus config show`). The auth key is deleted after use.
- The container user has passwordless sudo (bootstrap.sh needs it), so
  "root-only" protects against Claude Code's sandbox, not the user. Every
  container that opts in gets the same Claude token.
- devboxd only shows, changes and deletes containers it created
  (`user.devboxd.managed=true`).

## Setup

### devboxd's host

Install Tailscale from the OS packages and bring it up tagged, e.g.
`tailscale up --advertise-tags=tag:devboxd`. devboxd uses that tailscaled
through its socket (`tailscaled_socket`); it has no Tailscale code of its
own. With `"https": true` it fetches the node's certificate from tailscaled,
which needs HTTPS enabled in the tailnet and devboxd's user as the operator
(`tailscale set --operator=devboxd`) or `TS_PERMIT_CERT_UID` in tailscaled's
environment.

`nix build .#devboxd`, then for instance:

```ini
[Unit]
After=tailscaled.service
Wants=tailscaled.service

[Service]
ExecStart=/path/to/devboxd -config /etc/devboxd/config.json
User=devboxd
StateDirectory=devboxd
StateDirectoryMode=0700
AmbientCapabilities=CAP_NET_BIND_SERVICE
LoadCredential=ts-oauth-secret:/etc/devboxd/ts-oauth-secret
LoadCredential=github-app.pem:/etc/devboxd/github-app.pem
LoadCredential=claude-token:/etc/devboxd/claude-token
Restart=on-failure
```

Add `SupplementaryGroups=incus-admin` for a host reached through the local
Unix socket. See `example.config.json`; `devboxd -config … -print-user-data`
shows the cloud-init document a container gets.

### Tailscale

Policy (adjust the login name):

```jsonc
"tagOwners": {
  "tag:devboxd": ["autogroup:admin"],
  "tag:devbox":  ["autogroup:admin"],
},
"grants": [
  { "src": ["thomwiggers@github"], "dst": ["tag:devboxd", "tag:devbox"], "ip": ["*"] },
  // Registration and GitHub tokens (443 with "https": true, 80 without).
  { "src": ["tag:devbox"], "dst": ["tag:devboxd"], "ip": ["tcp:443"] },
],
"ssh": [
  { "action": "accept", "src": ["thomwiggers@github"], "dst": ["tag:devbox"], "users": ["thom"] },
],
```

Create an OAuth client (admin console → Settings → Trust credentials) with
the **Auth Keys** and **Devices Core** write scopes for `tag:devbox`.

### Incus hosts

Profiles offered per host (`profiles`, first is the default), each with
the network, root disk and limits, plus what Tailscale and Claude Code's
sandbox need in an unprivileged container:

```bash
incus profile copy default devbox
```

```bash
incus profile set devbox security.nesting=true
```

```bash
incus profile device add devbox tun unix-char source=/dev/net/tun path=/dev/net/tun
```

The disk size chosen in the UI overrides the profile's `root` device. For
each host, trust devboxd's client certificate, ideally restricted to a
project:

```bash
incus config trust add-certificate devboxd.crt --restricted --projects devbox
```

Generate the certificate with e.g.
`openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-384 -nodes -days 3650 -subj /CN=devboxd -keyout client.key -out client.crt`.
`server_cert` is the host's `/var/lib/incus/server.crt`.

Images (`images`, first is the default) must be `cloud` variants (with
cloud-init) that run systemd; the server defaults to
images.linuxcontainers.org.

### GitHub App

Create a private GitHub App (Settings → Developer settings → GitHub Apps):
no webhook, the repository permissions containers may get (e.g. Contents,
Pull requests, Issues: read and write; Workflows to push workflow changes),
installable only on your account. Install it on the account (all or
selected repositories) and on any organization whose repositories
containers should reach. Generate a private key; `app_id` is the App ID or
client ID. `github.permissions` is the most a container can be given, and
the UI's default.

Trade-offs of installation tokens:

- They act as the App (`<app>[bot]`): pull requests and comments made with
  `gh` show the bot as author. Commits keep the git author.
- Endpoints about the user (`gh auth status`, `/user`, gists,
  notifications) don't work with them.
- One owner per container (one installation per token).

### Claude Code

`claude setup-token`, into `claude.token_file`.

## Tests

Unit tests cover config validation, the rendered user-data (with
shellcheck of the scripts), both pages, the access checks of the UI and of
the container endpoints (registration, token issue and the node binding),
token bookkeeping and revocation, and deletion against fake GitHub and
Tailscale APIs. `devbox-gh-token` was run against a fake devboxd, and gh
2.105 reads the hosts.yml it writes (also as git's credential helper).
Creating a container against a real Incus host, tailnet and GitHub App has
not been run yet.
