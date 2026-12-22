# CLAUDE.md

Thom's dotfiles: a Nix flake with standalone Home Manager, checked out at
`~/.config/home-manager` (where `home-manager` looks; `bootstrap.sh` clones
it there). `README.md` covers setup, updating and secrets.

## Git

Work on a feature branch and open a PR; stage specific files.

## Layout

| Path | Purpose |
| --- | --- |
| `flake.nix` | `roles` (darwin, linux, linux-arm, chroot) × `users` (thom, thomwiggers) → `homeConfigurations."<user>@<role>"`; `machines/` adds `<user>@<hostname>` aliases; `hm-update` falls back to the platform's role for unregistered hosts |
| `home.nix` | module imports (per-role modules are in `roles` in `flake.nix`) |
| `modules/*.nix` | one module per program |
| `files/` | static files, linked by `modules/files.nix` |
| `secrets/*.age` | age-encrypted files; targets in `modules/secret-files.nix` (the `drop` token's in `modules/drop.nix`), decrypted at activation by `modules/secrets.nix` |
| `machines/<hostname -s>` | the machine's role; written and committed by `bootstrap.sh` |
| `bootstrap.sh [role]` (or `curl … | sh`) | Nix (or nix-user-chroot for `chroot`), the Cachix binary cache (multi-user installs), age key, clone to `~/.config/home-manager`, switch, register machine, login shell |
| `secrets/recipient.txt` | age recipient for new secrets |
| `key.txt.age` | passphrase-encrypted age identity, decrypted by `bootstrap.sh` |

## Commands

- `nix build '.#homeConfigurations."thom@linux".activationPackage'` - build without activating (never `switch` from a session)
- `nix flake check` - builds every role native to this machine
- `nix fmt` - format with nixfmt-tree
- Add `--extra-experimental-features 'nix-command flakes'` if Nix complains; nix needs the daemon socket, so run it outside the Bash sandbox if blocked
- Quote flake refs in zsh: `'.#thom@darwin'` (EXTENDED_GLOB makes `#` a glob)

## Gotchas

- Flakes only see git-tracked files: `git add` new files before building.
- The repo is public and the Nix store world-readable: secrets go in
  `secrets/*.age` (`age -a -r $(cat secrets/recipient.txt)`),
  never in Nix. Don't decrypt secrets in a session.
- SSH: host blocks that identify machines (addresses, ports, users) live in
  `secrets/ssh_config_private.age` (Included), never in `programs.ssh`. Home
  Manager writes `Host *` last.
- `chroot` role: `/nix` exists only inside nix-user-chroot.
