# ssh. Only the generic part is here; host blocks that identify machines (addresses, ports,
# users) stay in secrets/ssh_config_private.age, decrypted to
# ~/.ssh/config.private by secrets.nix and pulled in with Include. This repo
# is public and the store is world-readable, so keep it that way.
#
# Rendered order: global options, `Include config.private` (its Host blocks
# set nothing the blocks below do), the specific blocks, then `Host *` last
# (Home Manager always writes the "*" block last). ssh takes the first value
# it sees, so specific blocks must come before the defaults.
#
# Algorithm lists: ssh rejects the whole config on one algorithm name it
# doesn't know, even in a Host block that doesn't match or an Include; only
# `-` (removal) lists go unchecked. Not every ssh is the Nix one: the Rex
# app's server on macOS gets launchd's PATH and runs /usr/bin/ssh (OpenSSH
# 10.5 has ssh-mldsa44-ed25519@openssh.com, a different algorithm from
# 10.6's ssh-mldsa44-ed25519).
#  - Signatures: each ssh's own default, minus standalone 256-bit ECC, so
#    ML-DSA (an Ed25519 hybrid) is used wherever that ssh has it.
#  - Kex: our order. Activation writes ~/.ssh/config.algorithms with the
#    names every ssh here (Nix and /usr/bin) supports, and `Host *` includes
#    it. A newer system ssh needs a switch to pick up more names (hm-update
#    runs daily).
{ lib, pkgs, ... }:
let
  # PQ hybrids, then P-384, then the rest. No standalone 256-bit ECC
  # (X25519, P-256); in a hybrid it's fine.
  kexAlgs = [
    "mlkem768x25519-sha256"
    "mlkem768nistp256-sha256"
    "sntrup761x25519-sha512"
    "sntrup761x25519-sha512@openssh.com"
    "ecdh-sha2-nistp384"
    "ecdh-sha2-nistp521"
    "diffie-hellman-group-exchange-sha256"
    "diffie-hellman-group16-sha512"
    "diffie-hellman-group18-sha512"
    "diffie-hellman-group14-sha256"
  ];
in
{
  programs.ssh = {
    enable = true;
    # Use the system ssh (keeps macOS keychain/SK provider support).
    package = null;
    enableDefaultConfig = false;
    includes = [ "config.private" ];

    # Written before any Host block.
    extraOptionOverrides = {
      CanonicalizeHostname = "yes";
      CanonicalDomains = "incus ide-nessie.ts.net";
      # For tab completion.
      HashKnownHosts = "no";
      # WarnWeakCrypto is OpenSSH >= 10.1; older ssh would reject
      # config.private. Must precede the Include.
      IgnoreUnknown = "WarnWeakCrypto";
    };

    settings = {
      "*" = {
        AddKeysToAgent = "yes";
        ControlMaster = "auto";
        ControlPersist = "4h";
        ControlPath = "~/.ssh/sockets/%C";
        TCPKeepAlive = "yes";
        ServerAliveInterval = 20;
        # TOFU: add unknown host keys, still refuse changed ones.
        StrictHostKeyChecking = "accept-new";
        # In Host * so config.private can override per host; see the top.
        Include = "config.algorithms";
        # No standalone 256-bit ECC host keys (P-256, Ed25519). Not
        # -*ed25519*: that would take ssh-mldsa44-ed25519 as well.
        HostKeyAlgorithms = "-*nistp256*,ssh-ed25519*,sk-ssh-ed25519*";
        # No P-256 for our own keys either, except security keys: the macOS
        # keychain SK provider (SSH_SK_PROVIDER) only makes P-256 keys.
        PubkeyAcceptedAlgorithms = "-ecdsa-sha2-nistp256*";
      };

      # No connection sharing for GitHub.
      "github.com" = {
        ControlPersist = "no";
        ControlMaster = "no";
      };

      # Ephemeral VMs reuse names with different host keys; network is the
      # trust boundary.
      ephemeral = {
        header = "Host *.ide-nessie.ts.net *.incus";
        StrictHostKeyChecking = "no";
        UserKnownHostsFile = "/dev/null";
        LogLevel = "ERROR";
      };

      devbox = {
        header = "Host *.devbox";
        User = "thom";
        StrictHostKeyChecking = "no";
        UserKnownHostsFile = "/dev/null";
        ServerAliveInterval = 15;
        ServerAliveCountMax = 4;
      };
    };
  };

  # ControlPath directory; must be a real 0700 dir.
  home.activation.sshSocketsDir = lib.hm.dag.entryAfter [ "writeBoundary" ] ''
    run mkdir -p "$HOME/.ssh/sockets"
    run chmod 700 "$HOME/.ssh" "$HOME/.ssh/sockets"
  '';

  home.activation.sshAlgorithms = lib.hm.dag.entryAfter [ "sshSocketsDir" ] ''
    # The names in kexAlgs that every ssh here lists in `ssh -Q kex`, in
    # order.
    kex=(${lib.escapeShellArgs kexAlgs})
    for ssh in ${lib.getExe' pkgs.openssh "ssh"} /usr/bin/ssh; do
      [[ -x $ssh ]] || continue
      known=$("$ssh" -Q kex) || continue
      kept=()
      for name in "''${kex[@]}"; do
        grep -qxF -- "$name" <<<"$known" && kept+=("$name")
      done
      kex=("''${kept[@]}")
    done

    sshAlgs="# Written by Home Manager activation (modules/ssh.nix)."
    if (( ''${#kex[@]} )); then
      sshAlgs+=$'\n'"KexAlgorithms $(IFS=,; echo "''${kex[*]}")"
    fi

    sshAlgsFile=$HOME/.ssh/config.algorithms
    if [[ $(cat "$sshAlgsFile" 2>/dev/null) != "$sshAlgs" ]]; then
      if [[ -v DRY_RUN ]]; then
        echo "would write $sshAlgsFile"
      else
        printf '%s\n' "$sshAlgs" > "$sshAlgsFile.tmp"
        chmod 644 "$sshAlgsFile.tmp"
        mv -f "$sshAlgsFile.tmp" "$sshAlgsFile"
      fi
    fi
    unset kex ssh known kept name sshAlgs sshAlgsFile
  '';
}
