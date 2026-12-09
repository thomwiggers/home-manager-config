# `drop`: upload files to drop.rded.nl from the command line (see drop.sh).
{ pkgs, ... }:
{
  home.packages = [
    (pkgs.writeShellApplication {
      name = "drop";
      runtimeInputs = with pkgs; [
        coreutils
        curl # >= 8.3 for --variable
        jq
      ];
      text = builtins.readFile ./drop.sh;
    })
  ];

  thom.age.secrets.drop-token = {
    file = ../secrets/drop_token.age;
    target = ".config/drop/token";
  };
}
