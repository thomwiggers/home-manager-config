{ buildGoModule, shellcheck }:
buildGoModule {
  pname = "devboxd";
  version = "0.1.0";
  src = ./.;
  vendorHash = "sha256-/QnSaARtIgeC69jlZn0d/n6SV6N+tm2Pp7J5L03wQHg=";
  # TestUserData runs shellcheck on the provisioning script.
  nativeCheckInputs = [ shellcheck ];
  meta.mainProgram = "devboxd";
}
