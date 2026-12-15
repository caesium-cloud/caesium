{ go_1_27, fetchurl }:

# Keep the toolchain and database/sql correction in sync with Dockerfile.build.
go_1_27.overrideAttrs (
  final: prev: {
    version = "1.27.5";
    src = fetchurl {
      url = "https://go.dev/dl/go${final.version}.src.tar.gz";
      hash = "sha256-cri6xmlmaxpycG8HA7q/iTbzFhg6/UzcR5rbKlmzR3k=";
    };
    patches = prev.patches ++ [ ../build/patches/go-conn-close.patch ];
    postPatch = prev.postPatch + ''
      cp ${../build/patches/go-conn-close_test.go.txt} src/database/sql/caesium_conn_close_test.go
    '';
  }
)
