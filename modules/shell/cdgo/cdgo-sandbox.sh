dir="${1:?Usage: __cdgo_sandbox <workspace-dir>}"

if [ ! -d "$dir" ]; then
  echo ">> Error: workspace directory does not exist: $dir" >&2
  exit 1
fi

uid=$(id -u)
home="$HOME"

args=(
  --unshare-all
  --share-net

  # bwrap's init otherwise outlives the shell for as long as any process
  # inside does (podman's pause process never exits). When the shell exits,
  # the outer bwrap exits and this SIGKILLs everything left in the sandbox.
  --die-with-parent

  # System essentials
  --proc /proc
  --dev /dev
  --tmpfs /tmp

  # Nix store (all tools live here)
  --ro-bind /nix/store /nix/store
  --ro-bind /nix/var /nix/var

  # System binaries and zsh
  --ro-bind /run/current-system /run/current-system

  # FHS shims: /bin/sh and /usr/bin/env (symlinks into /nix/store)
  --ro-bind /bin /bin
  --ro-bind /usr/bin /usr/bin

  # Networking and identity
  --ro-bind /etc/resolv.conf /etc/resolv.conf
  --ro-bind /etc/hosts /etc/hosts
  --ro-bind /etc/ssl /etc/ssl
  --ro-bind /etc/static /etc/static
  --ro-bind /etc/passwd /etc/passwd
  --ro-bind /etc/group /etc/group
  --ro-bind /etc/nsswitch.conf /etc/nsswitch.conf
  --ro-bind /etc/profiles /etc/profiles

  # Timezone: /etc/localtime is a symlink chain into /nix/store (already
  # bound), so a single bind lets glibc resolve the local timezone instead
  # of falling back to UTC.
  --ro-bind /etc/localtime /etc/localtime

  # Empty home, then selective mounts on top
  --tmpfs "$home"
)

# Bind home-manager dotfiles (read-only) so zsh, oh-my-zsh, neovim, etc. work.
# Home-manager creates symlinks from $HOME into /nix/store. We resolve the
# home-manager-files store path from .zshrc and ro-bind the entire tree, which
# recreates all managed dotfile symlinks.
# Skip .ssh — handled separately below so known_hosts can be rw.
# Skip .config — handled separately so git config overlay works.
hm_files=$(readlink "$home/.zshrc" 2>/dev/null | sed 's|/\.zshrc$||')
if [ -n "$hm_files" ] && [ -d "$hm_files" ]; then
  while IFS= read -r entry; do
    name=$(basename "$entry")
    case "$name" in
      .ssh|.config|.local) continue ;;
    esac
    args+=(--ro-bind "$entry" "$home/$name")
  done < <(find "$hm_files" -maxdepth 1 -mindepth 1)
  # Bind .config from home-manager, then overlay git config on top
  if [ -d "$hm_files/.config" ]; then
    args+=(--ro-bind "$hm_files/.config" "$home/.config")
  fi
fi

# .local: writable base with home-manager entries (fonts, desktop files) bound ro on top.
# Neovim needs to write to .local/share/nvim and .local/state/nvim.
args+=(--tmpfs "$home/.local")
if [ -n "$hm_files" ] && [ -d "$hm_files/.local" ]; then
  while IFS= read -r entry; do
    rel="${entry#"$hm_files"/}"
    args+=(--ro-bind "$entry" "$home/$rel")
  done < <(find "$hm_files/.local" -maxdepth 3 -not -type d)
fi

# Podman runs nested inside the sandbox, never via a host socket, so
# containers see only what the sandbox sees.
if [ -n "${CDGO_CONTAINERS_STORAGE_CONF:-}" ]; then
  args+=(
    --tmpfs /var/tmp
    --ro-bind /etc/containers /etc/containers
    --ro-bind /sys /sys
    --dev-bind /dev/net/tun /dev/net/tun
    --setenv CONTAINERS_STORAGE_CONF "$CDGO_CONTAINERS_STORAGE_CONF"
    # Podman rejects a ~/.config it does not own (here: the home-manager
    # store path) unless XDG_CONFIG_HOME is set explicitly.
    --setenv XDG_CONFIG_HOME "$home/.config"
  )
  # Two sandboxes sharing a store would each reset the other's container
  # state, so only the first on a workspace gets it. Every sandbox process
  # inherits the lock fd, so it is held until the sandbox is fully gone.
  # Image layers keep read-only dirs: delete a workspace with
  # `chmod -R u+w <ws> && rm -rf <ws>`.
  mkdir -p "$dir/.containers"
  exec {lockfd}>"$dir/.containers/lock"
  if flock -n "$lockfd"; then
    args+=(--bind "$dir/.containers" "$home/.local/share/containers")
  else
    echo ">> podman storage for this workspace is in use by another sandbox; using in-memory storage" >&2
  fi
fi

# Cache directory (rw) for oh-my-zsh completions, go-build, etc.
if [ -d "$home/.cache" ]; then
  args+=(--bind "$home/.cache" "$home/.cache")
else
  args+=(--dir "$home/.cache")
fi

args+=(
  # The workspace (read-write)
  --bind "$dir" "$dir"
)

# /run/user/$UID: writable tmpfs so neovim can create sockets.
# No SSH agent or other host sockets exposed.
args+=(--tmpfs "/run/user/$uid")

# Claude Code config (read-write for session state)
if [ -e "$home/.claude" ]; then
  args+=(--bind "$home/.claude" "$home/.claude")
fi
if [ -e "$home/.claude.json" ]; then
  args+=(--bind "$home/.claude.json" "$home/.claude.json")
fi

# Go module + build cache (read-only)
if [ -d "$home/go/pkg" ]; then
  args+=(--dir "$home/go" --ro-bind "$home/go/pkg" "$home/go/pkg")
fi

# Extra read-only binds from Nix config
if [ -n "${CDGO_SANDBOX_EXTRA_RO_BINDS:-}" ]; then
  while IFS= read -r path; do
    if [ -n "$path" ] && [ -e "$path" ]; then
      args+=(--ro-bind "$path" "$path")
    fi
  done <<< "$CDGO_SANDBOX_EXTRA_RO_BINDS"
fi

args+=(
  --chdir "$dir"

  --setenv HOME "$home"
  --setenv USER "$(whoami)"
  --setenv CDGO_SANDBOX "1"
  --setenv CDGO_WORKSPACE "$dir"
)

# The token goes through the inherited environment, never --setenv: bwrap's
# argv is world-readable via /proc/<pid>/cmdline, while /proc/<pid>/environ is
# readable only by its owner.
GH_TOKEN=$(cat /persist/etc/github/read-only)
GH_TOKEN_DIAGRIDIO=$(cat /persist/etc/github/diagridio-read-only)
export GH_TOKEN GH_TOKEN_DIAGRIDIO

echo ">> Entering sandbox for: $dir" >&2
# Stop containers gracefully before --die-with-parent kills the rest. libpod
# only exists in the sandbox's private /run/user if podman ran this session.
# shellcheck disable=SC2016
exec bwrap "${args[@]}" -- /run/current-system/sw/bin/bash -c '
  # `ws start` runs a command (Claude on a prompt) before the usual shell.
  if [ -n "${CDGO_SANDBOX_CMD:-}" ]; then
    /run/current-system/sw/bin/zsh -lic "$CDGO_SANDBOX_CMD"
  fi
  /run/current-system/sw/bin/zsh -l
  rc=$?
  if [ -d "$XDG_RUNTIME_DIR/libpod" ]; then
    /run/current-system/sw/bin/podman stop --all >/dev/null
  fi
  exit $rc
'
