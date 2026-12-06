{ lib, pkgs, config, ... }:
with lib;
let
  cfg = config.me.dev.git;

in {
  options.me.dev.git = {
    enable = mkEnableOption "git";

    email = mkOption {
      type = types.str;
      default = "";
    };

    username = mkOption {
      type = types.str;
      default = "";
    };
  };

  config = mkIf cfg.enable {
    # The gh login, which the home directory would otherwise lose at reboot.
    # It holds a GitHub token, so only its owner may read it.
    systemd.tmpfiles.rules = [
      "d /persist/home/.config/gh 0700 ${config.me.username} wheel - -"
      "L+ /home/${config.me.username}/.config/gh - - - - /persist/home/.config/gh"
    ];

    home-manager.users.${config.me.username} = {
      home.packages = with pkgs; [
        git-extras
        gh
        gh-dash
      ];

      programs.git = {
        enable = true;
        ignores = [
          "*.swp"
          ".envrc"
        ];
        settings = {
          user.email = cfg.email;
          user.name  = cfg.username;
          init.defaultBranch = "main";
        };
      };
    };
  };
}
