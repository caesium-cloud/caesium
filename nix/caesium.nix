{
  pkgs,
  go,
  ui,
  dqlite,
  testfault ? false,
}:

let
  inherit (pkgs) lib;
  linux = pkgs.stdenv.hostPlatform.isLinux;
  target = if linux then pkgs.pkgsStatic else pkgs;
  buildGoModule = pkgs.buildGoModule.override {
    inherit go;
    inherit (target) stdenv;
  };
in
buildGoModule {
  pname = "caesium";
  version = "0-unstable";
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../caesium.go
      ../api
      ../cmd
      ../internal
      ../pkg
      ../ui/embed.go
    ];
  };
  subPackages = [ "." ];
  proxyVendor = true;
  vendorHash = "sha256-uZXm7u3pzFjVJ56j7TMQDtmseSgi3odijOXCfEyF52o=";
  env = {
    CGO_ENABLED = "1";
    CGO_LDFLAGS_ALLOW = "-Wl,-z,now";
  }
  // lib.optionalAttrs linux {
    # Podman's graph driver needs only the ioctl headers. Keep glibc
    # libraries out of the musl link.
    CGO_CFLAGS = "-I${lib.getDev pkgs.btrfs-progs}/include";
  };
  buildInputs = lib.optionals linux [
    dqlite
    target.sqlite
    dqlite.libuv
    target.lz4
    target.zlib
  ];
  tags = [
    "containers_image_openpgp"
  ]
  ++ lib.optionals linux [
    "libsqlite3"
    # Restore validates dqlite backup images in memory via SQLiteConn.Deserialize.
    "sqlite_serialize"
  ]
  ++ lib.optional testfault "testfault";
  ldflags = [
    "-s"
    "-w"
  ]
  ++ lib.optionals linux [
    "-linkmode external"
    "-extldflags '-static -luv -llz4 -lsqlite3 -lz -lm'"
  ];
  postConfigure = ''
    cp -r ${ui} ui/dist
    ${lib.optionalString (!linux) "export MACOSX_DEPLOYMENT_TARGET=13.0"}
  '';
  # The Darwin stdenv puts its copy of libresolv ahead of the SDK. Use
  # Apple's matching install name so the release also runs outside Nix.
  postInstall = lib.optionalString (!linux) ''
    install_name_tool -change \
      "${lib.getLib pkgs.darwin.libresolv}/lib/libresolv.9.dylib" \
      /usr/lib/libresolv.9.dylib "$out/bin/caesium"
  '';
  # The root package contains only main. Exercise the installed CLI below.
  doCheck = false;
  doInstallCheck = true;
  installCheckPhase = ''
    runHook preInstallCheck
    ${lib.optionalString linux ''
      ${pkgs.file}/bin/file "$out/bin/caesium" | grep 'statically linked'
    ''}
    "$out/bin/caesium" --help >/dev/null
    "$out/bin/caesium" job lint --path ${../docs/examples/minimal.job.yaml}
    runHook postInstallCheck
  '';
  meta.mainProgram = "caesium";
}
