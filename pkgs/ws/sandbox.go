package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// config is what the NixOS module (modules/shell/cdgo) sets for ws.
type config struct {
	Groups                map[string][]string `json:"groups"`                // named groups of repos, e.g. daprgo
	Sandbox               bool                `json:"sandbox"`               // whether sandboxes are enabled on this machine
	ExtraRoBinds          []string            `json:"extraRoBinds"`          // host paths bound read-only into every sandbox
	ContainersStorageConf string              `json:"containersStorageConf"` // podman storage config; "" for no podman
	ClaudeMD              string              `json:"claudeMd"`              // the CLAUDE.md copied into a new workspace
	Tokens                map[string]string   `json:"tokens"`                // environment variables for every sandbox, each read from a file
	OwnerTokens           map[string]string   `json:"ownerTokens"`           // for an owner with private repos: the Tokens variable that reads them
	BackupDir             string              `json:"backupDir"`             // where `ws backup` copies plans, drafts and state; "" for off
	BackupKeepDays        int                 `json:"backupKeepDays"`        // days a copy outlives its workspace or clone; 0 for ever
	TrashKeepDays         int                 `json:"trashKeepDays"`         // days a removed workspace stays in the trash (gc.go); 0 for ever
	Models                map[string]string   `json:"models"`                // by kind of session (manager, task, verifier): the model it runs on; none for Claude Code's own
	Lookout               bool                `json:"lookout"`               // a session of ws's own reads what is done on GitHub in the user's name (lookout.go)
	IdleStopHours         float64             `json:"idleStopHours"`         // hours at its prompt after which a session is stopped (idle.go); 0 for never
	ManagerFreshHours     float64             `json:"managerFreshHours"`     // hours a manager of a project that keeps a log works in one conversation before ws starts it on a fresh one (campaign.go); 0 for never
	ProjectWaitCap        int                 `json:"projectWaitCap"`        // rows of one project that may wait on the user before its manager starts no new task (limits.go); 0 for no limit
	ProjectTokensPerDay   float64             `json:"projectTokensPerDay"`   // millions of weighed tokens one project may use a day before its manager starts no new task; 0 for no limit
	MaxLive               int                 `json:"maxLive"`               // sandboxes that run at once; 0 for no limit
	ForkOwner             string              `json:"forkOwner"`             // whose forks get a "fork" remote on each clone; "" for none
	ForkNames             map[string]string   `json:"forkNames"`             // by upstream (owner/name): what the fork is called, where that is not the upstream's name
	WakeSessions          bool                `json:"wakeSessions"`          // tell sessions when their pull requests change (events.go)
	Phone                 phoneConfig         `json:"phone"`                 // the list and its notifications on the user's phone (serve.go, notify.go)
	ReviewAuthors         []string            `json:"reviewAuthors"`         // GitHub logins whose pull requests count as asked of the user when a review is requested of one of their teams
	Dev                   struct {
		Dir string `json:"dir"` // where the dev window's Claude and shell run; "" for no dev window
		// Host paths bound read-only into the dev window's sandbox alone:
		// what it needs to see of the machine it changes.
		ExtraRoBinds []string `json:"extraRoBinds"`
		bus          string   // the filtered system bus to show it (control.go devBus)
	} `json:"dev"`
	Stall   stallConfig `json:"stall"` // when a session counts as stalled or nearly full (stall.go)
	Sources struct {
		Linear linearConfig `json:"linear"` // the company's tracker (linear.go)
		Notion notionConfig `json:"notion"` // pages and databases to read (notion.go)
	} `json:"sources"` // where work comes in from, beside GitHub (source.go)
	Verify struct {
		AtOnce int `json:"atOnce"` // verifiers at work at a time; 0 for the usual few, below 0 for no limit (verify.go)
	} `json:"verify"`
	// The redesign's keys (try.go): each new behaviour is behind one, off
	// by default, so that with all of them off ws is what it was.
	Stuck struct {
		Detect bool `json:"detect"` // say which rows are stuck on their screen, and log it (stuck.go)
		Move   bool `json:"move"`   // list stuck rows first and notify; needs Detect
	} `json:"stuck"`
	Inbox struct {
		Groups      bool `json:"groups"`      // the Inbox in groups, with reasons
		AnswerMenus bool `json:"answerMenus"` // answer a menu from the list
	} `json:"inbox"`
	NewWork struct {
		Enable bool `json:"enable"` // new work proposed by the control session
		Run    bool `json:"run"`    // and run on the user's yes; needs Enable
	} `json:"newWork"`
	// The evals run from timers (evalauto.go).
	Evals struct {
		Live struct {
			Enable    bool    `json:"enable"`    // run the live cases from the weekly timer
			MaxTokens int64   `json:"maxTokens"` // what one such run may use, a cache read as a tenth
			Trials    int     `json:"trials"`    // how often each case is run
			Reserve   float64 `json:"reserve"`   // percentage points of the week left alone
		} `json:"live"`
	} `json:"evals"`
	Progress struct {
		SummaryAt string `json:"summaryAt"` // when the day's summary is sent, as 18:00; "" for never
	} `json:"progress"`
}

