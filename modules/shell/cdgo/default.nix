{ lib, pkgs, config, ... }:
with lib;
let
  cfg = config.me.shell.cdgo;

  # Read by `ws` (pkgs/ws), which creates the workspaces and runs the
  # sandboxes.
  wsConfig = {
    inherit (cfg) groups;
    sandbox = cfg.sandbox.enable;
    inherit (cfg.sandbox) extraRoBinds;
    # The sandbox maps a single UID, so files owned by other UIDs in images
    # cannot be chowned. An explicit overlay driver keeps podman off zfs.
    containersStorageConf = optionalString config.me.networking.podman.enable
      "${pkgs.writeText "cdgo-containers-storage.conf" ''
        [storage]
        driver = "overlay"

        [storage.options.overlay]
        ignore_chown_errors = "true"
      ''}";
    claudeMd = "${./CLAUDE.md}";
  };

  claudeDSH = pkgs.writeShellApplication {
    name = "claude-d";
    runtimeInputs = with pkgs; [ claude-code ];
    text = ''
      if [ "''${CDGO_SANDBOX:-}" != "1" ]; then
        echo ">> error: \`claude-d\` must be run inside a \`cdgo-sandbox\`." >&2
        exit 1
      fi
      claude --dangerously-skip-permissions "$@"
    '';
  };

in {
  options.me.shell.cdgo = {
    enable = mkEnableOption "cdgo";

    groups = mkOption {
      type = types.attrsOf (types.listOf types.str);
      default = {};
      description = "Named groups of repos. e.g. { daprgo = [ \"dapr/dapr\" \"dapr/kit\" ]; }";
    };

    sandbox = {
      enable = mkEnableOption "cdgo sandbox isolation via bubblewrap";

      extraRoBinds = mkOption {
        type = types.listOf types.str;
        default = [];
        description = "Extra host paths to bind read-only into the sandbox.";
      };
    };
  };

  config = mkIf cfg.enable {
    # `ws` holds the sandboxes in a tmux server under the user's systemd
    # manager. Without lingering, logging out stops that manager, and with it
    # every sandbox and the Claude sessions in them.
    users.users.${config.me.username}.linger = true;

    systemd.tmpfiles.rules = [
      "d /keep/home/sandbox 0755 ${config.me.username} wheel - -"
      "L+ /home/${config.me.username}/sandbox - - - - /keep/home/sandbox"
      # Where the control Claude of `ws ask` and `ws brief` runs (pkgs/ws).
      "d /keep/home/sandbox/control 0755 ${config.me.username} wheel - -"
    ];

    environment.etc."ws/config.json".text = builtins.toJSON wsConfig;

    home-manager.users.${config.me.username} = {
      home.packages = [ pkgs.cdpr pkgs.ws ] ++ (optionals cfg.sandbox.enable [ claudeDSH ]);

      programs.zsh.initContent = ''
        cdgo() { cd "$(command ws workspace "$@")" || return; }
        # `ws send` takes free text, which zsh would otherwise glob: "(...)",
        # "?" and "*" in a message fail with "no matches" or similar.
        alias ws='noglob ws'
        # A file rather than $(...), which would swallow --help and the
        # interactive shell of --sandbox.
        cdpr() {
          local f rc
          f=$(mktemp) || return
          __cdpr --cwd-file "$f" "$@"; rc=$?
          [ -s "$f" ] && cd "$(<"$f")"
          rm -f "$f"
          return $rc
        }
      '' + (optionalString cfg.sandbox.enable ''
        cdgo-sandbox() {
          local dir
          dir="$(command ws workspace "$@")" || return
          # Shows the workspace's one sandbox, starting it if there is none.
          # It runs under tmux, so closing the window leaves it running.
          command ws sandbox "$dir"
        }
        if [ -n "''${CDGO_SANDBOX:-}" ]; then
          PROMPT="[sandbox:$(basename "$CDGO_WORKSPACE")] $PROMPT"
        fi
      '') + ''
        _cdgo() {
          if (( CURRENT == 2 )); then
            local -a dirs
            local base="$HOME/sandbox/workspace"
            if [[ -d "$base" ]]; then
              dirs=("$base"/*(/:t))
              compadd -a dirs
            fi
          else
            local -a groups=(${lib.concatStringsSep " " (map (g: "'${g}'") (attrNames cfg.groups))})
            compadd -a groups
          fi
        }
        compdef _cdgo cdgo
      '' + (optionalString cfg.sandbox.enable ''
        compdef _cdgo cdgo-sandbox
      '');
    };
  };
}
