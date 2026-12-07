{ lib, pkgs, config, ... }:

with lib;
let
  cfg = config.me.window-manager;

  xmodmapF = pkgs.writeTextFile {
    name = "xmodmap";
    text = ''
      keycode 94 = grave asciitilde
    '' + optionalString cfg.arrowKeysMap60 ''
      clear Shift
      keysym Shift_R = Up Up Up Up Up Up Up
      add Shift = Shift_L
      clear mod1
      keysym Alt_R = Left Left Left Left Left Left Left
      add mod1 = Alt_L
      keysym Menu = Down Down Down Down Down Down Down
      clear Control
      keysym Control_R = Right Right Right Right Right Right Right
      add Control = Control_L
    '';
  };

  xconfSH = pkgs.writeShellApplication {
    name = "xconf.sh";
    runtimeInputs = with pkgs; [
      xset
      xmodmap
      setxkbmap
      xinput
    ];
    text = ''
      xset r rate 250 70
      xset s off -dpms
      setxkbmap -option caps:escape
    '' + optionalString cfg.xMouseSpeedDeceleration.enable ''
      # Device IDs differ between machines, so set it on every device that has it.
      for id in $(xinput list --id-only); do
        xinput --set-prop "$id" "Device Accel Constant Deceleration" ${toString cfg.xMouseSpeedDeceleration.deceleration} 2>/dev/null || true
      done
    '' + ''
      xmodmap ${xmodmapF}
    '';
  };

  # Notifications in the terminal's colours: a dark card with rounded
  # corners, whose frame says how much it matters (grey-blue for news, cyan
  # for something finished, pink for something waiting on an answer).
  dunstrc = pkgs.writeText "dunstrc" ''
    [global]
    follow = keyboard
    origin = top-right
    offset = (18, 44)
    width = (260, 380)
    height = (0, 220)
    notification_limit = 6
    gap_size = 8
    padding = 10
    horizontal_padding = 14
    text_icon_padding = 0
    frame_width = 2
    corner_radius = 12
    separator_height = 0
    font = Menlo for Powerline 9
    line_height = 2
    markup = full
    format = "<b>%s</b>\n<span size='small'>%b</span>"
    alignment = left
    vertical_alignment = center
    word_wrap = yes
    ellipsize = end
    show_age_threshold = 120
    stack_duplicates = true
    hide_duplicate_count = false
    icon_position = off
    progress_bar = false
    mouse_left_click = close_current
    mouse_middle_click = close_all
    mouse_right_click = do_action, close_current

    [urgency_low]
    background = "#1c1c1cee"
    foreground = "#aaaaaa"
    frame_color = "#3a4a52"
    timeout = 6

    [urgency_normal]
    background = "#1c1c1cee"
    foreground = "#f8f6f2"
    frame_color = "#44bfbf"
    timeout = 10

    [urgency_critical]
    background = "#2a1620ee"
    foreground = "#f8f6f2"
    frame_color = "#ff77aa"
    timeout = 30
  '';

  xinitrcSH = pkgs.writeShellApplication {
    name = ".xinitrc";
    runtimeInputs = with pkgs; [
      systemd
      dwm
    ];
    text = let
      target = "graphical-session.target";
    in ''
      trap "systemctl --user stop ${target}" EXIT
      systemctl --user start ${target}
      dwm
    '';
  };

  xrandrSH = pkgs.writeShellApplication {
    name = "xrandr-setup.sh";
    runtimeInputs = [ pkgs.xrandr ];
    text = ''
      while IFS= read -r line; do
        case "$line" in
          ""|"#"*) continue ;;
        esac
        eval "xrandr $line || true"
      done <<'EOF'
${optionalString (cfg.xrandrArgs != null) cfg.xrandrArgs}
EOF
    '';
  };

  mkSystemd = sys:
  let
    partOf = ["graphical-session.target"];
    after = optionals (builtins.hasAttr "after" sys) sys.after;
  in {
    Unit = {
      Description = sys.desc;
      PartOf = partOf;
      Requires = after;
      After = after;
    };
    Install.WantedBy = partOf;
    Service = {
      Environment = [ "DISPLAY=:0" ];
      Type = sys.type;
      ExecStart = sys.exec;
    } // optionalAttrs (sys.type == "oneshot") {
      RemainAfterExit = true;
    } // optionalAttrs (sys.restart or false) {
      # Started again if it ever stops, after a pause so that a fault which
      # repeats does not spin.
      Restart = "always";
      RestartSec = 5;
    };
  };

