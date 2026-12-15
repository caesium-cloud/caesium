# Docker build arguments are data only. Never interpolate them into Nix code.
let
  system = builtins.currentSystem;
  package = (builtins.getFlake (toString ../.)).packages.${system}.terraform;
  dist = builtins.getEnv "TF_DIST";
  version = builtins.getEnv "TF_VERSION";
  checksum = builtins.getEnv (
    if system == "aarch64-linux" then "TF_SHA256_LINUX_ARM64" else "TF_SHA256_LINUX_AMD64"
  );
in
package.override (
  {
    inherit checksum;
  }
  // (if dist == "" then { } else { inherit dist; })
  // (if version == "" then { } else { inherit version; })
)
