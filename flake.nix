{
  description = "Caesium DAG scheduler";

  # nix develop resolves bashInteractive from the input named nixpkgs,
  # even when the dev shell uses another package set. It must support
  # Intel macOS or Nix falls back to the system's Bash 3.2.
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";
  inputs.unstable.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    {
      self,
      nixpkgs,
      unstable,
    }:
    let
      pkgsFor =
        system: (if system == "x86_64-darwin" then nixpkgs else unstable).legacyPackages.${system};
      eachSystem = unstable.lib.genAttrs [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
    in
    {
      nixosModules.default = import ./nix/module.nix { inherit self; };
      packages = eachSystem (
        system:
        let
          pkgs = pkgsFor system;
          go = pkgs.callPackage ./nix/go.nix { };
          buildGoModule = pkgs.buildGoModule.override { inherit go; };
          terraform = pkgs.callPackage ./nix/terraform.nix { };
          ui = pkgs.callPackage ./nix/ui.nix { };
          dqlite = pkgs.pkgsStatic.callPackage ./nix/dqlite.nix { };
          caesium = pkgs.lib.makeOverridable (import ./nix/caesium.nix) {
            inherit
              pkgs
              go
              ui
              dqlite
              ;
          };
        in
        {
          inherit
            go
            ui
            caesium
            terraform
            ;
          default = caesium;
          reagents = buildGoModule {
            pname = "caesium-reagents";
            version = "0-unstable";
            src = ./reagents;
            subPackages = [
              "cmd/git-source"
              "cmd/tf-discover"
              "cmd/tf-warm"
              "cmd/tf-runner"
            ];
            proxyVendor = true;
            vendorHash = "sha256-UF/0WXTZjP1ZK5fUjasP/qn600qnb3browVOgVsPIFY=";
            env.CGO_ENABLED = "0";
            ldflags = [
              "-s"
              "-w"
            ];
            nativeCheckInputs = [
              pkgs.git
              terraform
            ];
            preCheck = ''
              export HOME="$TMPDIR" TF_CLI_PATH="${terraform}/bin/terraform" CHECKPOINT_DISABLE=1
            '';
          };
        }
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux { inherit dqlite; }
      );
      devShells = eachSystem (system: {
        default = import ./nix/shell.nix {
          pkgs = pkgsFor system;
          inherit (self.packages.${system}) go terraform;
        };
      });
      formatter = eachSystem (system: (pkgsFor system).nixfmt);
      checks = eachSystem (
        system:
        let
          pkgs = pkgsFor system;
          inherit (self.packages.${system})
            go
            caesium
            reagents
            ui
            ;
        in
        {
          inherit caesium reagents ui;
          ui-tests = ui.overrideAttrs {
            # Expose the Go status enums and the cluster recovery fixture to Vitest.
            buildPhase = ''
              mkdir -p ../internal ../helm/caesium/ci
              ln -s ${./internal/models} ../internal/models
              ln -s ${./helm/caesium/ci/test-values-robustness.yaml} ../helm/caesium/ci/test-values-robustness.yaml
              npm run lint
              CI=1 npm test -- --maxWorkers=4
            '';
            installPhase = "touch $out";
          };
          sql-regression = pkgs.runCommandCC "go-sql-regression" { nativeBuildInputs = [ go ]; } ''
            export GOCACHE="$TMPDIR/cache" HOME="$TMPDIR"
            set -o pipefail
            go test -count=1 -race -run '^TestCaesiumConnRawCloseRace$' -v database/sql | tee "$out"
            grep -q '^--- PASS: TestCaesiumConnRawCloseRace ' "$out"
          '';
        }
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          nixos-service = pkgs.testers.runNixOSTest {
            name = "caesium-first-start";
            # Permit software emulation on builders without nested virtualization.
            requiredFeatures.kvm = false;
            nodes.machine = {
              imports = [ self.nixosModules.default ];
              services.caesium.enable = true;
            };
            testScript = ''
              machine.start()
              machine.wait_for_unit("caesium.service")
              machine.wait_for_open_port(8080)
              machine.succeed("test -s /var/lib/caesium/dqlite/info.yaml")
              machine.succeed("${pkgs.lib.getExe caesium} job apply --path ${./docs/examples/minimal.job.yaml} --server http://127.0.0.1:8080")
              machine.succeed("test $(systemctl show caesium.service -p NRestarts --value) = 0")
            '';
          };
        }
      );
    };
}