func loadConfig() config {
	path := os.Getenv("WS_CONFIG")
	if path == "" {
		path = "/etc/ws/config.json"
	}
	var c config
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	// What the user is trying out, over the new keys only (try.go).
	applyTrials(&c, loadTrials(trialsPath()))
	return c
}

// What runs inside the sandbox: `ws start`'s command (Claude on a prompt)
// if any, then the shell. Containers are stopped gracefully when the shell
// exits, before --die-with-parent kills the rest; libpod only exists in the
// sandbox's private /run/user if podman ran.
const sandboxInit = `
  if [ -n "${CDGO_SANDBOX_CMD:-}" ]; then
    /run/current-system/sw/bin/zsh -lic "$CDGO_SANDBOX_CMD"
  fi
  /run/current-system/sw/bin/zsh -l
  rc=$?
  if [ -d "$XDG_RUNTIME_DIR/libpod" ]; then
    /run/current-system/sw/bin/podman stop --all >/dev/null
  fi
  exit $rc
`

// sandboxArgs builds the bwrap arguments for the workspace at dir. Only the
// workspace, caches and Claude Code's own state are writable. podman says
// whether the workspace's container store is free for this sandbox.
func sandboxArgs(cfg config, home, username string, uid int, dir string, podman bool) []string {
	isDir := func(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	args := []string{
		"--unshare-all",
		"--share-net",
		// bwrap's init otherwise outlives the shell for as long as any process
		// inside does (podman's pause process never exits). When the shell
		// exits, the outer bwrap exits and this kills everything left.
		"--die-with-parent",

		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/tmp",

		// All tools live in the Nix store.
		"--ro-bind", "/nix/store", "/nix/store",
		"--ro-bind", "/nix/var", "/nix/var",
		"--ro-bind", "/run/current-system", "/run/current-system",
		// /bin/sh and /usr/bin/env.
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", "/usr/bin", "/usr/bin",

		// Networking and identity.
		"--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf",
		"--ro-bind", "/etc/hosts", "/etc/hosts",
		"--ro-bind", "/etc/ssl", "/etc/ssl",
		"--ro-bind", "/etc/static", "/etc/static",
		"--ro-bind", "/etc/passwd", "/etc/passwd",
		"--ro-bind", "/etc/group", "/etc/group",
		"--ro-bind", "/etc/nsswitch.conf", "/etc/nsswitch.conf",
		"--ro-bind", "/etc/profiles", "/etc/profiles",
		// A symlink chain into the store; without it glibc falls back to UTC.
		"--ro-bind", "/etc/localtime", "/etc/localtime",

		// An empty home, then selective mounts on top.
		"--tmpfs", home,
	}

	// home-manager links the dotfiles from $HOME into one store path, found
	// through .zshrc. Binding its entries read-only recreates them all, so
	// zsh, oh-my-zsh and neovim work. .ssh is left out, .config and .local
	// are handled below.
	hm := ""
	if l, err := os.Readlink(filepath.Join(home, ".zshrc")); err == nil && isDir(filepath.Dir(l)) {
		hm = filepath.Dir(l)
		entries, _ := os.ReadDir(hm)
		for _, e := range entries {
			switch e.Name() {
			case ".ssh", ".config", ".local":
				continue
			}
			args = append(args, "--ro-bind", filepath.Join(hm, e.Name()), filepath.Join(home, e.Name()))
		}
		if isDir(filepath.Join(hm, ".config")) {
			args = append(args, "--ro-bind", filepath.Join(hm, ".config"), filepath.Join(home, ".config"))
		}
	}

	// .local is writable (neovim writes its state there), with home-manager's
	// entries (fonts, desktop files) read-only on top.
	args = append(args, "--tmpfs", filepath.Join(home, ".local"))
	if hm != "" && isDir(filepath.Join(hm, ".local")) {
		base := filepath.Join(hm, ".local")
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(hm, p)
			depth := strings.Count(rel, string(filepath.Separator))
			if d.IsDir() {
				if depth >= 3 {
					return filepath.SkipDir
				}
				return nil
			}
			args = append(args, "--ro-bind", p, filepath.Join(home, rel))
			return nil
		})
	}

	// Podman runs nested inside the sandbox, never through a host socket, so
	// containers see only what the sandbox sees.
	if cfg.ContainersStorageConf != "" {
		args = append(args,
			"--tmpfs", "/var/tmp",
			"--ro-bind", "/etc/containers", "/etc/containers",
			"--ro-bind", "/sys", "/sys",
			"--dev-bind", "/dev/net/tun", "/dev/net/tun",
			"--setenv", "CONTAINERS_STORAGE_CONF", cfg.ContainersStorageConf,
			// Podman rejects a ~/.config it does not own (here the
			// home-manager store path) unless this is set explicitly.
			"--setenv", "XDG_CONFIG_HOME", filepath.Join(home, ".config"),
		)
		if podman {
			args = append(args, "--bind", filepath.Join(dir, ".containers"), filepath.Join(home, ".local/share/containers"))
		}
	}

	// For oh-my-zsh completions, go-build and the like.
	if cache := filepath.Join(home, ".cache"); isDir(cache) {
		args = append(args, "--bind", cache, cache)
	} else {
		args = append(args, "--dir", cache)
	}

	args = append(args,
		"--bind", dir, dir,
		// A writable tmpfs so neovim can create sockets. No SSH agent or
		// other host socket is exposed.
		"--tmpfs", "/run/user/"+strconv.Itoa(uid),
	)

	// Claude Code's config and state.
	claude := filepath.Join(home, ".claude")
	if exists(claude) {
		args = append(args, "--bind", claude, claude)
		// Claude Code names a session's status file after its process ID,
		// and those start from 1 in every sandbox. Sharing the folder made
		// sandboxes overwrite each other's files, hiding sessions from ws.
		args = append(args, "--bind", sessionsFolder(home, dir), filepath.Join(claude, "sessions"))
		// The saved logins of the other Claude accounts (`ws account`) are
		// not for code a session builds and runs. The live login stays: the
		// session needs it.
		if accounts := filepath.Join(claude, "accounts"); exists(accounts) {
			args = append(args, "--tmpfs", accounts)
		}
	}
	if f := filepath.Join(home, ".claude.json"); exists(f) {
		args = append(args, "--bind", f, f)
	}

	// The Go module cache, one for every sandbox and written by all: a
	// module is downloaded and unpacked once on the machine, not once per
	// workspace. Go locks it for use by several at a time, and checks what
	// it downloads against go.sum; what is already unpacked there is
	// trusted as it is, by every sandbox alike.
	if pkg := filepath.Join(home, "go/pkg"); isDir(pkg) {
		args = append(args, "--dir", filepath.Join(home, "go"), "--bind", pkg, pkg)
	}
	for _, p := range cfg.ExtraRoBinds {
		if p != "" && exists(p) {
			args = append(args, "--ro-bind", p, p)
		}
	}

	// The ws the machine runs now, which changes while a sandbox runs: the
	// folder that holds the link to it, not the link (live.go).
	if live := liveDir(filepath.Join(home, "sandbox", "workspace")); isDir(live) {
		args = append(args, "--ro-bind", live, liveMount)
	}

	return append(args,
		"--chdir", dir,
		"--setenv", "HOME", home,
		"--setenv", "USER", username,
		"--setenv", "CDGO_SANDBOX", "1",
		"--setenv", "CDGO_WORKSPACE", dir,
		"--setenv", liveEnv, liveMount+"/ws",
		// Claude Code stops a session's background shells when free memory
		// looks critically low, which on a machine that fills memory with
		// file cache and compressed swap is all the time. It reads this only
		// from its own environment at start.
		"--setenv", "CLAUDE_CODE_DISABLE_BG_SHELL_PRESSURE_REAP", "1",
		// The user switches accounts with ws: a conversation carries on under the new one, unasked.
		"--setenv", "CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG", "1",
		"--", "/run/current-system/sw/bin/bash", "-c", sandboxInit,
	)
}

