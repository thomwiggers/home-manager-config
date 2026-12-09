# ssh. The old ~/.ssh/config was age-encrypted as a whole. The generic part
# is native here; host blocks that identify machines (addresses, ports,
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
# doesn't know, even in a Host block that doesn't match or an Include. Not
# every ssh is the Nix one: the Rex app's server on macOS gets launchd's PATH
# and runs /usr/bin/ssh. So activation writes ~/.ssh/config.algorithms with
# only the names every ssh here (Nix and /usr/bin) supports, in this order,
# and `Host *` includes it. A newer system ssh needs a switch to pick up
# more names (hm-update runs daily).
{ lib, pkgs, ... }:
let
  # PQ hybrids, then P-384, then the rest.
  kexAlgs = [
    "mlkem768x25519-sha256"
    "mlkem768nistp256-sha256"
    "sntrup761x25519-sha512"
    "sntrup761x25519-sha512@openssh.com"
    "ecdh-sha2-nistp384"
    "curve25519-sha256"
    "curve25519-sha256@libssh.org"
    "ecdh-sha2-nistp256"
    "ecdh-sha2-nistp521"
    "diffie-hellman-group-exchange-sha256"
    "diffie-hellman-group16-sha512"
    "diffie-hellman-group18-sha512"
    "diffie-hellman-group14-sha256"
  ];

  # Based on openbsd/src 1bccee5 (myproposal.h 1.84): ML-DSA-44 + Ed25519
  # hybrid first, then ECDSA P-384. Unlike upstream, plain ssh-ed25519 also
  # comes after P-384. ML-DSA under both its upstream names and the
  # @openssh.com ones that macOS's OpenSSH 10.5 knows; the filter keeps
  # whichever the ssh here supports.
  sigAlgs = [
    "ssh-mldsa44-ed25519-cert"
    "ssh-mldsa44-ed25519-cert-v01@openssh.com"
    "ecdsa-sha2-nistp384-cert-v01@openssh.com"
    "ssh-ed25519-cert-v01@openssh.com"
    "ecdsa-sha2-nistp256-cert-v01@openssh.com"
    "ecdsa-sha2-nistp521-cert-v01@openssh.com"
    "sk-ssh-ed25519-cert-v01@openssh.com"
    "sk-ecdsa-sha2-nistp256-cert-v01@openssh.com"
    "webauthn-sk-ecdsa-sha2-nistp256-cert-v01@openssh.com"
    "rsa-sha2-512-cert-v01@openssh.com"
    "rsa-sha2-256-cert-v01@openssh.com"
    "ssh-mldsa44-ed25519"
    "ssh-mldsa44-ed25519@openssh.com"
    "ecdsa-sha2-nistp384"
    "ssh-ed25519"
    "ecdsa-sha2-nistp256"
    "ecdsa-sha2-nistp521"
    "sk-ssh-ed25519@openssh.com"
    "sk-ecdsa-sha2-nistp256@openssh.com"
    "webauthn-sk-ecdsa-sha2-nistp256@openssh.com"
    "rsa-sha2-512"
    "rsa-sha2-256"
  ];

  # Keyword, `ssh -Q` query, names.
  algorithms = [
    [ "KexAlgorithms" "kex" kexAlgs ]
    [ "HostKeyAlgorithms" "key-sig" sigAlgs ]
    [ "PubkeyAcceptedAlgorithms" "key-sig" sigAlgs ]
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
        ControlPersist = "yes";
        ControlPath = "~/.ssh/sockets/%C";
        TCPKeepAlive = "yes";
        ServerAliveInterval = 20;
        # KexAlgorithms, HostKeyAlgorithms, PubkeyAcceptedAlgorithms; see
        # the top. In Host * so config.private can override per host.
        Include = "config.algorithms";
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
      };
    };
  };

  # ControlPath directory; must be a real 0700 dir.
  home.activation.sshSocketsDir = lib.hm.dag.entryAfter [ "writeBoundary" ] ''
    run mkdir -p "$HOME/.ssh/sockets"
    run chmod 700 "$HOME/.ssh" "$HOME/.ssh/sockets"
  '';

  home.activation.sshAlgorithms = lib.hm.dag.entryAfter [ "sshSocketsDir" ] ''
    # Prints the names in $2.. that every ssh here lists for `ssh -Q $1`,
    # comma-separated, in order.
    sshSupported() {
      local query=$1 ssh known name kept
      shift
      local names=("$@")
      for ssh in ${lib.getExe' pkgs.openssh "ssh"} /usr/bin/ssh; do
        [[ -x $ssh ]] || continue
        known=$("$ssh" -Q "$query") || continue
        kept=()
        for name in "''${names[@]}"; do
          grep -qxF -- "$name" <<<"$known" && kept+=("$name")
        done
        names=("''${kept[@]}")
      done
      (IFS=,; printf '%s' "''${names[*]}")
    }

    sshAlgs=$(
      echo "# Written by Home Manager activation (modules/ssh.nix)."
      ${lib.concatMapStrings (
        a:
        let
          keyword = builtins.elemAt a 0;
          query = builtins.elemAt a 1;
          names = builtins.elemAt a 2;
        in
        ''
          list=$(sshSupported ${query} ${lib.escapeShellArgs names})
          [[ -n $list ]] && echo "${keyword} $list"
        ''
      ) algorithms}
      true
    )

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
    unset -f sshSupported
    unset sshAlgs sshAlgsFile list
  '';
}