in {
  options.me.window-manager = {
    enable = mkEnableOption "window-manager";

    xrandrArgs = mkOption {
      type = types.nullOr types.lines;
      default = null;
      description = ''
        When set, an xrandr systemd service runs at session start with these
        args. When null, no xrandr service runs and resolution is left to the
        display driver (e.g. prl-tools).
      '';
    };

    dpi = mkOption {
      type = types.nullOr types.int;
      default = null;
      description = ''
        When set, forces X server DPI. When null, X auto-computes DPI from the
        monitor's reported physical size.
      '';
    };

    naturalScrolling = mkOption {
      type = types.bool;
      default = false;
    };

    arrowKeysMap60 = mkEnableOption "arrow-keys-map-60";

    xMouseSpeedDeceleration = {
      enable = mkEnableOption "xinput-mouse-speed-deceleration";
      deceleration = mkOption {
        type = types.float;
        description = "Mouse speed deceleration factor";
      };
    };
  };

  config = mkIf cfg.enable {
    me.base.nix.specialisation.postCommands = [
      "systemctl --user start xconf.service"
    ];

    services = {
      displayManager.defaultSession = "none+dwm";

      libinput.enable = cfg.naturalScrolling;
      xserver = {
        enable = true;
        xkb.layout = "us";
        dpi = cfg.dpi;

        desktopManager = {
          xterm.enable = false;
          wallpaper.mode = "fill";
        };

        displayManager.startx.enable = true;
        windowManager.dwm.enable = true;
        extraConfig = mkIf cfg.naturalScrolling ''
          Section "InputClass"
            Identifier "libinput pointer catchall"
            MatchDevicePath "/dev/input/event*"
            Driver "libinput"
            Option "NaturalScrolling" "true"
          EndSection
        '';
      };

      pipewire = {
        enable = true;
        alsa = {
          enable = true;
          support32Bit = true;
        };
        pulse.enable = true;
        jack.enable = true;
      };
    };

    # Allow xinit to start graphical-session.target
    systemd.user.targets.graphical-session = {
      unitConfig = {
        RefuseManualStart = "no";
        StopWhenUnneeded = "no";
      };
    };

    home-manager.users.${config.me.username} = {
      systemd.user.services = let
        afterXrandr = optionals (cfg.xrandrArgs != null) ["xrandr.service"];
      in (optionalAttrs (cfg.xrandrArgs != null) {
        xrandr = mkSystemd {
          type = "oneshot";
          desc = "configure xrandr";
          exec = "${xrandrSH}/bin/xrandr-setup.sh";
        };
      }) // {
        xconf = mkSystemd {
          type = "oneshot";
          desc = "configure X";
          exec = "${xconfSH}/bin/xconf.sh";
        };
        feh = mkSystemd {
          type = "oneshot";
          desc = "set wallpaper";
          exec = "${pkgs.wp}/bin/wp roll";
          after = afterXrandr;
        };
        picom = mkSystemd {
          type = "simple";
          desc = "picom compositor";
          exec = "${pkgs.picom}/bin/picom --backend glx";
          after = afterXrandr;
        };
      } // (if config.me.shell.cdgo.enable then {
        # ws's watcher. Much depends on it staying up: the bar text, the
        # notifications, the snapshot every `ws` reads, the list `ws resume`
        # works from, and the copies of plans and drafts for the backup.
        ws-watch = mkSystemd {
          type = "simple";
          desc = "ws: bar, notifications, the list's snapshot and backups";
          exec = "${pkgs.ws}/bin/ws watch";
          after = afterXrandr;
          restart = true;
        };
      } else {
        # The bar text: the date and time.
        xpropdate = mkSystemd {
          type = "simple";
          desc = "set WM_NAME to the bar text";
          exec = "${pkgs.xpropdate}/bin/xpropdate";
          after = afterXrandr;
          restart = true;
        };
      }) // {
        dunst = mkSystemd {
          type = "simple";
          desc = "dunst notifications";
          exec = "${pkgs.dunst}/bin/dunst -conf ${dunstrc}";
          after = afterXrandr;
        };
      };

      home = {
        packages = with pkgs; [
          xclip
          libnotify # notify-send
          arandr
          evince
        ];

        file.".xinitrc".source = "${xinitrcSH}/bin/.xinitrc";
      };

      programs.zsh.shellAliases = {
        x = "startx";
      };
    };
  };
}