// sessionsFolder is where the sandbox for the workspace at dir keeps its
// Claude Code session status files.
func sessionsFolder(home, dir string) string {
	return filepath.Join(home, ".claude", "sandbox-sessions", strings.ReplaceAll(strings.Trim(filepath.Clean(dir), "/"), "/", "_"))
}

// lockFile takes an exclusive lock that every process of the sandbox
// inherits, so it is held until the sandbox is fully gone.
func lockFile(path string) (bool, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT, 0o644) // no O_CLOEXEC: bwrap keeps it
	if err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		syscall.Close(fd)
		return false, nil
	}
	return true, nil
}

// sandbox replaces this process with the sandbox for the workspace at dir.
// It is what a holder runs.
func sandbox(cfg config, home, dir string) error {
	if !cfg.Sandbox {
		return fmt.Errorf("cdgo sandbox is not enabled on this machine")
	}
	dir = filepath.Clean(dir)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("workspace directory does not exist: %s", dir)
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return err
	}
	// One sandbox per workspace, whatever started this one.
	if ok, err := lockFile(filepath.Join(dir, ".sandbox.lock")); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%s already has a sandbox running: ws open %s", dir, filepath.Base(dir))
	}

	podman := false
	if cfg.ContainersStorageConf != "" {
		// Image layers keep read-only dirs: delete a workspace with
		// `chmod -R u+w <ws> && rm -rf <ws>`.
		if err := os.MkdirAll(filepath.Join(dir, ".containers"), 0o755); err != nil {
			return err
		}
		if podman, err = lockFile(filepath.Join(dir, ".containers", "lock")); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); err == nil {
		for _, d := range []string{sessionsFolder(home, dir), filepath.Join(home, ".claude", "sessions")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
	}

	// The tokens go through the inherited environment, never --setenv:
	// bwrap's argv is world-readable in /proc, its environment is not.
	env := os.Environ()
	for name, file := range cfg.Tokens {
		b, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		env = append(env, name+"="+strings.TrimSpace(string(b)))
	}

	username := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	fmt.Fprintf(os.Stderr, ">> Entering sandbox for: %s\n", dir)
	args := append([]string{"bwrap"}, sandboxArgs(cfg, home, username, os.Getuid(), dir, podman)...)
	// A verifier also sees the workspace it verifies, read-only (verify.go).
	if vst, err := loadState(filepath.Join(home, "sandbox", ".ws", "state.json")); err == nil {
		if mount := verifyMount(vst, readProjects(filepath.Dir(dir)), dir); mount != nil {
			args = slices.Insert(args, slices.Index(args, "--chdir"), mount...)
		}
	}
	// A project's manager and its tasks see the project's own folder
	// beside ws's state (shared.go): its repositories to read, and its
	// files, which only the manager writes.
	if sst, err := loadState(filepath.Join(home, "sandbox", ".ws", "state.json")); err == nil {
		if mount := sharedMount(sst, readProjects(filepath.Dir(dir)), filepath.Join(home, "sandbox", ".ws", "state.json"), dir); mount != nil {
			args = slices.Insert(args, slices.Index(args, "--chdir"), mount...)
		}
	}
	// A project's session is its manager, with a door to ws for its tasks
	// (manager.go). The door must outlive the sandbox's start, so this
	// process stays and bwrap is its child.
	// Only for a project the user made a manager, on the host.
	st, _ := loadState(filepath.Join(home, "sandbox", ".ws", "state.json"))
	if _, err := os.Stat(filepath.Join(dir, "PROJECT.md")); err == nil && st.Managers[filepath.Base(dir)] {
		w := world{root: filepath.Dir(dir), statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}
		sock, name := projectDoorPath(dir), filepath.Base(dir)
		closeDoor, err := openDoor(sock, projectDoorAllows(w, name), []string{fromProjectEnv + "=" + name})
		if err != nil {
			return err
		}
		defer closeDoor()
		at := slices.Index(args, "--chdir")
		args = slices.Insert(args, at, "--ro-bind", sock, sock, "--setenv", "WS_DOOR", sock)
		cmd := exec.Command(bwrap, args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.Env = env
		err = cmd.Run()
		if ee, ok := err.(*exec.ExitError); ok {
			closeDoor()
			os.Exit(ee.ExitCode())
		}
		return err
	}
	return syscall.Exec(bwrap, args, env)
}
