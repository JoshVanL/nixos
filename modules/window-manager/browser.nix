{ lib, pkgs, config, ... }:
with lib;

{
  config = mkIf config.me.window-manager.enable {
    systemd.tmpfiles.rules = [
      "d /persist/home 0755 ${config.me.username} wheel - -"
      "d /persist/home/.mozilla  0755 ${config.me.username} wheel - -"
      "d /persist/home/.config/chromium  0755 ${config.me.username} wheel - -"
      # The caches survive a reboot but are not backed up: they change all
      # day and can be fetched again. The profiles (history, bookmarks,
      # passwords, extensions) stay where backups reach.
      "d /keep/home/.cache 0755 ${config.me.username} wheel - -"
      "d /keep/home/.cache/mozilla 0755 ${config.me.username} wheel - -"
      "d /keep/home/.cache/chromium 0755 ${config.me.username} wheel - -"
      "d /keep/home/downloads 0755 ${config.me.username} wheel - -"
      "d /persist/home/documents 0755 ${config.me.username} wheel - -"

      "L+ /home/${config.me.username}/.mozilla - - - - /persist/home/.mozilla"
      "L+ /home/${config.me.username}/.cache/mozilla - - - - /keep/home/.cache/mozilla"
      "L+ /home/${config.me.username}/.config/chromium - - - - /persist/home/.config/chromium"
      "L+ /home/${config.me.username}/.cache/chromium - - - - /keep/home/.cache/chromium"
      "L+ /home/${config.me.username}/downloads - - - - /keep/home/downloads"
      "L+ /home/${config.me.username}/Downloads - - - - /keep/home/downloads"
      "L+ /home/${config.me.username}/documents - - - - /persist/home/documents"
    ];

    home-manager.users.${config.me.username} = {
      xdg.mimeApps = {
        enable = true;
        defaultApplications = {
          "text/html" = "firefox.desktop";
          "x-scheme-handler/http" = "firefox.desktop";
          "x-scheme-handler/https" = "firefox.desktop";
          "x-scheme-handler/chrome" = "firefox.desktop";
          "application/x-extension-htm" = "firefox.desktop";
          "application/x-extension-html" = "firefox.desktop";
          "application/x-extension-shtml" = "firefox.desktop";
          "application/xhtml+xml" = "firefox.desktop";
          "application/x-extension-xhtml" = "firefox.desktop";
          "application/x-extension-xht" = "firefox.desktop";
        };
      };

      home.packages = with pkgs; [
        (chromium.override {
          commandLineArgs = [
            "--use-gl=angle"
            "--use-angle=gl-egl"
            "--enable-features=UseOzonePlatform"
            "--ozone-platform=x11"
          ];
        })
        firefox
      ];

      home.sessionVariables = {
        BROWSER = "firefox";
        MOZ_X11_EGL = "1";
        MOZ_ACCELERATED = "1";
        MOZ_WEBRENDER = "1";
      };
    };
  };
}
