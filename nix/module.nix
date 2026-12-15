{ self }:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.caesium;
in
{
  options.services.caesium = {
    enable = lib.mkEnableOption "the Caesium DAG scheduler";
    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.caesium;
      defaultText = lib.literalExpression "caesium.packages.\${pkgs.stdenv.hostPlatform.system}.caesium";
      description = "Caesium package to run.";
    };
    environment = lib.mkOption {
      type = lib.types.attrsOf lib.types.str;
      default = { };
      example = {
        CAESIUM_PORT = "8080";
      };
      description = "Non-secret server environment variables. These enter the Nix store.";
    };
    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/caesium.env";
      description = "Absolute path to a systemd EnvironmentFile read at service start.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.groups.caesium = { };
    users.users.caesium = {
      isSystemUser = true;
      group = "caesium";
      home = "/var/lib/caesium";
    };
    systemd.services.caesium = {
      description = "Caesium DAG scheduler";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      environment = cfg.environment;
      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} start";
        User = "caesium";
        Group = "caesium";
        StateDirectory = "caesium caesium/dqlite";
        StateDirectoryMode = "0750";
        WorkingDirectory = "/var/lib/caesium";
        Restart = "on-failure";
        RestartSec = 5;
      }
      // lib.optionalAttrs (cfg.environmentFile != null) {
        EnvironmentFile = cfg.environmentFile;
      };
    };
  };
}
