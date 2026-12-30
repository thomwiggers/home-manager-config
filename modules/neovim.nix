# Prebuilt tree-sitter parsers from the binary cache, so a fresh machine
# doesn't compile LazyVim's ensure_installed list. They go where
# nvim-treesitter's own installer puts them (stdpath("data")/site), and
# nvim-treesitter itself is pinned to the nixpkgs build so the queries match
# the parsers. Languages not listed here still install (and compile) with
# :TSInstall.
{
  config,
  inputs,
  lib,
  pkgs,
  ...
}:
let
  treesitter = pkgs.vimPlugins.nvim-treesitter;

  # lazy.nvim runs :helptags on a local plugin's doc/ after every sync, which
  # fails in the read-only store. Give it the plugin without doc/; the docs
  # and the tags nixpkgs built for them go in stdpath("data")/site/doc.
  treesitterNoDoc = pkgs.runCommand "nvim-treesitter-no-doc" { } ''
    mkdir $out
    for f in ${treesitter}/*; do
      [[ $(basename "$f") == doc ]] || ln -s "$f" $out/
    done
  '';

  # The flake role whose options nixd should complete, by platform as in
  # hm-update's fallback (chroot shares linux's options).
  role =
    with pkgs.stdenv.hostPlatform;
    if isDarwin then
      "darwin"
    else if isAarch64 then
      "linux-arm"
    else
      "linux";

  # LazyVim's default ensure_installed, plus its lang.nix extra.
  languages = [
    "bash"
    "c"
    "diff"
    "html"
    "javascript"
    "jsdoc"
    "json"
    "lua"
    "luadoc"
    "luap"
    "markdown"
    "markdown_inline"
    "printf"
    "python"
    "query"
    "regex"
    "toml"
    "tsx"
    "typescript"
    "vim"
    "vimdoc"
    "xml"
    "yaml"
    "nix"
  ];

  # :TSUpdate reinstalls a parser whose parser-info/<lang>.revision differs
  # from parsers.lua, so record the revisions this nvim-treesitter expects.
  revisions = pkgs.runCommand "nvim-treesitter-revisions" { nativeBuildInputs = [ pkgs.luajit ]; } ''
    mkdir $out
    luajit ${pkgs.writeText "revisions.lua" ''
      local parsers = dofile("${treesitter}/lua/nvim-treesitter/parsers.lua")
      for _, lang in ipairs(arg) do
        local f = assert(io.open(os.getenv("out") .. "/" .. lang .. ".revision", "w"))
        f:write(parsers[lang].install_info.revision)
        f:close()
      end
    ''} ${lib.escapeShellArgs languages}
  '';
in
{
  xdg.dataFile = {
    "nvim/site/doc".source = "${treesitter}/doc";
  }
  // lib.mergeAttrsList (
    map (lang: {
      "nvim/site/parser/${lang}.so".source = "${treesitter.grammarPlugins.${lang}}/parser/${lang}.so";
      "nvim/site/parser-info/${lang}.revision".source = "${revisions}/${lang}.revision";
      "nvim/site/queries/${lang}".source = "${treesitter}/runtime/queries/${lang}";
    }) languages
  );

  # nvim-treesitter's installer replaces the links with real files and
  # directories, and links queries into its lazy.nvim checkout (and did
  # before this module existed). They are build output, so remove them
  # rather than have checkLinkTargets refuse to clobber them. Our own links
  # point into the store.
  home.activation.nvimTreesitterUnlink = lib.hm.dag.entryBefore [ "checkLinkTargets" ] ''
    for f in ${
      lib.escapeShellArgs (
        lib.concatMap (lang: [
          "${config.xdg.dataHome}/nvim/site/parser/${lang}.so"
          "${config.xdg.dataHome}/nvim/site/parser-info/${lang}.revision"
          "${config.xdg.dataHome}/nvim/site/queries/${lang}"
        ]) languages
      )
    }; do
      if [[ -L $f && $(readlink "$f") != ${builtins.storeDir}/* ]] || [[ -e $f && ! -L $f ]]; then
        run rm -rf $VERBOSE_ARG "$f"
      fi
    done
  '';

  # vim.loader caches bytecode by path, size and mtime. Store files all have
  # the same mtime and a changed store hash keeps the size, so it would go on
  # loading the old nix.lua below, whose plugin path gets garbage collected.
  home.activation.nvimClearLuaCache =
    lib.hm.dag.entryBetween [ "nvimLazySync" ] [ "linkGeneration" ]
      ''
        run rm -rf $VERBOSE_ARG "${config.xdg.cacheHome}/nvim/luac"
      '';

  # build = false: LazyVim's build hook runs :TSUpdate, which would rebuild
  # the linked parsers.
  # nixd instead of LazyVim's nil: it completes package names from the
  # flake's nixpkgs input and Home Manager options from this checkout. nixd
  # comes from Nix (packages.nix), not Mason.
  xdg.configFile."nvim/lua/plugins/nix.lua".text = ''
    return {
      {
        "nvim-treesitter/nvim-treesitter",
        dir = "${treesitterNoDoc}",
        pin = true,
        build = false,
      },
      {
        "neovim/nvim-lspconfig",
        opts = {
          servers = {
            nil_ls = { enabled = false },
            nixd = {
              mason = false,
              settings = {
                nixd = {
                  nixpkgs = { expr = "import ${inputs.nixpkgs} { }" },
                  options = {
                    ["home-manager"] = {
                      expr = [[(builtins.getFlake "git+file://${config.xdg.configHome}/home-manager").homeConfigurations."${config.home.username}@${role}".options]],
                    },
                  },
                },
              },
            },
          },
        },
      },
    }
  '';
}
