{ lib, pkgs, config, ... }:
with lib;

let
  cfg = config.me.roles;

in {
  config = mkIf (elem "dev" cfg.assume) {
    me = {
      dev = {
        git = {
          enable = true;
          username = "joshvanl";
          email = "me@joshvanl.dev";
        };
        build.enable = true;
        c.enable = true;
        cloud.enable = true;
        crypto.enable = true;
        go = {
          enable = true;
          #extraProxies = ["http://gocache.joshvanl.dev"];
        };
        grpc.enable = true;
        kube.enable = true;
        data.enable = true;
        image.enable = true;
        python.enable = true;
        rust.enable = true;
        dotnet.enable = true;
        java.enable = true;
        node.enable = true;
        ai.enable = true;
      };

      # Sessions in a sandbox say where they stand (ws status) before a turn
      # ends, which the ws list and the control Claude read.
      dev.claude.statusHooks = true;

      shell.cdgo = {
        enable = true;
        forkOwner = "joshvanl";
        forkNames."dapr/docs" = "dapr-docs";
        # On the dataset that is uploaded; the workspaces themselves are not.
        backupDir = "/persist/home/.local/share/ws";
        # Read-only tokens: sessions draft, they never push or post.
        ownerTokens.diagridio = "GH_TOKEN_DIAGRIDIO";
        # The dev window's session changes this machine, so it may read how
        # the machine fares. Nothing here is writable, and no credentials:
        # /persist stays hidden.
        dev.extraRoBinds = [
          # journalctl. Readable through the user's wheel group, which the
          # sandbox keeps.
          "/var/log/journal"
          "/run/log/journal"
          "/etc/machine-id"
          # systemctl status and show. ws never binds the bus itself: the dev
          # window gets a stand-in that reaches systemd alone, since logind
          # would power the machine off for it. Changing a unit needs polkit,
          # which has no agent in the sandbox.
          "/run/dbus/system_bus_socket"
          "/run/systemd"
          # The bump agents' worktrees.
          "/var/lib/catalyst-agents"
        ];
        sandbox = {
          enable = true;
          tokens = {
            GH_TOKEN = "/persist/etc/github/read-only";
            GH_TOKEN_DIAGRIDIO = "/persist/etc/github/diagridio-read-only";
          };
        };
      };

      networking.podman = {
        enable = true;
        #mirrorDomain = "containercache.joshvanl.dev";
        #mirrors = [
        #  "docker.io"
        #  "ghcr.io"
        #  "quay.io"
        #  "registry.k8s.io"
        #  "mcr.microsoft.com"
        #];
      };
    };
  };
}
