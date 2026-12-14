{ lib, pkgs, config, ... }:
with lib;
let
  cfg = config.me.dev.claude;

  claude-statusline = pkgs.writeShellApplication {
    name = "claude-statusline";
    runtimeInputs = with pkgs; [ jq git hostname ];
    text = builtins.readFile ./claude-statusline.sh;
  };

  skillNames = builtins.attrNames (builtins.readDir ./skills);

  no-ai-slop = pkgs.fetchFromGitHub {
    owner = "petergyang";
    repo = "no-ai-slop";
    rev = "v1.0.6";
    sha256 = "sha256-BBAv/PvR6R3psxY2AFNECtXOCqi1NYQ4oSdbCVDMLeI=";
  };

  # Claude Code stops a session's background shells (a watcher, a build left
  # running) when it judges the machine critically short of memory. It goes
  # by free memory, which here is always small: the ZFS cache and compressed
  # swap fill it by design, with tens of GB of swap unused. So that is off.
  claudeEnv = {
    CLAUDE_CODE_DISABLE_BG_SHELL_PRESSURE_REAP = "1";
    # Accounts are switched on purpose (ws account use): a conversation
    # carries on under the new one without asking.
    CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG = "1";
  };

  # Sessions in a ws sandbox say where they stand with `ws status`, which the
  # list (ws) and the control Claude read. These hooks keep that current: a
  # prompt marks the start of a turn, and a turn that ends without the
  # session having said where it stands is sent back once to do so. Outside a
  # sandbox the command does nothing.
  wsBin = "/etc/profiles/per-user/${config.me.username}/bin/ws";
  statusHooks = optionalAttrs (cfg.statusHooks && config.me.shell.cdgo.enable) {
    # By the user's profile, not by ws's own path in the store: that one
    # changes with every build of ws, and a session is restarted when the
    # hooks it started under differ from those on disk. Every rebuild would
    # restart every session.
    UserPromptSubmit = [ { hooks = [ { type = "command"; command = "${wsBin} status --hook prompt"; timeout = 10; } ]; } ];
    Stop = [ { hooks = [ { type = "command"; command = "${wsBin} status --hook stop"; timeout = 10; } ]; } ];
  };

  claudeSettings = pkgs.writeText "claude-settings.json" (builtins.toJSON {
    permissions = {
      # Reading never asks, anywhere. What a session can reach is set by its
      # sandbox's mounts, not by prompts: every ws session runs in one, the
      # control Claude and the dev window's included. Only a Claude started
      # by hand on the host can read whatever its user can.
      allow = [ "Read" ];
      deny = [
        "Bash(git push*)"
        "Bash(git commit*)"
        "Bash(gh pr create*)"
        "Bash(gh pr close*)"
        "Bash(gh pr merge*)"
        "Bash(gh pr edit*)"
        "Bash(gh pr comment*)"
        "Bash(gh pr review*)"
        "Bash(gh pr reopen*)"
        "Bash(gh pr ready*)"
      ];
    };
    statusLine = {
      type = "command";
      command = "${claude-statusline}/bin/claude-statusline";
    };
    enabledPlugins = {
      "typescript-lsp@claude-plugins-official" = true;
    };
    # Commits and pull requests carry no Claude attribution: no
    # "Co-Authored-By: Claude" trailer, no "Generated with Claude Code" line.
    # Both spellings, for older and newer Claude Code.
    includeCoAuthoredBy = false;
    attribution = {
      commit = "";
      pr = "";
    };
    effortLevel = "high";
    env = claudeEnv;
    hooks = statusHooks;
    skipDangerousModePermissionPrompt = true;
    askUserQuestionTimeout = "never";
  });

