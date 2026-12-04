# CLI tools, formerly .chezmoidata.toml's Homebrew lists. git, tmux, zsh,
# starship, gh and gpg come from their programs.* modules.
{ lib, pkgs, ... }:
let
  inherit (pkgs.stdenv.hostPlatform) isDarwin isLinux;

  # Homebrew's gnu-sed only provided `gsed`; keep BSD sed as `sed` on macOS.
  gsed = pkgs.runCommand "gsed" { } ''
    mkdir -p $out/bin
    ln -s ${lib.getExe pkgs.gnused} $out/bin/gsed
  '';
in
{
  home.packages =
    with pkgs;
    [
      age
      bat
      curl
      dust
      jq
      htop
      neovim
      # LazyVim's lang.nix extra, with nixd instead of nil (see neovim.nix):
      # language server, formatter and linter.
      nixd
      nixfmt
      openssh
      python3
      ripgrep
      statix
      uv
      vivid
      wget
      xz
      zstd
    ]
    ++ lib.optionals isDarwin [
      container
      gsed
      # Shadows BSD tar, as Homebrew's gnu-tar libexec/bin on PATH did.
      gnutar
    ]
    ++ lib.optionals isLinux [
      # Claude Code's sandbox; were sudo-installed distro packages.
      bubblewrap
      socat
      # nvim-treesitter compiles parsers not in neovim.nix; macOS has cc
      # from the Xcode CLT.
      gcc
    ];
}
