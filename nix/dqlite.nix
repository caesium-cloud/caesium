{
  lib,
  stdenv,
  fetchFromGitHub,
  autoreconfHook,
  autoconf-archive,
  pkg-config,
  libuv,
  lz4,
  sqlite,
}:

# SQLite 3.55 changes the ordering of WAL writes. See go.mod.
assert lib.versionOlder sqlite.version "3.55";
stdenv.mkDerivation (final: {
  pname = "dqlite";
  version = "1.18.8";
  src = fetchFromGitHub {
    owner = "canonical";
    repo = "dqlite";
    tag = "v${final.version}";
    hash = "sha256-UYQJkk+PdQ6RPhuhCDie9yNeowXYaMMuIrna7DKCS7g=";
  };
  patches = [
    ../build/patches/dqlite-query-schema.patch
    ../build/patches/dqlite-bound-pending-sends.patch
    ../build/patches/dqlite-recv-append-entries-free.patch
    ../build/patches/dqlite-append-truncate.patch
  ];
  nativeBuildInputs = [
    autoreconfHook
    autoconf-archive
    pkg-config
  ];
  passthru = { inherit libuv; };
  buildInputs = [
    libuv
    lz4
    sqlite
  ];
  configureFlags = [
    "--disable-backtrace"
    "--enable-static"
  ]
  ++ lib.optional stdenv.hostPlatform.isStatic "--with-static-deps";
  env.NIX_CFLAGS_COMPILE = "-Wno-error=maybe-musttail-local-addr -Wno-error=suggest-attribute=noreturn";
  enableParallelBuilding = true;
  doCheck = true;
  checkPhase = ''
    runHook preCheck
    make -j"$NIX_BUILD_CORES" raft-uv-integration-test raft-core-integration-test
    ./raft-uv-integration-test send/
    ./raft-core-integration-test replication/
    runHook postCheck
  '';
})