in {
  options.me.dev.claude = {
    enable = mkEnableOption "dev.claude";
    statusHooks = mkEnableOption ''
      the Claude Code hooks that make every session in a ws sandbox say where
      it stands (ws status) before a turn ends
    '';
  };

  config = mkIf cfg.enable {
    # Claude Code's folder (conversations, logins, settings) is kept across
    # reboots on /keep, which is not uploaded with the backups: it holds
    # tokens and everything said in a session.
    #
    # It used to be on /persist. The first activation with it here copies it
    # across, before the links below move, so that nothing is ever missing.
    # The copy on /persist is left for its owner to delete.
    # Claude Code writes to settings.json itself, so it cannot be a link.
    # The settings from here are merged over what is there at every
    # activation: these win, and whatever else Claude Code keeps in the file
    # stays. The hooks are only ever the ones from here, so that turning
    # them off removes them.
    # For sessions on the host; the sandbox sets its own (pkgs/ws).
    environment.variables = claudeEnv;

    system.activationScripts.claudeSettings = {
      deps = [ "claudeToKeep" ];
      text = ''
        if [ -d /keep/home/.claude ]; then
          f=/keep/home/.claude/settings.json
          if [ -s "$f" ] && ${pkgs.jq}/bin/jq -s '.[1] as $ours | (.[0].permissions.allow // []) as $allowed | .[0] * $ours | .hooks = ($ours.hooks // {}) | .permissions.allow = ($allowed + $ours.permissions.allow | unique) | del(.permissions.blockReadsOutsideWorkingDirectories)' "$f" ${claudeSettings} > "$f.new" 2>/dev/null; then
            :
          else
            ${pkgs.coreutils}/bin/cp ${claudeSettings} "$f.new"
          fi
          # By the folder's owner, not by name: at boot this runs before
          # /etc/passwd exists, and no name resolves.
          ${pkgs.coreutils}/bin/chown --reference=/keep/home/.claude "$f.new"
          chmod 0600 "$f.new"
          mv "$f.new" "$f"
        fi
      '';
    };

    system.activationScripts.claudeToKeep = {
      deps = [ "specialfs" ];
      text = ''
        # Done once, recorded by a marker inside the copy. Whatever is at the
        # new place before that (an old stub) is set aside, never merged into
        # or deleted. If the copy fails, the new place becomes a link back to
        # the old one, so that the home directory's links (below) always lead
        # to the data, and the copy is tried again next time.
        if [ -d /persist/home/.claude ] && [ ! -e /keep/home/.claude/.moved-from-persist ]; then
          echo "moving Claude Code's folder from /persist to /keep (a copy; this takes a moment)"
          mkdir -p /keep/home
          rm -rf /keep/home/.claude.copying
          if [ -L /keep/home/.claude ]; then
            rm /keep/home/.claude
          elif [ -e /keep/home/.claude ]; then
            mv /keep/home/.claude "/keep/home/.claude.before-move.$(date +%s)"
          fi
          if [ -L /keep/home/.claude.json ]; then
            rm /keep/home/.claude.json
          fi
          if ${pkgs.coreutils}/bin/cp -a /persist/home/.claude /keep/home/.claude.copying \
            && { [ ! -f /persist/home/.claude.json ] || ${pkgs.coreutils}/bin/cp -a /persist/home/.claude.json /keep/home/.claude.json; }; then
            touch /keep/home/.claude.copying/.moved-from-persist
            mv /keep/home/.claude.copying /keep/home/.claude
          else
            echo "COPY FAILED: Claude Code's folder stays on /persist" >&2
            rm -rf /keep/home/.claude.copying /keep/home/.claude.json
            ln -s /persist/home/.claude /keep/home/.claude
            ln -s /persist/home/.claude.json /keep/home/.claude.json
          fi
        fi
      '';
    };

    systemd.tmpfiles.rules = [
      # Its owner's, as /persist/home is: Claude Code and ws replace
      # .claude.json by writing a new file beside it.
      "d /keep/home 0755 ${config.me.username} wheel - -"
      "L+ /home/${config.me.username}/.claude.json - - - - /keep/home/.claude.json"
      "L+ /home/${config.me.username}/.claude - - - - /keep/home/.claude"
      # A link, replaced at every activation: a copy (C+) is made once and
      # then never updated, so changes to CLAUDE.md would not arrive.
      "L+ /keep/home/.claude/CLAUDE.md - - - - ${./CLAUDE.md}"
      "d /keep/home/.claude/skills 0755 ${config.me.username} wheel -"
      # The link to a plugin no longer installed: /keep outlives a rebuild,
      # so it would stay and keep the plugin loaded. Drop this line once
      # every machine has been switched.
      "r /keep/home/.claude/skills/ponytail"
      "L+ /keep/home/.claude/skills/no-ai-slop - - - - ${no-ai-slop}"
    ] ++ map (name:
      "L+ /keep/home/.claude/skills/${name} - - - - ${./skills}/${name}"
    ) skillNames;

    # After the move: bring across what sessions still running at the time
    # wrote to the old place, and check that nothing is missing, before the
    # old copy is deleted.
    environment.systemPackages = [
      (pkgs.writeShellApplication {
        name = "claude-keep-check";
        runtimeInputs = with pkgs; [ rsync coreutils findutils procps ];
        text = ''
          old=/persist/home/.claude new=/keep/home/.claude
          if [ ! -e "$new/.moved-from-persist" ]; then
            echo "Not moved yet: $new has no copy. Run nixos-rebuild switch first." >&2
            exit 1
          fi
          if [ ! -d "$old" ]; then
            echo "Nothing left at $old: already cleaned up."
            exit 0
          fi
          # Only a Claude that was already running at the move can still be
          # writing to the old place; one started since writes to the new one.
          # Zombies and this command itself are not sessions.
          moved=$(stat -c %Y "$new/.moved-from-persist")
          now=$(date +%s)
          old_sessions=$(ps -u "$(id -u)" -o pid=,stat=,etimes=,comm=,args= \
            | awk -v age="$((now - moved))" '$2 !~ /Z/ && ($4 ~ /claude-wrapped/ || $4 == "claude") && $3 > age')
          if [ -n "$old_sessions" ]; then
            echo "These Claude sessions were running before the move and may still write to the old place:" >&2
            echo "$old_sessions" | cut -c1-110 >&2
            echo "Stop them (ws stop for sandboxes, exit the others), then run this again." >&2
            exit 1
          fi
          echo "Bringing across what was written to $old since the move..."
          # Only files that are newer there; nothing is deleted on either side.
          rsync -a --update --itemize-changes "$old/" "$new/" | grep -v '/$' | head -50 || true
          echo "Checking every conversation..."
          bad=0 n=0
          while IFS= read -r -d "" f; do
            n=$((n + 1))
            g="$new/''${f#"$old"/}"
            if [ ! -f "$g" ] || [ "$(stat -c %s "$g")" -lt "$(stat -c %s "$f")" ]; then
              echo "MISSING OR SHORTER: $g"
              bad=$((bad + 1))
            fi
          done < <(find "$old/projects" "$old/accounts" -type f -print0 2>/dev/null)
          if [ "$bad" -gt 0 ]; then
            echo "NOT OK: $bad of $n files are missing or shorter in $new. Delete nothing." >&2
            exit 1
          fi
          echo "OK: all $n conversation and login files are in $new, each at least as long."
          echo "When you are sure, the old copy can go:"
          echo "  sudo rm -rf /persist/home/.claude /persist/home/.claude.json"
        '';
      })
    ];

    me.nixpkgs.allowedUnfree = [ "claude-code" ];

    home-manager.users.${config.me.username} = {
      home.packages = with pkgs; [
        claude-code
        claude-statusline
      ];
    };
  };
}
