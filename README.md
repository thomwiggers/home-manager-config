# home-manager-config

Thom's dotfiles: a Nix flake with standalone
[Home Manager](https://github.com/nix-community/home-manager), checked out at
`~/.config/home-manager`. See `CLAUDE.md` for the layout and commands.

## New machine

    curl -fsSL https://raw.githubusercontent.com/thomwiggers/home-manager-config/main/bootstrap.sh | sh

or `./bootstrap.sh [role]` from a checkout. Roles: `darwin`, `linux`,
`linux-arm` (picked by platform) and `chroot` (Linux without root; Nix in
`~/.nix` under nix-user-chroot, must be given). Bootstrap installs Nix,
decrypts the age identity from `key.txt.age` (asks its passphrase), clones
to `~/.config/home-manager`, switches, registers the machine in
`machines/<hostname -s>` (push that commit) and sets zsh as login shell.

Unattended, without secrets (cloud-init): pipe to `THOM_NO_SECRETS=1 sh`.
The machine is then not registered and activation skips the secrets.

## Updating

`hm-update` pulls (`--ff-only`) and switches; it runs daily (systemd timer
or launchd agent) and reports registered machines to healthchecks.io. It
refuses to switch a dirty or unpushed checkout; test local changes with
`home-manager switch --flake '~/.config/home-manager#<user>@<role>' -b hm-bak`.

Tools that edit their own config (`gh config set`, gpg) fail on the
read-only store files: change those here instead.

## Secrets

    age -a -r "$(cat secrets/recipient.txt)" -o secrets/<name>.age <file>

then add a target in `modules/secret-files.nix`. Never put secrets in Nix:
the repository is public and the store world-readable.

## Migrating from chezmoi

On a machine still on chezmoi: `git -C ~/.local/share/chezmoi pull`, then
`~/.local/share/chezmoi/bootstrap.sh [role]`. It reuses
`~/.config/chezmoi/key.txt`, and files Home Manager takes over are kept as
`*.hm-bak`. Check a new shell, then `chezmoi purge` and remove
`~/.gitignore`, `~/.gitattributes`, `~/.zsh/zsh-defer/` and
`~/.config/chezmoi/`.
