{ lib, pkgs, config, ... }:

with lib;
let
  cfg = config.me.shell.cdgo.phone;
  host = cfg.host;
  # A name of the user's own, with a certificate got here, rather than the
  # machine's tailnet name, which Tailscale serves and certifies.
  own = cfg.acme.credentialsFile != "";
  certDir = "/var/lib/acme/${host}";

in {
  # The `ws` list and its notifications on the user's phone
  # (me.shell.cdgo.phone). Two things listen on this machine only:
  #
  #   ws serve   127.0.0.1:8787  the list as web pages
  #   ntfy       127.0.0.1:2586  the notifications `ws watch` publishes
  #
  # and are published over HTTPS, as https://<host>/ and https://<host>:8443/,
  # to the devices signed in to the same tailnet and no others. Being on the
  # tailnet is the login. Nothing is opened to the internet or the local
  # network.
  #
  # Who publishes depends on the name. A tailnet name: `tailscale serve`.
  # A name of the user's own (acme.credentialsFile set), whose DNS record
  # points at this machine's tailnet address: ws serve and ntfy themselves,
  # with a Let's Encrypt certificate, reachable on the Tailscale interface
  # only. No web server sits in front.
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

      services.ntfy-sh = {
        enable = true;
        settings = {
          listen-http = "127.0.0.1:2586";
          behind-proxy = true;
          # The phone app keeps no connection open in the background (iOS
          # does not allow it). For a notification to arrive at once, ntfy
          # asks ntfy.sh to have Apple wake the app, which then fetches the
          # text from here. Only the message's ID goes to ntfy.sh, not its
          # text.
          upstream-base-url = "https://ntfy.sh";
          # Nothing without a login: every program on this machine can
          # reach the port, the sandboxed sessions among them. The two
          # logins (the phone reads, ws publishes) are made by
          # ws-ntfy-auth below and reach ntfy through its environment.
          auth-file = "/var/lib/ntfy-sh/user.db";
          auth-default-access = "deny-all";
          # The address the phone uses. Before a name is set it can only be
          # this machine's own.
          base-url = if host != "" then "https://${host}:8443" else "http://127.0.0.1:2586";
        };
      };

      # Its message cache, across reboots. The service runs as a user systemd
      # makes up for it (DynamicUser), whose state lives under
      # /var/lib/private and is handed to that user at each start; systemd
      # refuses a mount at /var/lib/ntfy-sh itself, which it wants to be a
      # link into there.
      systemd.tmpfiles.rules = [
        "d /persist/var/lib/ntfy-sh 0700 root root - -"
        "d /var/lib/private 0700 root root - -"
      ];
      fileSystems."/var/lib/private/ntfy-sh" = {
        device = "/persist/var/lib/ntfy-sh";
        options = [ "bind" ];
        fsType = "none";
      };

      # The ntfy logins, made once and kept: a user for the phone, which
      # may only read the topic, and a token for ws, which may only publish
      # to it. ntfy gets them, hashed, from ntfy.env; ws and `ws phone` read
      # them from phone.json, which only the user can.
      systemd.services.ws-ntfy-auth = {
        description = "ws: make the ntfy logins for the phone";
        wantedBy = [ "multi-user.target" ];
        before = [ "ntfy-sh.service" ];
        requiredBy = [ "ntfy-sh.service" ];
        after = [ "systemd-tmpfiles-setup.service" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
        };
        path = [ pkgs.coreutils config.services.ntfy-sh.package ];
        script = ''
          dir=/persist/etc/ws
          if [ -s $dir/ntfy.env ] && [ -s $dir/phone.json ]; then
            exit 0
          fi
          umask 077
          mkdir -p $dir
          rand() { tr -dc 'a-z0-9' < /dev/urandom | head -c "$1"; }
          token="tk_$(rand 29)"
          phone="$(rand 24)"
          # ntfy asks for a password twice and prints its hash last.
          hash() { printf '%s\n%s\n' "$1" "$1" | ntfy user hash 2>/dev/null | tr ' ' '\n' | tail -n 1; }
          cat > $dir/ntfy.env <<EOF
          NTFY_AUTH_USERS=phone:$(hash "$phone"):user,ws:$(hash "$(rand 32)"):user
          NTFY_AUTH_ACCESS=phone:ws:read-only,ws:ws:write-only
          NTFY_AUTH_TOKENS=ws:$token
          EOF
          cat > $dir/phone.json <<EOF
          {"ntfyToken": "$token", "ntfyUser": "phone", "ntfyPassword": "$phone"}
          EOF
          chown ${config.me.username} $dir/phone.json
          chmod 0400 $dir/phone.json
          chmod 0711 $dir
        '';
      };
      systemd.services.ntfy-sh.serviceConfig.EnvironmentFile = "/persist/etc/ws/ntfy.env";

      # For `ws watch` to tell whether the user is at the desk, and for
      # `ws phone` to show the login link as a QR code.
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
        serviceConfig = {
          ExecStart = "${pkgs.ws}/bin/ws serve";
          User = config.me.username;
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
      # Readable by the two that serve it, through the acme group: ws
      # serve, which reads it afresh when it changes, and ntfy, restarted
      # on renewal.
      security.acme.certs.${host} = {
        domain = host;
        group = "acme";
        postRun = "systemctl try-restart ntfy-sh.service";
      };

      # Tailscale no longer publishes these ports; what it was told to
      # serve before would keep them taken.
      systemd.services.ws-phone-unpublish = {
        description = "ws: stop tailscale serve, which ws and ntfy replace";
        wantedBy = [ "multi-user.target" ];
        after = [ "tailscaled.service" ];
        before = [ "ws-serve.service" "ntfy-sh.service" ];
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
        };
        script = ''
          ${pkgs.coreutils}/bin/timeout 20 ${config.services.tailscale.package}/bin/tailscale serve reset || true
        '';
      };

      services.ntfy-sh.settings = {
        listen-https = ":8443";
        cert-file = "${certDir}/fullchain.pem";
        key-file = "${certDir}/key.pem";
        behind-proxy = mkForce false;
      };
      systemd.services.ntfy-sh = {
        serviceConfig.SupplementaryGroups = [ "acme" ];
        # Not before there is a certificate to serve.
        wants = [ "acme-${host}.service" ];
        after = [ "acme-${host}.service" ];
      };

      # Only from the tailnet: not the local network, not the internet.
      networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ 443 8443 ];
    })

    (mkIf (!own) {
      # tailscaled remembers what it serves, so this only has to succeed
      # once after signing in (`sudo tailscale up`); it is tried at every
      # boot and rebuild in case it has not.
      systemd.services.ws-phone-publish = {
        description = "ws: publish the phone pages and ntfy to the tailnet";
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
          for map in "443 http://127.0.0.1:8787" "8443 http://127.0.0.1:2586"; do
            set -- $map
            ${pkgs.coreutils}/bin/timeout 20 $ts serve --bg --https="$1" "$2" \
              || echo "not published on port $1 yet: enable Serve and HTTPS for the tailnet (see above), then 'sudo systemctl restart ws-phone-publish'"
          done
        '';
      };
    })
  ]);
}
