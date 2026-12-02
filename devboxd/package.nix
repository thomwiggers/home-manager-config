{ buildGoModule, shellcheck }:
buildGoModule {
  pname = "devboxd";
  version = "0.1.0";
  src = ./.;
  vendorHash = "sha256-0mwcrzsdi02T86S3kHQTDmoAU1WwAjPRdmzF39y4sEU=";
  # TestUserData runs shellcheck on the provisioning script.
  nativeCheckInputs = [ shellcheck ];
  meta.mainProgram = "devboxd";
}
