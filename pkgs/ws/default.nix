{ buildGoModule
, bubblewrap
, xdg-dbus-proxy
, xdg-utils
, gh-dash
, git
, go_1_26_latest
, installShellFiles
, lib
, gh
, libnotify
, makeWrapper
, tmux
, xprintidle
, xprop
}:

# Creates cdgo workspaces, runs their sandboxes, and tracks the Claude Code
# sessions in them. Settings come from /etc/ws/config.json.
# Installed by modules/shell/cdgo; `ws watch` runs from modules/window-manager/x.nix.
(buildGoModule.override { go = go_1_26_latest; }) {
  pname = "ws";
  version = "0.1.0";

  src = ./.;
  vendorHash = "sha256-olsRWpkQO8snVeJrbDnJ6iW0JHKrcZLg1K0YIjxUQdk=";

  nativeBuildInputs = [ installShellFiles makeWrapper ];
  postInstall = ''
    installShellCompletion --cmd ws --zsh <($out/bin/ws completion zsh)
    install -Dm444 -t $out/share/ws tmux.conf control.md control-settings.json
    wrapProgram $out/bin/ws \
      --prefix PATH : ${lib.makeBinPath [ bubblewrap gh gh-dash git libnotify tmux xdg-dbus-proxy xdg-utils xprintidle xprop ]} \
      --set WS_TMUX_CONF $out/share/ws/tmux.conf \
      --set WS_CONTROL_PROMPT $out/share/ws/control.md \
      --set WS_CONTROL_SETTINGS $out/share/ws/control-settings.json
  '';

  meta = {
    description = "Show what every cdgo workspace and Claude Code session is doing";
    mainProgram = "ws";
  };
}
