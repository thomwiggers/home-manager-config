{
  description = "Thom's Home Manager configuration";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    home-manager = {
      url = "github:nix-community/home-manager";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # devbox launcher (darwin only)
    thom-container = {
      url = "github:thomwiggers/thom-container";
      flake = false;
    };
    # Prebuilt Rex and its Home Manager module (preview channel); the lock
    # file pins the release, `nix flake update rex` moves it.
    rex = {
      url = "https://pkgs.superlogical.com/rex/nix/preview.tar.gz";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      nixpkgs,
      home-manager,
      ...
    }@inputs:
    let
      # One configuration per role: hosts differ only by OS/arch and by how
      # Nix is installed. Modules branch on the platform themselves.
      roles = {
        # The Macs.
        darwin = {
          system = "aarch64-darwin";
          modules = [ ];
        };
        # x86_64 Linux with a system-wide (daemon) Nix install: Incus/LXC
        # containers (e.g. `development`) and VMs alike.
        linux = {
          system = "x86_64-linux";
          modules = [ ./modules/linux.nix ];
        };
        # aarch64 Linux, e.g. devbox (thom-container) under Apple's container.
        linux-arm = {
          system = "aarch64-linux";
          modules = [ ./modules/linux.nix ];
        };
        # x86_64 Linux without root: Nix runs inside nix-user-chroot with
        # ~/.nix bind-mounted on /nix (see bootstrap.sh).
        chroot = {
          system = "x86_64-linux";
          modules = [
            ./modules/linux.nix
            { thom.autoUpdate.nixUserChroot = true; }
          ];
        };
      };

      # Account names in use; every role is offered for each of them.
      users = [
        "thom"
        "thomwiggers"
      ];

      mkHome =
        user: role:
        home-manager.lib.homeManagerConfiguration {
          pkgs = nixpkgs.legacyPackages.${role.system};
          extraSpecialArgs = { inherit inputs; };
          modules = role.modules ++ [
            ./home.nix
            (
              { pkgs, ... }:
              {
                home.username = user;
                home.homeDirectory =
                  if pkgs.stdenv.hostPlatform.isDarwin then "/Users/${user}" else "/home/${user}";
              }
            )
          ];
        };

      # [ { name = "<user>@<role>"; value = { user; role; }; } ... ]
      configs = nixpkgs.lib.concatMap (
        user:
        nixpkgs.lib.mapAttrsToList (
          name: role: nixpkgs.lib.nameValuePair "${user}@${name}" { inherit user role; }
        ) roles
      ) users;

      # Machines registered by bootstrap.sh: machines/<hostname -s> holds the
      # role name. `home-manager switch` without --flake picks
      # <user>@<hostname>, so these alias the role configurations.
      machines =
        nixpkgs.lib.mapAttrs
          (
            host: _:
            let
              role = nixpkgs.lib.trim (builtins.readFile (./machines + "/${host}"));
            in
            roles.${role} or (throw "machines/${host}: unknown role '${role}'")
          )
          (
            nixpkgs.lib.filterAttrs (_: type: type == "regular") (
              if builtins.pathExists ./machines then builtins.readDir ./machines else { }
            )
          );

      machineConfigs = nixpkgs.lib.concatMap (
        user:
        nixpkgs.lib.mapAttrsToList (
          host: role: nixpkgs.lib.nameValuePair "${user}@${host}" { inherit user role; }
        ) machines
      ) users;

      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs systems;
    in
    {
      homeConfigurations = nixpkgs.lib.mapAttrs (_: c: mkHome c.user c.role) (
        nixpkgs.lib.listToAttrs (machineConfigs ++ configs)
      );

      # `nix flake check` builds every role configuration native to the
      # checking machine (machine aliases would only repeat them).
      checks = forAllSystems (
        system:
        nixpkgs.lib.listToAttrs (
          map (c: {
            name = "home-" + nixpkgs.lib.replaceStrings [ "@" ] [ "-" ] c.name;
            value = (mkHome c.value.user c.value.role).activationPackage;
          }) (nixpkgs.lib.filter (c: c.value.role.system == system) configs)
        )
      );

      # Pinned Home Manager CLI, used by bootstrap.sh.
      packages = forAllSystems (system: {
        home-manager = home-manager.packages.${system}.home-manager;
        default = home-manager.packages.${system}.home-manager;
      });

      # `nix flake init -t dotfiles#devshell` (registry entry in
      # modules/flake-registry.nix).
      templates.devshell = {
        path = ./templates/devshell;
        description = "Minimal devShell for direnv's `use flake`";
        welcomeText = ''
          Add packages to `packages` in flake.nix. In a git repository, run
          `git add -N flake.nix .envrc` (flakes only see tracked files) and
          add `.direnv/` to .gitignore. Outside /project, run `direnv allow`.
        '';
      };

      formatter = forAllSystems (system: nixpkgs.legacyPackages.${system}.nixfmt-tree);
    };
}
