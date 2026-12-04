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
{ lib, ... }:
let
  # Based on openbsd/src 1bccee5 (myproposal.h 1.84): ML-DSA-44 + Ed25519
  # hybrid first, then ECDSA P-384. Unlike upstream, plain ssh-ed25519 also
  # comes after P-384.
  sigAlgs = lib.concatStringsSep "," [
    "ssh-mldsa44-ed25519-cert"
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
        # PQ hybrids, then P-384, then the rest. Names need OpenSSH >= 10.6
        # (openssh in packages.nix); older ssh rejects the whole file.
        # In Host * so config.private can override per host.
        KexAlgorithms = lib.concatStringsSep "," [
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
        HostKeyAlgorithms = sigAlgs;
        PubkeyAcceptedAlgorithms = sigAlgs;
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
}
