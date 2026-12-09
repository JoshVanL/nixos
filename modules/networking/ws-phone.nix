{ lib, pkgs, config, ... }:

with lib;
let
  cfg = config.me.shell.cdgo.phone;
  host = cfg.host;
  # A name of the user's own, with a certificate got here, rather than the
  # machine's tailnet name, which Tailscale serves and certifies.
  own = cfg.acme.credentialsFile != "";

in {
  # The `ws` list on the user's phone (me.shell.cdgo.phone): `ws serve`, the
  # list as web pages, published over HTTPS as https://<host>/ to the
  # devices signed in to the same tailnet and no others. Nothing is opened
  # to the internet or the local network, and the pages themselves ask for
  # a sign-in (`ws phone`), since every program on this machine can reach
  # the port. Notifications go out from `ws watch` as Web Push, to the
  # phone's own push service, which needs nothing here.
  #
  # Who publishes depends on the name. A tailnet name: `tailscale serve`.
  # A name of the user's own (acme.credentialsFile set), whose DNS record
  # points at this machine's tailnet address: ws serve itself, with a Let's
  # Encrypt certificate, reachable on the Tailscale interface only. No web
  # server sits in front.
  config = mkIf (config.me.shell.cdgo.enable && cfg.enable) (mkMerge [
    {
      assertions = [
        {
          assertion = config.me.networking.tailscale.enable;
          message = "me.shell.cdgo.phone needs me.networking.tailscale.enable: Tailscale is how the phone reaches this machine.";
        }
        {
          assertion = !own || (host != "" && cfg.acme.email != "");
          message = "me.shell.cdgo.phone.acme needs phone.host and acme.email.";
        }
      ];

      # For `ws watch` to tell whether the user is at the desk, and for
      # `ws phone` to show the sign-in link as a QR code.
      environment.systemPackages = [ pkgs.xprintidle pkgs.qrencode ];

      # As the user, whose list it serves, but started by the system: it
      # then gets the certificate's group and the right to the HTTPS port
      # from here, with no change to the user's own login.
      systemd.services.ws-serve = let
        user = config.users.users.${config.me.username};
      in {
        description = "ws: the list as web pages for the phone";
        wantedBy = [ "multi-user.target" ];
        after = [ "network.target" ] ++ optional own "acme-${host}.service";
        environment = {
          HOME = user.home;
          XDG_RUNTIME_DIR = "/run/user/${toString user.uid}";
        };
        # What it starts (the control Claude, through the user's own
        # service manager) finds the user's programs as a login would.
        path = [ "/etc/profiles/per-user/${config.me.username}" "/run/current-system/sw" "/run/wrappers" ];
        serviceConfig = {
          ExecStart = "${pkgs.ws}/bin/ws serve";
          User = config.me.username;
          # Only ws serve itself is stopped with the service. Should the
          # tmux server that holds the sandboxes ever have been started
          # from here, a restart or a rebuild must not take it along.
          KillMode = "process";
          SupplementaryGroups = optional own "acme";
          AmbientCapabilities = optional own "CAP_NET_BIND_SERVICE";
          Restart = "always";
          RestartSec = 5;
        };
      };
    }

    (mkIf own {
      me.networking.acme = {
        enable = true;
        dnsProvider = "cloudflare";
        inherit (cfg.acme) email credentialsFile;
      };
      # Readable by ws serve through the acme group; it reads the
      # certificate afresh when it changes.
      security.acme.certs.${host} = {
        domain = host;
        group = "acme";
      };

      # Tailscale does not publish the port; what it was told to serve
      # before would keep it taken.
      systemd.services.ws-phone-unpublish = {
        description = "ws: stop tailscale serve, which ws serve replaces";
        wantedBy = [ "multi-user.target" ];
        after = [ "tailscaled.service" ];
        before = [ "ws-serve.service" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
        };
        script = ''
          ${pkgs.coreutils}/bin/timeout 20 ${config.services.tailscale.package}/bin/tailscale serve reset || true
        '';
      };

      # Only from the tailnet: not the local network, not the internet.
      networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ 443 ];
    })

    (mkIf (!own) {
      # tailscaled remembers what it serves, so this only has to succeed
      # once after signing in (`sudo tailscale up`); it is tried at every
      # boot and rebuild in case it has not.
      systemd.services.ws-phone-publish = {
        description = "ws: publish the phone pages to the tailnet";
        wantedBy = [ "multi-user.target" ];
        after = [ "tailscaled.service" ];
        wants = [ "tailscaled.service" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
        };
        script = ''
          ts=${config.services.tailscale.package}/bin/tailscale
          if ! $ts status >/dev/null 2>&1; then
            echo "Tailscale is not signed in: run 'sudo tailscale up', then 'sudo systemctl restart ws-phone-publish'"
            exit 0
          fi
          # With Serve or HTTPS not yet enabled for the tailnet, tailscale
          # prints where to enable it and then waits for that to happen. A
          # boot or a rebuild must not wait with it.
          ${pkgs.coreutils}/bin/timeout 20 $ts serve --bg --https=443 http://127.0.0.1:8787 \
            || echo "not published yet: enable Serve and HTTPS for the tailnet (see above), then 'sudo systemctl restart ws-phone-publish'"
        '';
      };
    })
  ]);
}
