# The role images and offline tests must use the same CLI. tf-discover
# consumes Terraform's private .terraform/modules/modules.json format.
{
  stdenvNoCC,
  fetchurl,
  unzip,
  dist ? "terraform",
  version ? "1.17.3",
  checksum ? "",
}:
let
  inherit (stdenvNoCC.hostPlatform.go) GOOS GOARCH;
  system = "${GOOS}_${GOARCH}";
  sums = {
    linux_amd64 = "c020da3e2b9e6ab1484119034bfe4233aa2b1669fc10e2455edded020ccd0510";
    linux_arm64 = "f776c79bfd8ab9c2ddef36a2a2c27b8b44f9cd0ab56f7e6ce1e39e5884a985db";
    darwin_amd64 = "f5dc415ff9368b0856f3c97c90191bf4715f9f9cfcbd6e9c9926515cd1f9f2c4";
    darwin_arm64 = "1ec818694f4905a016f34daf131ea6e8a058d1c8fb031eca3b63a19d1f22d184";
  };
  url =
    {
      terraform = "https://releases.hashicorp.com/terraform/${version}/terraform_${version}_${system}.zip";
      opentofu = "https://github.com/opentofu/opentofu/releases/download/v${version}/tofu_${version}_${system}.zip";
    }
    .${dist};
in
stdenvNoCC.mkDerivation {
  pname = dist;
  inherit version;
  src = fetchurl {
    inherit url;
    sha256 =
      if checksum != "" then
        checksum
      else if dist == "terraform" && version == "1.17.3" then
        sums.${system}
      else
        throw "A matching TF_SHA256_LINUX_* is required for a custom CLI";
  };
  nativeBuildInputs = [ unzip ];
  sourceRoot = ".";
  dontStrip = true;
  installPhase = ''
    install -Dm755 ${if dist == "terraform" then "terraform" else "tofu"} "$out/bin/terraform"
    CHECKPOINT_DISABLE=1 "$out/bin/terraform" version
  '';
  meta.mainProgram = "terraform";
}
