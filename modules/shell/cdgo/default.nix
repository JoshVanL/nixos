{ lib, pkgs, config, ... }:
with lib;
let
  cfg = config.me.shell.cdgo;
  catalyst = config.me.data.catalyst.enable;

  # Read by `ws` (pkgs/ws), which creates the workspaces and runs the
  # sandboxes.
  wsConfig = {
    inherit (cfg) lookout groups forkOwner forkNames ownerTokens backupDir backupKeepDays trashKeepDays idleStopHours managerFreshHours projectWaitCap projectTokensPerDay maxLive models wakeSessions reviewAuthors;
    dev = { inherit (cfg.dev) dir extraRoBinds; };
    progress.summaryAt = cfg.progress.summaryAt;
    evals.live = { inherit (cfg.evals.live) enable maxTokens trials reserve; };
    # The redesign's keys (pkgs/ws try.go), all off: with none set ws is
    # what it was. `ws try` flips one at once; one that is kept is set here.
    stuck = { inherit (cfg.stuck) detect move; };
    inbox = { inherit (cfg.inbox) groups answerMenus; };
    newWork = { inherit (cfg.newWork) enable run; };
    sources.linear = { inherit (cfg.sources.linear) enable workspaceFile readKeyFile writeKeyFile states projects pollMinutes; };
    sources.notion = { inherit (cfg.sources.notion) enable readKeyFile; };
    inherit (cfg.sandbox) tokens;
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
    # The list on the user's phone (pkgs/ws serve.go and notify.go). The
    # ports are those modules/networking/ws-phone.nix publishes.
    phone = {
      inherit (cfg.phone) enable idleMinutes theme textSize bottomBar allPushesNeedKey animals wide;
      url =optionalString (cfg.phone.host != "") "https://${cfg.phone.host}";
    } // (if cfg.phone.acme.credentialsFile != "" then {
      # With a name and certificate of its own, ws serves HTTPS itself.
      listen = ":443";
      cert = "/var/lib/acme/${cfg.phone.host}/fullchain.pem";
      key = "/var/lib/acme/${cfg.phone.host}/key.pem";
    } else {
      # On this machine only, for Tailscale to publish.
      listen = "127.0.0.1:8787";
    });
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

    backupDir = mkOption {
      type = types.str;
      default = "";
      example = "/persist/home/.local/share/ws";
      description = ''
        Where `ws` copies, every 10 minutes, what exists nowhere else: each
        workspace's plans and drafts (its top-level Markdown) and staged
        reviews, each clone's unpushed commits and uncommitted changes, and
        its own state. Workspaces are kept where they are not backed up;
        this should be somewhere that is. Empty for off.
      '';
    };

    gcReportCron = mkOption {
      type = types.str;
      default = "0 10 * * 1";
      description = ''
        When `ws gc --report` runs where Catalyst schedules the machine's
        jobs: a 5 field cron spec in local time. It lists the finished
        workspaces that are safe to remove and files one line on the intake
        list. It removes nothing.
      '';
    };

    lookout = mkOption {
      type = types.bool;
      default = true;
      description = ''
        Whether ws watch reads what is done on GitHub in the user's name
        (by ws, by a session or by hand) every few minutes and starts a
        session of its own, the lookout, on what is new. It only reads,
        and what it finds wrong goes on the user's list as a finding.
      '';
    };

    idleStopHours = mkOption {
      type = types.either types.ints.unsigned types.float;
      default = 2;
      description = ''
        Hours a Claude session may sit at its prompt before ws stops it to
        free its memory. Its conversation is on disk: it is listed as it
        stood and started again, conversation carried on, when there is
        something for it. 0 stops none.
      '';
    };

    managerFreshHours = mkOption {
      type = types.either types.ints.unsigned types.float;
      default = 24;
      description = ''
        Hours the manager of a project that keeps a log (LOG.md) works in
        one conversation before ws starts it on a fresh one. ws first asks
        it to write down what the next one needs, and replaces the
        conversation once it has and is idle. 0 replaces none.
      '';
    };
    projectWaitCap = mkOption {
      type = types.ints.unsigned;
      default = 6;
      description = ''
        How many rows of one project (its own, its tasks' and its pull
        requests') may wait on the user before its manager starts no new
        task. Tasks that exist carry on. `ws project limit` sets it for
        one project. 0 for no limit.
      '';
    };
    projectTokensPerDay = mkOption {
      type = types.either types.ints.unsigned types.float;
      default = 100;
      description = ''
        Millions of tokens one project may use a day before its manager
        starts no new task, weighed as ws weighs them (written 5, cache
        written 1.25, sent 1, cache read 0.1). `ws project limit` sets it
        for one project. 0 for no limit.
      '';
    };
    maxLive = mkOption {
      type = types.ints.unsigned;
      default = 30;
      description = ''
        How many sandboxes ws lets run at once when it starts one that it
        had stopped for being idle: beyond that, the one idle longest is
        stopped first. 0 for no limit.
      '';
    };

    models = mkOption {
      type = types.attrsOf (types.strMatching "[A-Za-z0-9][]A-Za-z0-9._[-]{0,63}");
      default = { manager = "fable"; planner = "fable"; verifier = "fable"; task = "opus"; };
      example = { manager = "opus"; task = "opus"; verifier = "sonnet"; };
      description = ''
        The model a workspace's Claude session is started on, by what the
        session is for: `manager` (a project's own session), `verifier`,
        `planner` (the session that plans a new task before another builds
        it; with none named, a task is not planned first),
        and `task` for every other (a task, a review), which also stands
        in for a kind not named. A session started with its own
        `-- --model ...` keeps that. Empty leaves every session to Claude
        Code's own setting. The control session and the dev window are
        not covered.
      '';
    };

    trashKeepDays = mkOption {
      type = types.ints.unsigned;
      default = 14;
      description = ''
        How many days a workspace removed with `ws gc --remove` stays in the
        trash (~/sandbox/.trash), from which `ws gc --restore` brings it
        back, before the watcher deletes it for good. 0 keeps it for ever.
      '';
    };

    backupKeepDays = mkOption {
      type = types.ints.unsigned;
      default = 10;
      description = ''
        How many days the copy of a workspace, or of a clone in one, is kept
        after it was deleted, in case that was a mistake. 0 keeps it for
        ever.
      '';
    };

    forkOwner = mkOption {
      type = types.str;
      default = "";
      example = "joshvanl";
      description = "GitHub account whose forks get a `fork` remote on each clone. Empty for none.";
    };

    forkNames = mkOption {
      type = types.attrsOf types.str;
      default = { };
      example = { "octo/docs" = "octo-docs"; };
      description = ''
        What your fork of a repository is called, by upstream (`owner/name`),
        where that is not the upstream's own name. Used for the `fork` remote
        of a new clone, and by `ws push` for a clone made before.
      '';
    };

    wakeSessions = mkOption {
      type = types.bool;
      default = true;
      description = ''
        Whether `ws watch` tells each workspace's session when one of its pull
        requests changes on GitHub (CI finishes, a review or reply arrives,
        the author pushes, it conflicts or merges), so that the session does
        the next round by itself. `ws watch-prs off <workspace>` stops it for
        one workspace.
      '';
    };

    reviewAuthors = mkOption {
      type = types.listOf types.str;
      default = [ ];
      example = [ "octocat" ];
      description = ''
        GitHub logins of the people you work with. `ws` lists a pull request
        to review when a review is requested of you by name. With these, one
        of theirs also counts when the review is requested of a team you
        are in, which is how most are asked for. Without the list every
        team request would count: every pull request to the repositories
        you maintain.
      '';
    };

    dev.dir = mkOption {
      type = types.str;
      default = "";
      example = "/keep/etc/nixos";
      description = ''
        Where `ws dev` opens its window, for work on `ws` and on this
        machine's configuration: on the left a Claude session in a sandbox
        that can change and build this directory, on the right the user's
        own shell on the host, where the build is switched to. Empty for no
        dev window.
      '';
    };

    dev.extraRoBinds = mkOption {
      type = types.listOf types.str;
      default = [];
      example = [ "/var/log/journal" ];
      description = ''
        Extra host paths to bind read-only into the dev window's sandbox
        alone: what its session needs to see of the machine it changes, such
        as the journal. Paths that do not exist are skipped.
      '';
    };

    # Notion, to read (pkgs/ws notion.go).
    sources.notion = {
      enable = mkEnableOption ''
        Notion for `ws`: `ws notion <link>` reads a page or a database that
        the integration was given
      '';

      readKeyFile = mkOption {
        type = types.str;
        default = "";
        example = "/persist/etc/notion/read";
        description = ''
          A file holding the secret of an internal integration that may only
          read content. `ws notion` reads it at each use; it never enters
          the store or a sandbox. The integration sees only the pages it was
          added to in Notion.
        '';
      };
    };

    # Where work comes in from, beside GitHub (pkgs/ws source.go).
    sources.linear = {
      enable = mkEnableOption ''
        Linear as a source for `ws`: the issues assigned to the user and the
        projects they lead come in on the intake list
      '';

      workspaceFile = mkOption {
        type = types.str;
        default = "";
        example = "/persist/etc/linear/workspace";
        description = ''
          A file holding the workspace's name as its links have it
          (`linear.app/<this>/...`), so that the name itself stays out of
          this configuration. With it, only links into that workspace are
          taken as Linear's; without, any link on linear.app.
        '';
      };

      readKeyFile = mkOption {
        type = types.str;
        default = "";
        example = "/persist/etc/linear/read";
        description = ''
          A file holding a personal API key that may only read. `ws watch`
          reads it at each question; it never enters the store or a sandbox.
        '';
      };

      states = mkOption {
        type = types.bool;
        default = false;
        description = ''
          Let a draft set the state of an issue that exists, on the user's
          yes in `ws post`. Off, issues are left to Linear's own link to
          GitHub to close, and `ws` says when one stayed open after its
          pull request merged.
        '';
      };

      writeKeyFile = mkOption {
        type = types.str;
        default = "";
        example = "/persist/etc/linear/write";
        description = ''
          A file holding a personal API key that may write. Only `ws post`
          opens it, after the user confirmed what is posted: the watcher and
          the sessions never do. Empty: nothing is posted to Linear.
        '';
      };

      projects = mkOption {
        type = types.bool;
        default = true;
        description = "Whether the projects the user leads come in as well.";
      };

      pollMinutes = mkOption {
        type = types.ints.between 5 1440;
        default = 10;
        description = "How often Linear is asked.";
      };
    };

    stuck.detect = mkEnableOption ''
      saying which rows of the `ws` list are stuck on their screen (a menu
      nobody asked for, an error) with work waiting behind them. Nothing
      moves: the row and its preview say so, and each is logged
    '';
    stuck.move = mkEnableOption ''
      listing stuck rows first, with a notification for each. Needs
      `stuck.detect`
    '';
    inbox.groups = mkEnableOption "the Inbox of `ws` in groups, with the reason each row is there";
    inbox.answerMenus = mkEnableOption "answering a session's menu from the `ws` list and the phone";
    newWork.enable = mkEnableOption "new work proposed by the control session from the `ws` list and the phone; nothing runs";
    newWork.run = mkEnableOption "running what the control session proposed, on your yes. Needs `newWork.enable`";

    evals.live = {
      enable = mkOption {
        type = types.bool;
        default = true;
        description = ''
          Whether the cases of `ws eval` that a real Claude session can be
          given are run once a week, from a timer. It uses the live
          account's allowance, within `maxTokens`, and starts nothing while
          a limit of the account is near. The scripted cases, which are
          free, run for every new build of `ws` whatever this says.
        '';
      };
      maxTokens = mkOption {
        type = types.ints.positive;
        default = 400000;
        description = ''
          How many tokens one weekly live run may use in all, sub-agents
          included, a token read from the cache counting as a tenth. A
          trial took about 80000 so counted when this was written.
        '';
      };
      trials = mkOption {
        type = types.ints.between 1 20;
        default = 1;
        description = "How often each live case is run in the weekly run.";
      };
      reserve = mkOption {
        type = types.ints.between 0 99;
        default = 20;
        description = ''
          Percentage points of the account's week the weekly live run
          leaves alone: with 20, nothing starts once the week is at 80%.
        '';
      };
      cron = mkOption {
        type = types.str;
        default = "0 13 * * 3";
        description = ''
          When the weekly live run starts where Catalyst schedules this
          machine's jobs, as a 5 field cron spec in local time. Elsewhere
          a timer starts it on Wednesdays at 13:00.
        '';
      };
    };

    progress.summaryAt = mkOption {
      type = types.str;
      default = "18:00";
      example = "17:30";
      description = ''
        When `ws watch` sends the day's summary on working days (what was
        cleared and merged, what arrived, what still needs you), as a
        notification on the desktop and the phone. Empty for never.
      '';
    };

    phone = {
      enable = mkEnableOption ''
        the `ws` list as web pages for a phone, published to your own
        devices only, over Tailscale (modules/networking/ws-phone.nix), with
        its notifications sent to the phone as Web Push
      '';
      host = mkOption {
        type = types.str;
        default = "";
        example = "peach.tail1234.ts.net";
        description = ''
          The name the phone reaches this machine by: its name on your
          tailnet (`tailscale status --self`), or a name of your own whose
          DNS record points at its tailnet address (then set `acme` too).
          Until it is set, no notifications go to the phone.
        '';
      };
      acme = {
        email = mkOption {
          type = types.str;
          default = "";
          description = "Contact address for Let's Encrypt, for a `host` of your own.";
        };
        credentialsFile = mkOption {
          type = types.str;
          default = "";
          example = "/persist/etc/joshvanl/dns/cloudflare.env";
          description = ''
            For a `host` of your own: a file setting CLOUDFLARE_DNS_API_TOKEN,
            a Cloudflare token that may edit the DNS of the name's zone. With
            it, this machine gets the name's certificate from Let's Encrypt
            (proving the name through DNS, since the machine is not reachable
            from outside) and serves the pages itself. Empty for a tailnet
            name, which Tailscale serves and certifies.
          '';
        };
      };
      theme = mkOption {
        type = types.enum [ "dark" "beige" "black" ];
        default = "dark";
        description = "The look of the phone's pages. `dark` is what they have always been.";
      };
      textSize = mkOption {
        type = types.enum [ "regular" "large" ];
        default = "regular";
        description = "The size of the text on the phone's pages.";
      };
      bottomBar = mkEnableOption "the phone's tabs in a bar at the bottom of the page";
      allPushesNeedKey = mkEnableOption "marking every push on the phone as needing the desk";
      animals = mkEnableOption "the animals on the phone's empty Inbox";
      wide = mkEnableOption "the phone's pages side by side in a wide window";
      idleMinutes = mkOption {
        type = types.int;
        default = 2;
        description = ''
          Minutes without keyboard or mouse input before notifications other
          than the urgent ones go to the phone as well. 0 for always.
        '';
      };
    };

    ownerTokens = mkOption {
      type = types.attrsOf types.str;
      default = {};
      example = { myorg = "GH_TOKEN_MYORG"; };
      description = "For a GitHub owner with private repos: the sandbox token variable (see sandbox.tokens) that can read them.";
    };

    sandbox = {
      enable = mkEnableOption "cdgo sandbox isolation via bubblewrap";

      tokens = mkOption {
        type = types.attrsOf types.str;
        default = {};
        example = { GH_TOKEN = "/persist/etc/github/read-only"; };
        description = "Environment variables set in every sandbox, each from the contents of a file. Meant for read-only GitHub tokens.";
      };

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
      # Where the control Claude of `ws control` and `ws brief` runs (pkgs/ws).
      "d /keep/home/sandbox/control 0755 ${config.me.username} wheel - -"
    ] ++ optionals (cfg.backupDir != "") [
      # Its parents first, so that they are the user's too.
      "d ${dirOf (dirOf cfg.backupDir)} 0755 ${config.me.username} wheel - -"
      "d ${dirOf cfg.backupDir} 0755 ${config.me.username} wheel - -"
      "d ${cfg.backupDir} 0755 ${config.me.username} wheel - -"
    ];

    environment.etc."ws/config.json".text = builtins.toJSON wsConfig;

    # The backup of what exists nowhere else (`ws backup`), every 10 minutes:
    # by Catalyst where the machine schedules its jobs with it, so that a
    # failure is seen and explained like any other job's, else by a timer.
    me.data.catalyst.jobs.ws-backup = mkIf (cfg.backupDir != "" && catalyst) {
      cron = "*/10 * * * *";
      unit = "ws-backup.service";
      user = config.me.username;
    };

    # The weekly look at what is finished and safe to remove (`ws gc
    # --report`): it files one line on ws's intake list and removes nothing.
    # By Catalyst where the machine schedules its jobs with it, so that a
    # failure is seen like any other job's, else by a timer.
    me.data.catalyst.jobs.ws-gc = mkIf catalyst {
      cron = cfg.gcReportCron;
      unit = "ws-gc.service";
      user = config.me.username;
    };

    # The evals of ws itself (`ws eval auto`): the scripted suite hourly,
    # which does nothing unless the build of ws is new, and the live cases
    # once a week. By Catalyst where the machine schedules its jobs with
    # it, else by timers.
    me.data.catalyst.jobs.ws-eval = mkIf catalyst {
      cron = "17 * * * *";
      unit = "ws-eval.service";
      user = config.me.username;
    };
    me.data.catalyst.jobs.ws-eval-live = mkIf (cfg.evals.live.enable && cfg.sandbox.enable && catalyst) {
      cron = cfg.evals.live.cron;
      unit = "ws-eval-live.service";
      user = config.me.username;
    };

    home-manager.users.${config.me.username} = {
      home.packages = [ pkgs.cdpr pkgs.ws ] ++ (optionals cfg.sandbox.enable [ claudeDSH ]);

      systemd.user.services.ws-backup = mkIf (cfg.backupDir != "") {
        Unit = {
          Description = "ws: copy plans, drafts and unpushed work to where backups reach";
          # A pass under way when the configuration is switched is left to
          # finish: started again, the switch would wait for all of it.
          X-SwitchMethod = "keep-old";
        };
        Service = {
          Type = "oneshot";
          # It reads every clone: never in the way of the work itself.
          Nice = 15;
          IOSchedulingClass = "idle";
          ExecStart = "${pkgs.ws}/bin/ws backup --quiet";
        };
      };
      systemd.user.services.ws-gc = {
        Unit = {
          Description = "ws: list the finished workspaces that are safe to remove";
          X-SwitchMethod = "keep-old";
        };
        Service = {
          Type = "oneshot";
          # It asks git about every clone: never in the way of the work.
          Nice = 15;
          IOSchedulingClass = "idle";
          ExecStart = "${pkgs.ws}/bin/ws gc --report";
        };
      };
      systemd.user.timers.ws-gc = mkIf (!catalyst) {
        Unit.Description = "ws: weekly look at what can be removed";
        Timer = {
          OnCalendar = "Mon 09:00";
          Persistent = true;
        };
        Install.WantedBy = [ "timers.target" ];
      };
      # The evals of ws itself, run without anyone asking (pkgs/ws
      # evalauto.go). The scripted suite is free and is skipped unless the
      # build of ws is new; a case that does not pass is put in the Inbox.
      systemd.user.services.ws-eval = {
        Unit = {
          Description = "ws: the scripted evals, for a new build";
          X-SwitchMethod = "keep-old";
        };
        Service = {
          Type = "oneshot";
          Nice = 15;
          IOSchedulingClass = "idle";
          ExecStart = "${pkgs.ws}/bin/ws eval auto";
        };
      };
      systemd.user.timers.ws-eval = mkIf (!catalyst) {
        Unit.Description = "ws: hourly look for a build whose evals have not run";
        Timer = {
          OnCalendar = "*:17";
          Persistent = true;
        };
        Install.WantedBy = [ "timers.target" ];
      };
      # The live cases: real sessions, one at a time, within the tokens
      # allowed above.
      systemd.user.services.ws-eval-live = {
        Unit = {
          Description = "ws: the live evals, once a week";
          X-SwitchMethod = "keep-old";
        };
        Service = {
          Type = "oneshot";
          ExecStart = "${pkgs.ws}/bin/ws eval auto --live";
          # A trial is given up to ten minutes; told to stop, the run
          # stops its sandbox first.
          TimeoutStartSec = "2h";
          TimeoutStopSec = "2min";
          # Only the run itself is ended with the unit: the tmux server
          # that holds every sandbox must never be this unit's to kill.
          KillMode = "process";
        };
      };
      systemd.user.timers.ws-eval-live = mkIf (cfg.evals.live.enable && cfg.sandbox.enable && !catalyst) {
        Unit.Description = "ws: weekly live evals";
        Timer = {
          OnCalendar = "Wed 13:00";
          Persistent = true;
        };
        Install.WantedBy = [ "timers.target" ];
      };
      systemd.user.timers.ws-backup = mkIf (cfg.backupDir != "" && !catalyst) {
        Unit.Description = "ws: periodic backup";
        Timer = {
          OnCalendar = "*:0/10";
          Persistent = true;
        };
        Install.WantedBy = [ "timers.target" ];
      };

      programs.zsh.initContent = ''
        cdgo() { cd "$(command ws workspace "$@")" || return; }
        # `ws send` takes free text, which zsh would otherwise glob: "(...)",
        # "?" and "*" in a message fail with "no matches" or similar.
        alias ws='noglob ws'
        # `ws cd <name>` goes to a workspace or a pull request's clone on the
        # host; only a shell function can change this shell's directory.
        # "function": a plain "ws()" here would have the alias expanded in it.
        function ws {
          if [[ "$1" == cd && $# -eq 2 && "$2" != -* ]]; then
            local d
            d="$(command ws cd "$2")" && cd "$d"
          else
            command ws "$@"
          fi
        }
        # In a shell the ws list opened (key t): say where.
        if [ -n "''${WS_SHELL:-}" ]; then
          PROMPT="[ws:$WS_SHELL] $PROMPT"
        fi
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
