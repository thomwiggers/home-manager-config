# Weekly garbage collection: a systemd user timer on Linux, a launchd agent on
# macOS. Deletes this user's profile generations (Home Manager's included)
# older than 30 days, then every store path nothing refers to any more.
#
# Not Home Manager's nix.gc: its launchd agent passes `options` as a single
# argument, which nix-collect-garbage rejects:
# https://github.com/nix-community/home-manager/issues/7211 (open 2026-12).
# Once that is fixed, nix.gc can replace this on every role but chroot, where
# its systemd unit can't start (/nix exists only inside nix-user-chroot).
{
  config,
  lib,
  pkgs,
  ...
}:
let
  home = config.home.homeDirectory;

  # The installed Nix: in the user's profile for single-user installs, else
  # in the default profile.
  path = lib.concatStringsSep ":" [
    "${config.home.profileDirectory}/bin"
    "/nix/var/nix/profiles/default/bin"
    "/usr/bin"
    "/bin"
  ];

  gc = "exec nix-collect-garbage --delete-older-than 30d";

  # The chroot role has /nix only inside nix-user-chroot.
  command =
    if config.thom.autoUpdate.nixUserChroot then
      [
        "${home}/.local/bin/nix-user-chroot"
        "${home}/.nix"
        "/bin/sh"
        "-c"
        # No $ here: systemd would expand it in ExecStart.
        ". ${home}/.nix-profile/etc/profile.d/nix.sh && ${gc}"
      ]
    else
      # Through sh, as systemd doesn't look commands up in Environment's PATH.
      [
        "/bin/sh"
        "-c"
        gc
      ];
in
{
  config = lib.mkMerge [
    (lib.mkIf pkgs.stdenv.hostPlatform.isLinux {
      systemd.user.services.nix-gc = {
        Unit.Description = "Delete old generations and collect Nix garbage";
        Service = {
          Type = "oneshot";
          Environment = [ "PATH=${path}" ];
          ExecStart = lib.escapeShellArgs command;
        };
      };
      systemd.user.timers.nix-gc = {
        Unit.Description = "Weekly Nix garbage collection";
        Timer = {
          # After hm-update (04:00 plus up to 1h).
          OnCalendar = "Sun 06:00";
          RandomizedDelaySec = "1h";
          Persistent = true;
        };
        Install.WantedBy = [ "timers.target" ];
      };
    })

    (lib.mkIf pkgs.stdenv.hostPlatform.isDarwin {
      # Missed runs (asleep at 06:00) fire on wake.
      launchd.agents.nix-gc = {
        enable = true;
        config = {
          ProgramArguments = command;
          StartCalendarInterval = [
            {
              Weekday = 0;
              Hour = 6;
              Minute = 0;
            }
          ];
          EnvironmentVariables.PATH = path;
          ProcessType = "Background";
          LowPriorityIO = true;
          StandardOutPath = "${home}/Library/Logs/nix-gc.log";
          StandardErrorPath = "${home}/Library/Logs/nix-gc.log";
        };
      };
    })
  ];
}
