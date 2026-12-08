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
        # On the dataset that is uploaded; the workspaces themselves are not.
        backupDir = "/persist/home/.local/share/ws";
        # Read-only tokens: sessions draft, they never push or post.
        ownerTokens.diagridio = "GH_TOKEN_DIAGRIDIO";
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
