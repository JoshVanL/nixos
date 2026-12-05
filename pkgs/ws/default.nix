{ buildGoModule
, go_1_26_latest
, installShellFiles
, lib
, gh
, libnotify
, makeWrapper
, tmux
, xprop
}:

# Tracks cdgo workspaces and the Claude Code sessions running in them.
# Installed by modules/shell/cdgo; `ws watch` runs from modules/window-manager/x.nix.
(buildGoModule.override { go = go_1_26_latest; }) {
  pname = "ws";
  version = "0.1.0";

  src = ./.;
  vendorHash = "sha256-7K17JaXFsjf163g5PXCb5ng2gYdotnZ2IDKk8KFjNj0=";

  nativeBuildInputs = [ installShellFiles makeWrapper ];
  postInstall = ''
    installShellCompletion --cmd ws --zsh <($out/bin/ws completion zsh)
    install -Dm444 -t $out/share/ws tmux.conf control.md control-settings.json
    wrapProgram $out/bin/ws \
      --prefix PATH : ${lib.makeBinPath [ gh libnotify tmux xprop ]} \
      --set WS_TMUX_CONF $out/share/ws/tmux.conf \
      --set WS_CONTROL_PROMPT $out/share/ws/control.md \
      --set WS_CONTROL_SETTINGS $out/share/ws/control-settings.json
  '';

  meta = {
    description = "Show what every cdgo workspace and Claude Code session is doing";
    mainProgram = "ws";
  };
}
