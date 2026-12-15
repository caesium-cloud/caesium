# Only the explicitly selected robustness target builds this variant.
let
  flake = builtins.getFlake (toString ../.);
in
flake.packages.${builtins.currentSystem}.caesium.override { testfault = true; }
