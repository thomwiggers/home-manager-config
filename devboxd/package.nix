{ buildGoModule, shellcheck }:
buildGoModule {
  pname = "devboxd";
  version = "0.1.0";
  src = ./.;
  vendorHash = "sha256-aSke8OK5yKEiF9WXAWawXVveIzL1hcyMgCXSp9q2+ag=";
  # TestUserData runs shellcheck on the provisioning script.
  nativeCheckInputs = [ shellcheck ];
  meta.mainProgram = "devboxd";
}
