# tmux. Ported from dot_tmux.conf. The module always writes its own option
# block, so every value it emits is pinned, mostly to tmux's built-in default
# (what the old config got by not setting it). All plugins were commented
# out; minimal-tmux-status is the only one now.
{ config, pkgs, ... }:
{
  programs.tmux = {
    enable = true;
    terminal = "xterm-256color";
    historyLimit = 50000;
    # tmux otherwise starts $SHELL, which is still bash when the login shell
    # wasn't switched (and always under nix-user-chroot, entered from bash).
    shell = "${config.home.profileDirectory}/bin/zsh";

    # Pinned tmux built-in defaults, except focusEvents.
    baseIndex = 0;
    clock24 = true;
    escapeTime = 10;
    # tmux picks vi keys when $EDITOR contains "vi" (EDITOR=nvim).
    keyMode = "vi";
    mouse = false;
    # Neovim's checkhealth asks for it (autoread, FocusGained).
    focusEvents = true;
    aggressiveResize = false;
    # Don't move the socket to $XDG_RUNTIME_DIR via TMUX_TMPDIR.
    secureSocket = false;

    # Status bar (powerline went with the chezmoi port). Colours are ANSI
    # names, not hex, so the bar follows Rex's light and dark palettes.
    plugins = [
      {
        plugin = pkgs.tmuxPlugins.minimal-tmux-status;
        extraConfig = ''
          set -g @minimal-tmux-bg "blue"
          set -g @minimal-tmux-fg "black"
          set -g @minimal-tmux-justify "left"
          set -g @minimal-tmux-status-right "#S | #h"
          # The default zoom icon is a Nerd Font glyph.
          set -g @minimal-tmux-expanded-icon " Z"
        '';
      }
    ];

    extraConfig = ''
      # Lets run-shell and friends find Nix-installed tools.
      # Doesn't appear to affect shell PATH.
      set-environment -g PATH "$HOME/.local/bin:${config.home.profileDirectory}/bin:/nix/var/nix/profiles/default/bin:/usr/local/bin:/bin:/usr/bin"

      set -g history-file ~/.tmux/tmux_history

      # resize to smallest _active_ window
      # incompatible with iterm2
      #setw -g aggressive-resize on

      set-option -g allow-passthrough on
      set-option -g set-titles on
      set-option -g set-titles-string '#T'
    '';
  };
}
