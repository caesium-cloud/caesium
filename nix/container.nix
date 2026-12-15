# Keep the native builds identical to the flake. Only the container adapter
# reads BuildKit's platform arguments, so the flake remains pure.
let
  flake = builtins.getFlake (toString ../.);
  packages = flake.packages.${builtins.currentSystem};
  emulated = builtins.getEnv "BUILDARCH" != builtins.getEnv "TARGETARCH";

  # Under user-mode emulation the translator owns extra file descriptors,
  # maps its own executable and changes address-space and signal handling.
  # Exclude only the five libuv probes that fail under translation. Native
  # builds keep nixpkgs' entire suite. Both paths run the dqlite suites.
  libuv = packages.dqlite.libuv.overrideAttrs (old: {
    postPatch = old.postPatch + ''
      for test in emfile get_currentexe loop_init_oom we_get_signal_one_shot we_get_signals_mixed; do
        substituteInPlace test/test-list.h --replace-fail "TEST_ENTRY  ($test)" ""
      done
    '';
  });
  dqlite = if emulated then packages.dqlite.override { inherit libuv; } else packages.dqlite;
  caesium = packages.caesium.override { inherit dqlite; };
in
{
  inherit caesium dqlite;
  inherit (packages) go;
  instrumented = caesium.override { testfault = true; };
}
