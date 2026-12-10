{ lib, pkgs, config, ... }:

with lib;
let
  cfg = config.me.data.catalyst;
  agents = cfg.agents;
  # The repo the bump agents branch from and commit to.
  repo = "/keep/etc/nixos";

  jobsFile = pkgs.writeText "catalyst-cron.json" (builtins.toJSON (mapAttrsToList (name: job: {
    inherit name;
    inherit (job) cron;
  } // filterAttrs (_: v: v != null) {
    inherit (job) unit user workflow appId input;
    # The zone each cron spec is in: a workflow schedule's is UTC unless told.
    timeZone = config.time.timeZone;
  } // optionalAttrs (agents.enable && job.unit != null) {
    doctor = agents.appId;
  }) cfg.jobs));

  agentsConfig = pkgs.writeText "catalyst-agents.json" (builtins.toJSON {
    inherit (agents) llmComponent;
    inherit repo;
    machine = config.me.machineName;
    bump = mapAttrs (_: t: t.instructions) agents.bump;
  });

in {
  options.me.data.catalyst = {
    enable = mkEnableOption "schedule jobs with workflow schedules on Diagrid Catalyst, in place of systemd timers";

    appId = mkOption {
      type = types.str;
      default = "${config.me.machineName}-systemd-timers";
      description = "Catalyst App ID of catalyst-cron, whose credentials `envFile` holds.";
    };

    envFile = mkOption {
      type = types.str;
      default = "/persist/etc/catalyst/${cfg.appId}.env";
      description = ''
        EnvironmentFile holding DAPR_GRPC_ENDPOINT, DAPR_HTTP_ENDPOINT and
        DAPR_API_TOKEN of `appId`.
      '';
    };

    notifyUser = mkOption {
      type = types.nullOr types.str;
      default = config.me.username;
      description = "User shown job failures, and results that ask for it, as desktop notifications.";
    };

    jobs = mkOption {
      default = {};
      description = "systemd units, or workflows of other Catalyst App IDs, to run on a cron schedule.";
      type = types.attrsOf (types.submodule {
        options = {
          cron = mkOption {
            type = types.str;
            description = "Standard 5 field cron spec, in this machine's local time.";
          };
          unit = mkOption {
            type = types.nullOr types.str;
            default = null;
          };
          user = mkOption {
            type = types.nullOr types.str;
            default = null;
            description = "Start `unit` as a user unit of this user.";
          };
          workflow = mkOption {
            type = types.nullOr types.str;
            default = null;
            description = ''
              In place of `unit`, a workflow of App ID `appId` to run with
              `input`. It returns `{ summary, notify }`.
            '';
          };
          appId = mkOption {
            type = types.nullOr types.str;
            default = null;
          };
          input = mkOption {
            type = types.nullOr types.str;
            default = null;
          };
        };
      });
    };

    agents = {
      enable = mkEnableOption ''
        Dapr Agents on Catalyst: job-doctor explains why a job's unit
        failed, and bump keeps pinned packages up to date on branches
      '';

      appId = mkOption {
        type = types.str;
        default = "${config.me.machineName}-agents";
        description = "Catalyst App ID of the agents, whose credentials `envFile` holds.";
      };

      envFile = mkOption {
        type = types.str;
        default = "/persist/etc/catalyst/${agents.appId}.env";
        description = ''
          EnvironmentFile holding DAPR_GRPC_ENDPOINT, DAPR_HTTP_ENDPOINT and
          DAPR_API_TOKEN of `appId`.
        '';
      };

      llmComponent = mkOption {
        type = types.str;
        default = "llm";
        description = "Catalyst conversation component the agents use as their LLM.";
      };

      bump = mkOption {
        default = {};
        description = ''
          Pins in this repo to bump, each by an agent that commits to branch
          bump/<name> of /keep/etc/nixos. Merging is left to you.
        '';
        type = types.attrsOf (types.submodule {
          options = {
            cron = mkOption {
              type = types.str;
              description = "When to check for a new release, as in `jobs`.";
            };
            instructions = mkOption {
              type = types.lines;
              description = "Where the pin is, and where its releases, sources and notes are.";
            };
          };
        });
      };
    };
  };

  config = mkIf cfg.enable (mkMerge [
    {
      # Each job is a workflow schedule on Catalyst, named after it, and a
      # schedule's name is at most 30 letters, digits and "-". Caught here,
      # not when the service starts.
      assertions = mapAttrsToList (name: _: {
        assertion = builtins.match "[A-Za-z0-9-]{1,30}" name != null && !(hasPrefix "dapr-internal-schedule-" name);
        message = "me.data.catalyst.jobs.${name}: a job's name is 1 to 30 letters, digits and '-', not starting with dapr-internal-schedule- (it names its workflow schedule on Catalyst); this one has ${toString (stringLength name)} characters.";
      }) cfg.jobs ++ [{
        # Without it the cron specs would be read as UTC, not as this
        # machine's local time, which is what they are written in.
        assertion = config.time.timeZone != null;
        message = "me.data.catalyst: time.timeZone must be set: each job's cron spec is in it.";
      }];

      # For `catalyst-cron run`, and its completion of job names.
      environment.systemPackages = [ pkgs.catalyst-cron ];
      environment.etc = {
        "catalyst-cron/jobs.json".source = jobsFile;
        "catalyst-cron/env".source = cfg.envFile;
      };

      systemd.services.catalyst-cron = {
        description = "Catalyst workflow scheduler";
        # No network-online.target dependency: a boot without internet must not
        # wait on it. The service retries every 10s until it connects.
        wantedBy = [ "multi-user.target" ];
        path = [ config.systemd.package pkgs.libnotify ];
        # Skip cleanly until the Catalyst App ID has been set up.
        unitConfig = {
          ConditionPathExists = cfg.envFile;
          # Keep restarting for as long as the endpoint is unreachable.
          StartLimitIntervalSec = 0;
        };
        serviceConfig = {
          ExecStart = "${pkgs.catalyst-cron}/bin/catalyst-cron serve --config ${jobsFile}"
            + optionalString (cfg.notifyUser != null) " --notify-user ${cfg.notifyUser}";
          EnvironmentFile = cfg.envFile;
          Restart = "always";
          RestartSec = "10s";
        };
      };
    }

    (mkIf agents.enable {
      me.data.catalyst.jobs = mapAttrs' (name: t: nameValuePair "bump-${name}" {
        inherit (t) cron;
        workflow = "bump";
        appId = agents.appId;
        input = name;
      }) agents.bump;

      me.data.catalyst.agents.bump = {
        claude-code = {
          cron = mkDefault "0 9 * * 1";
          instructions = ''
            Pin: overlays/claude-code.nix, a version and a hash per system.
            Latest version: the "version" field of https://registry.npmjs.org/@anthropic-ai/claude-code/latest
            Sources: https://registry.npmjs.org/@anthropic-ai/claude-code-SUFFIX/-/claude-code-SUFFIX-VERSION.tgz with SUFFIX linux-x64 for x86_64-linux and linux-arm64 for aarch64-linux. They use fetchzip, so prefetch each with unpack.
            Build attribute: pkgs.claude-code
            Release notes: https://raw.githubusercontent.com/anthropics/claude-code/main/CHANGELOG.md
          '';
        };
        diagrid-cli = {
          cron = mkDefault "15 9 * * 1";
          instructions = ''
            Pin: pkgs/diagrid-cli/default.nix, a version and a hash per system.
            Latest version: the RELEASE_VERSION default in https://downloads.diagrid.io/cli/install.sh
            Sources: https://storage.googleapis.com/bkt-p-cli-common-us-central1-95640/vVERSION/diagrid/diagrid_linux_ARCH/diagrid_linux_ARCH.tar.gz with ARCH amd64 for x86_64-linux and arm64 for aarch64-linux. They use fetchurl, so prefetch each without unpack.
            Build attribute: pkgs.diagrid-cli
            Release notes: none are published, so leave the commit body empty.
          '';
        };
        dapr-cli = {
          cron = mkDefault "30 9 * * 1";
          instructions = ''
            Pin: dapr-cli in overlays/dapr.nix: version, the fetchFromGitHub sha256, and vendorHash.
            Latest version: tag_name of https://api.github.com/repos/dapr/cli/releases/latest
            Source hash: prefetch https://github.com/dapr/cli/archive/refs/tags/vVERSION.tar.gz with unpack.
            Build attribute: pkgs.dapr-cli
            Release notes: the body of that GitHub release.
            The overlay builds with nixpkgs' buildGo126Module. If the go directive in https://raw.githubusercontent.com/dapr/cli/vVERSION/go.mod needs a newer Go, reply with the Go version needed and do not commit.
          '';
        };
        catalyst-cron-deps = {
          cron = mkDefault "45 9 * * 1";
          instructions = ''
            Pin: the Go dependencies of pkgs/catalyst-cron (go.mod, go.sum), and vendorHash in pkgs/catalyst-cron/default.nix. This target replaces steps 1 to 3:
            Run update_deps on pkgs/catalyst-cron. If no file changed, reply 'up to date' and stop.
            Set vendorHash to lib.fakeHash, build pkgs.catalyst-cron, and copy the correct hash from the error.
            If the build fails because go.mod needs a newer Go: when pkgs/catalyst-cron/default.nix builds with go_1_26_latest, set its version in overlays/golang.nix to the go line of go.mod, and its hash with prefetch of https://go.dev/dl/goVERSION.src.tar.gz without unpack. Otherwise reply with the Go version needed and do not commit.
            Commit with the first line 'pkgs/catalyst-cron: update dependencies', and a body listing each direct dependency of go.mod that moved, old -> new. Skip release notes.
          '';
        };
        catalyst-agents-deps = {
          cron = mkDefault "15 10 * * 1";
          instructions = ''
            Pin: dapr-agents in pkgs/catalyst-agents/pyproject.toml, and every Python dependency in pkgs/catalyst-agents/uv.lock. This target replaces steps 1 to 3:
            Latest dapr-agents: tag_name of https://api.github.com/repos/dapr/dapr-agents/releases/latest. If it is newer than the pin, edit the pin.
            Run update_deps on pkgs/catalyst-agents. If no file changed, reply 'up to date' and stop.
            Build pkgs.catalyst-agents.
            Commit with the first line 'pkgs/catalyst-agents: update dependencies', and a body listing dapr-agents and each dapr package that moved, old -> new. Release notes of dapr-agents: the body of https://api.github.com/repos/dapr/dapr-agents/releases/tags/vVERSION
          '';
        };
        flake-lock = {
          cron = mkDefault "0 10 * * 1";
          instructions = ''
            Pin: flake.lock. This target replaces steps 1 to 5:
            Run flake_update with no inputs. If nothing changed, reply 'flake.lock up to date' and stop.
            Build the whole system (empty build attribute). Fix small breakages in the repo's modules, such as a renamed or removed nixpkgs package or option. For anything bigger, reply with the failing derivation and its error, and do not commit.
            Commit with the first line 'flake.lock: update', and a body listing each input that moved with its old and new revision date.
          '';
        };
        copilot-vim = {
          cron = mkDefault "30 10 * * 1";
          instructions = ''
            Pin: vim-github-copilot in modules/shell/neovim.nix: version and the fetchFromGitHub sha256. Change only this pin in that file.
            Latest version: the highest vX.Y.Z name in https://api.github.com/repos/github/copilot.vim/tags (the repo publishes tags, not releases).
            Source hash: prefetch https://github.com/github/copilot.vim/archive/refs/tags/vVERSION.tar.gz with unpack.
            Build attribute: empty, the whole system, as the plugin is not a package of its own.
            Release notes: none are published, so leave the commit body empty.
            Commit with the first line 'modules/shell/neovim: update copilot.vim <old> -> <new>'.
          '';
        };
        ponytail = {
          cron = mkDefault "45 10 * * 1";
          instructions = ''
            Pin: ponytail in modules/dev/claude/default.nix: rev and the fetchFromGitHub sha256. Change only this pin in that file.
            Latest version: tag_name of https://api.github.com/repos/DietrichGebert/ponytail/releases/latest
            Source hash: prefetch https://github.com/DietrichGebert/ponytail/archive/refs/tags/TAG.tar.gz with unpack.
            Build attribute: empty, the whole system.
            Release notes: the bodies of the GitHub releases between the old and new tag.
            Commit with the first line 'modules/dev/claude: update ponytail <old> -> <new>'. End the body with the line 'Compare: https://github.com/DietrichGebert/ponytail/compare/<old>...<new>', as this is prompt text a human must read before merging.
          '';
        };
        no-ai-slop = {
          cron = mkDefault "0 11 * * 1";
          instructions = ''
            Pin: no-ai-slop in modules/dev/claude/default.nix: rev and the fetchFromGitHub sha256. Change only this pin in that file.
            Latest version: tag_name of https://api.github.com/repos/petergyang/no-ai-slop/releases/latest
            Source hash: prefetch https://github.com/petergyang/no-ai-slop/archive/refs/tags/TAG.tar.gz with unpack.
            Build attribute: empty, the whole system.
            Release notes: the bodies of the GitHub releases between the old and new tag.
            Commit with the first line 'modules/dev/claude: update no-ai-slop <old> -> <new>'. End the body with the line 'Compare: https://github.com/petergyang/no-ai-slop/compare/<old>...<new>', as this is prompt text a human must read before merging.
          '';
        };
        go = {
          cron = mkDefault "15 11 * * 1";
          instructions = ''
            Pin: go_1_26_latest in overlays/golang.nix: version and the fetchurl hash.
            Latest version: the go1.26.N "version" in https://go.dev/dl/?mode=json, without its 'go' prefix. Stay on 1.26: never move to another minor line. If no go1.26 version is listed, reply that Go 1.26 is no longer supported and do not commit.
            Source hash: prefetch https://go.dev/dl/goVERSION.src.tar.gz without unpack.
            Build attribute: pkgs.go_1_26_latest, then pkgs.ws to check a package that builds with it.
            Release notes: the go1.26 minor revisions section of https://go.dev/doc/devel/release
          '';
        };
        ws-deps = {
          cron = mkDefault "30 11 * * 1";
          instructions = ''
            Pin: the Go dependencies of pkgs/ws (go.mod, go.sum), and vendorHash in pkgs/ws/default.nix. This target replaces steps 1 to 3:
            Run update_deps on pkgs/ws. If no file changed, reply 'up to date' and stop.
            Set vendorHash to lib.fakeHash, build pkgs.ws, and copy the correct hash from the error.
            If the build fails because go.mod needs a newer Go: set the version of go_1_26_latest in overlays/golang.nix to the go line of go.mod, and its hash with prefetch of https://go.dev/dl/goVERSION.src.tar.gz without unpack.
            Commit with the first line 'pkgs/ws: update dependencies', and a body listing each direct dependency of go.mod that moved, old -> new. Skip release notes.
          '';
        };
        cdpr-deps = {
          cron = mkDefault "45 11 * * 1";
          instructions = ''
            Pin: the Go dependencies of pkgs/cdpr (go.mod, go.sum), and vendorHash in pkgs/cdpr/default.nix. This target replaces steps 1 to 3:
            Run update_deps on pkgs/cdpr. If no file changed, reply 'up to date' and stop.
            Set vendorHash to lib.fakeHash, build pkgs.cdpr, and copy the correct hash from the error.
            If the build fails because go.mod needs a newer Go: set the version of go_1_26_latest in overlays/golang.nix to the go line of go.mod, and its hash with prefetch of https://go.dev/dl/goVERSION.src.tar.gz without unpack.
            Commit with the first line 'pkgs/cdpr: update dependencies', and a body listing each direct dependency of go.mod that moved, old -> new. Skip release notes.
          '';
        };
        zfs-uploader = {
          cron = mkDefault "0 12 * * 1";
          instructions = ''
            Pin: zfs_uploader in pkgs/zfs_uploader/default.nix: its version and fetchFromGitHub hash. Leave the APScheduler pin in that file alone.
            Latest version: tag_name of https://api.github.com/repos/ddebeau/zfs_uploader/releases/latest (tags have no 'v' prefix).
            Source hash: prefetch https://github.com/ddebeau/zfs_uploader/archive/refs/tags/VERSION.tar.gz with unpack.
            Build attribute: pkgs.zfs_uploader
            Release notes: the body of that GitHub release.
            This package uploads the machine's backups, and a new version must keep working with the config file and the backups already in the bucket. Before editing anything, read https://github.com/ddebeau/zfs_uploader/compare/OLD...NEW.diff and the release notes of every version in between.
            Do not commit, and reply with what you found, if any of these hold or you cannot rule one out: the major version changed; a config key was renamed, removed or newly required; the backup.db format, the S3 object names or the snapshot names changed; the command 'zfsup --config-path FILE --log-path FILE backup' or its behaviour of running each job once when the config has no cron changed; the entry point zfs_uploader.__main__:cli moved; a dependency was added or needs a different version, APScheduler included.
            Otherwise commit, with a body that says what you checked for each of those points, and ends with the line 'Compare: https://github.com/ddebeau/zfs_uploader/compare/<old>...<new>'.
          '';
        };
      };

      systemd.services.catalyst-agents = {
        description = "Dapr Agents on Catalyst: job-doctor and bump";
        # No network-online.target dependency: a boot without internet must not
        # wait on it. The service retries every 10s until it connects.
        wantedBy = [ "multi-user.target" ];
        # go, uv and python313 for bump's update_deps.
        path = [ config.nix.package config.systemd.package pkgs.git pkgs.go pkgs.uv pkgs.python313 ];
        environment = {
          CATALYST_AGENTS_CONFIG = agentsConfig;
          # The real home is hidden, so nix and git keep their caches here.
          HOME = "/var/lib/catalyst-agents";
          GIT_AUTHOR_NAME = "catalyst-agents";
          GIT_AUTHOR_EMAIL = "catalyst-agents@${config.me.machineName}";
          GIT_COMMITTER_NAME = "catalyst-agents";
          GIT_COMMITTER_EMAIL = "catalyst-agents@${config.me.machineName}";
        };
        # Skip cleanly until the agents' App ID has been set up.
        unitConfig = {
          ConditionPathExists = agents.envFile;
          StartLimitIntervalSec = 0;
        };
        serviceConfig = {
          ExecStart = getExe pkgs.catalyst-agents;
          # Bump commits to the user's repo, and job-doctor reads the user's
          # journal and unit files.
          User = config.me.username;
          EnvironmentFile = agents.envFile;
          # Holds the bump worktrees.
          StateDirectory = "catalyst-agents";
          Restart = "always";
          RestartSec = "10s";

          # Sandbox. The filesystem is read-only, with home, /keep and
          # /persist hidden, apart from: the repo (read-only, with .git
          # writable for the bump branches and pending-review for the list of
          # them), the user's unit files, and the state directory. No devices,
          # capabilities, or new privileges.
          ProtectSystem = "strict";
          ProtectHome = "tmpfs";
          TemporaryFileSystem = [ "/keep:ro" "/persist:ro" ];
          BindReadOnlyPaths = [
            repo
            "-/home/${config.me.username}/.config/systemd/user"
          ];
          BindPaths = [ "${repo}/.git" "${repo}/pending-review" ];
          PrivateTmp = true;
          PrivateDevices = true;
          PrivateIPC = true;
          ProtectProc = "invisible";
          ProtectHostname = true;
          ProtectClock = true;
          ProtectKernelTunables = true;
          ProtectKernelModules = true;
          ProtectKernelLogs = true;
          ProtectControlGroups = true;
          NoNewPrivileges = true;
          CapabilityBoundingSet = "";
          RestrictSUIDSGID = true;
          RestrictNamespaces = true;
          RestrictRealtime = true;
          LockPersonality = true;
          RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" "AF_INET6" ];
          SystemCallArchitectures = "native";
          SystemCallFilter = [ "@system-service" ];
        };
      };
    })
  ]);
}
