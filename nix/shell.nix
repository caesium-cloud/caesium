{
  pkgs,
  go,
  terraform,
}:

pkgs.mkShell {
  packages = [
    go
    terraform
    pkgs.just
    pkgs.nodejs
    pkgs.git
    pkgs.pkg-config
    pkgs.golangci-lint
    pkgs.nixfmt
    pkgs.actionlint
    (pkgs.python3.withPackages (ps: [ ps.pyyaml ]))
  ];
  # Tests and the race detector use the native compiler and shared libraries.
  # An explicit -tags=integration (also used by golangci-lint) replaces
  # GOFLAGS, so Podman needs the native GPGME backend on both platforms.
  buildInputs = [
    pkgs.gpgme
  ]
  ++ pkgs.lib.optionals pkgs.stdenv.hostPlatform.isLinux [
    (pkgs.callPackage ./dqlite.nix { })
    pkgs.btrfs-progs
    pkgs.sqlite
  ];
  TF_CLI_PATH = "${terraform}/bin/terraform";
  CGO_ENABLED = "1";
  CGO_LDFLAGS_ALLOW = "-Wl,-z,now";
  GOTOOLCHAIN = "local";
  GOFLAGS = "-tags=containers_image_openpgp";
}
