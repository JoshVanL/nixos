{ lib, pkgs, config, ... }:

with lib;
let
  cfg = config.me.networking.acme;

in {
  options.me.networking.acme = {
    enable = mkEnableOption "acme";
    email = mkOption {
      type = types.str;
    };
    dnsProvider = mkOption {
      type = types.enum [ "gcloud" "cloudflare" ];
    };
    credentialsFile = mkOption {
      type = types.path;
    };
  };

  config = mkIf cfg.enable {
    security.acme = {
      acceptTerms = true;
      defaults = {
        email = cfg.email;
        dnsProvider = cfg.dnsProvider;
        environmentFile = cfg.credentialsFile;
      };
    };

    systemd.tmpfiles.rules = [
      "d /persist/var/lib/acme 0755 root root - -"
    ];

    fileSystems."/var/lib/acme" = { options = [ "bind" ]; fsType = "none"; device = "/persist/var/lib/acme"; };
  };
}
