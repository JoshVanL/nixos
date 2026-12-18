package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// The control session: a Claude Code session on the host that sees every
// workspace and suggests what the user should do next. Its instructions
// (control.md) and permission rules (control-settings.json) ship with ws and
// are passed on the command line: Claude Code ignores a project CLAUDE.md
// and settings in a directory nobody has trusted yet.
const controlName = "control"

func controlDir(home string) string {
	return filepath.Join(home, "sandbox", "control")
}

// controlArgs are the claude options every control Claude runs with: its
// instructions, its settings, and default permission mode, so the ask rules
// hold whatever the user's default mode is.
func controlArgs(home string) ([]string, error) {
	prompt, base := os.Getenv("WS_CONTROL_PROMPT"), os.Getenv("WS_CONTROL_SETTINGS")
	if prompt == "" || base == "" {
		return nil, fmt.Errorf("WS_CONTROL_PROMPT and WS_CONTROL_SETTINGS are not set; run the packaged ws")
	}
	var settings map[string]any
	b, err := os.ReadFile(base)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &settings); err != nil {
		return nil, fmt.Errorf("%s: %w", base, err)
	}
	// The global CLAUDE.md is for the sessions doing the work.
	global := filepath.Join(home, ".claude", "CLAUDE.md")
	settings["claudeMdExcludes"] = []string{global, resolve(global)}
	// Shell commands that read (grep, cat) ask outside the working
	// directories whatever the Read rules say, so what the control Claude
	// reads all day is made one: the workspaces and the conversations.
	if p, ok := settings["permissions"].(map[string]any); ok {
		p["additionalDirectories"] = []string{filepath.Join(home, "sandbox", "workspace"), filepath.Join(home, ".claude", "projects")}
	}
	// In the control directory: the one place both the host and the
	// control Claude's sandbox see.
	path := filepath.Join(controlDir(home), ".ws-settings.json")
	if b, err = json.Marshal(settings); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return nil, err
	}
	return []string{"--append-system-prompt-file", prompt, "--settings", path, "--permission-mode", "default"}, nil
}

// readOnlyTools are what `ws brief` may use; nothing in it can change
// anything.
var readOnlyTools = []string{
	"Bash(ws --json)", "Bash(ws --json *)", "Bash(ws log *)", "Bash(ws peek *)",
	"Bash(ws account --json)", "Bash(ws project)", "Bash(ws project --json)", "Bash(ws project * --json)", "Bash(ws help)", "Bash(ws help *)", "Bash(ws view *)", "Bash(ws diff *)", "Read",
}

// cleanEnv is the environment without the markers of a Claude session ws may
// run in, so a Claude it starts does not take itself for a child session.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDE") && !strings.HasPrefix(kv, "AI_AGENT=") {
			env = append(env, kv)
		}
	}
	return env
}

// startControl starts the control session in a holder.
func startControl(home string) error {
	dir := controlDir(home)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	args, err := controlArgs(home)
	if err != nil {
		return err
	}
	words := append([]string{"claude"}, args...)
	// In a sandbox where the machine has them, with a door to ws (door.go).
	if loadConfig().Sandbox {
		self, err := exec.LookPath("ws")
		if err != nil {
			if self, err = os.Executable(); err != nil {
				return err
			}
		}
		words = []string{self, "__control-box"}
	}
	out, err := tmux(append([]string{"new-session", "-d", "-s", controlName, "-c", dir}, words...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to start the control session: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// The dev window: the Claude session that works on ws and the machine's own
// configuration, with a shell beside it. Claude runs in a sandbox, as every
// session does, so it can work without permission prompts: it can change
// the configuration's directory and build it, and nothing else. The shell
// beside it is the user's own, on the host: switching the machine to what
// was built needs root, which no sandbox has.
const devName = "dev"

// devSandboxArgs are the bwrap arguments for the dev window's Claude: a
// sandbox as a workspace gets (sandboxArgs) on the configuration's
// directory, with the workspaces and ws's settings added read-only, since
// ws is what it works on. It also gets what the settings name of the host
// to read (the journal, the state of units), and with door, the socket of
// its door to ws (devDoorAllows), that too.
func devSandboxArgs(cfg config, home, username string, uid int, root, dir, command, door string) []string {
	cfg.ContainersStorageConf = "" // no container store in the repository
	args := sandboxArgs(cfg, home, username, uid, dir, false)
	args = args[:slices.Index(args, "--chdir")]
	for _, p := range append([]string{root, "/etc/ws", door}, cfg.Dev.ExtraRoBinds...) {
		// Never the system bus itself: over it, logind lets a local user
		// power the machine off. Only its filtered stand-in (devBus).
		if p == systemBus {
			if cfg.Dev.bus != "" {
				args = append(args, "--ro-bind", cfg.Dev.bus, systemBus)
			}
			continue
		}
		if p != "" && exists("", p) {
			args = append(args, "--ro-bind", p, p)
		}
	}
	if door != "" {
		args = append(args, "--setenv", "WS_DOOR", door)
	}
	return append(args,
		"--chdir", dir,
		"--setenv", "HOME", home,
		"--setenv", "USER", username,
		"--setenv", "CDGO_SANDBOX", "1",
		"--setenv", "CLAUDE_CODE_DISABLE_BG_SHELL_PRESSURE_REAP", "1",
		// The user switches accounts with ws: a conversation carries on under the new one, unasked.
		"--setenv", "CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG", "1",
		"--", "/run/current-system/sw/bin/zsh", "-lic", command,
	)
}

// devBox opens the dev window's door to ws, then runs its sandbox until
// that ends. It is what the dev holder's first pane runs.
func devBox(w world, cfg config, home, dir string) error {
	if !cfg.Sandbox {
		return fmt.Errorf("cdgo sandbox is not enabled on this machine")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return err
	}
	// Not in the directory: it is a repository, and the lock is not its.
	if err := os.MkdirAll(runDir(), 0o700); err != nil {
		return err
	}
	if ok, err := lockFile(filepath.Join(runDir(), "dev.lock")); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("the dev window is already running: ws dev")
	}
	for _, d := range []string{sessionsFolder(home, dir), filepath.Join(home, ".claude", "sessions")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	command := sandboxClaude
	if id, _ := lastConversation(w.projectsDir, dir); id != "" {
		command += " --resume " + shellQuote(id)
	}
	// As for a workspace: through the environment, never bwrap's argv.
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
	self, err := exec.LookPath("ws")
	if err != nil {
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	door := filepath.Join(runDir(), "dev-door.sock")
	_ = os.Remove(door) // left by a dev window that was killed
	l, err := net.Listen("unix", door)
	if err != nil {
		return err
	}
	defer os.Remove(door)
	defer l.Close()
	if err := os.Chmod(door, 0o600); err != nil {
		return err
	}
	go serveDoor(l, self, devDoorAllows, nil)

	if slices.Contains(cfg.Dev.ExtraRoBinds, systemBus) {
		sock, stop, err := devBus()
		if err != nil {
			fmt.Fprintf(os.Stderr, "ws: no system bus in the dev window (systemctl will not work there): %s\n", err)
		} else {
			defer stop()
			cfg.Dev.bus = sock
		}
	}
	cmd := exec.Command(bwrap, devSandboxArgs(cfg, home, username, os.Getuid(), w.root, dir, command, door)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	return cmd.Run()
}

// hostHolder reports whether a holder is one of ws's own windows on the
// host, not a workspace's sandbox.
func hostHolder(name string) bool {
	return name == controlName || name == devName
}

// startDev starts the dev window in a holder: Claude on the left, in its
// sandbox and carrying on its last conversation there, and the user's shell
// on the right.
func startDev(w world, dir string) error {
	if dir == "" {
		return fmt.Errorf("no directory is set for the dev window (me.shell.cdgo.dev.dir)")
	}
	if _, err := os.Stat(dir); err != nil {
		return err
	}
	self, err := exec.LookPath("ws")
	if err != nil {
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	// When Claude ends, so does the window: left open, its shell would
	// become the first pane, the one ws reads and types into as Claude's.
	// A sandbox that could not start says why first.
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	const pane0 = `"$1" __dev-box || { echo; echo "The dev window's Claude did not start, or ended with an error. Press Enter to close."; read -r _; }; "$2" -L ws kill-session -t "=$3"`
	out, err := tmux("new-session", "-d", "-s", devName, "-x", "220", "-y", "50", "-c", dir, "/bin/sh", "-c", pane0, "sh", self, tmuxBin, devName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to start the dev window: %s", strings.TrimSpace(string(out)))
	}
	// -d: Claude's pane stays the one typed into.
	if out, err := tmux("split-window", "-h", "-d", "-l", "35%", "-t", "="+devName+":", "-c", dir).CombinedOutput(); err != nil {
		return fmt.Errorf("the dev window has no shell beside it: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// openDev opens the dev window in this terminal, starting it if needed.
func openDev(w world, dir string) error {
	h, err := findHolder(w.root, devName)
	if err != nil {
		if err := startDev(w, dir); err != nil {
			return err
		}
		if h, err = findHolder(w.root, devName); err != nil {
			return err
		}
	}
	return attach(h)
}

// ask opens the control session, starting it if needed, with the question
// typed in when there is one.
func ask(w world, home, question string) error {
	h, err := findHolder(w.root, controlName)
	if err != nil {
		if err := startControl(home); err != nil {
			return err
		}
		if h, err = findHolder(w.root, controlName); err != nil {
			return err
		}
		if question != "" && !waitForSession(w, h, 30*time.Second) {
			fmt.Fprintf(os.Stderr, "ws: first run: Claude Code asks whether to trust %s. Answer it, then type your question.\n", controlDir(home))
			time.Sleep(3 * time.Second)
			return attach(h)
		}
	}
	if question != "" {
		if err := send(w.root, w.sessionsDir, home, controlName, question); errors.Is(err, errStuck) {
			fmt.Fprintf(os.Stderr, "ws: %s\n", err)
			time.Sleep(2 * time.Second)
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "ws: your question was not typed in, type it there: %s\n", err)
			time.Sleep(2 * time.Second)
		}
	}
	return attach(h)
}

// waitForSession waits until the Claude session in a new holder is up and
// at its prompt, and reports whether it is. It gives up at once on the question
// Claude Code asks the first time it runs in a directory, which the user has
// to answer.
func waitForSession(w world, h holder, limit time.Duration) (ready bool) {
	ownNS, _ := os.Readlink("/proc/self/ns/pid")
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if screen, _ := tmux("capture-pane", "-p", "-t", pane(h.Name)).Output(); strings.Contains(string(screen), "trust this folder") {
			return false
		}
		for _, s := range liveSessions(w.sessionsDir) {
			if h.owns(s, ownNS) && (s.Status == "idle" || s.Status == "shell") {
				// Let the prompt finish drawing before typing into it.
				time.Sleep(time.Second)
				return true
			}
		}
	}
	return false
}

type briefCache struct {
	At   time.Time `json:"at"`
	Key  string    `json:"key"` // attentionKey of the rows when the brief was made
	Text string    `json:"text"`
}

func briefPath() string {
	return filepath.Join(runDir(), "brief.json")
}

// attentionKey names the rows that need the user, so a brief can tell
// whether it still describes the present.
func attentionKey(rs []row) string {
	var k []string
	for _, r := range rs {
		if needsUser(r.Level) {
			k = append(k, r.Level+":"+r.Name())
		}
	}
	sort.Strings(k)
	return strings.Join(k, ",")
}

// brief runs the control Claude once, read-only, and caches its answer.
// It can take a minute, so each step it takes (a command it runs, a file it
// reads) is written to progress as it happens; nil for none.
func brief(home, key string, claudeArgs []string, progress io.Writer) (string, error) {
	base, err := controlArgs(home)
	if err != nil {
		return "", err
	}
	args := append([]string{"-p", "--output-format", "stream-json", "--verbose",
		"--allowedTools", strings.Join(readOnlyTools, ",")}, base...)
	args = append(args, claudeArgs...)
	args = append(args, "--", "Brief me.")
	cmd := exec.Command("claude", args...)
	cmd.Dir, cmd.Env, cmd.Stderr = controlDir(home), cleanEnv(), os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("claude: %w", err)
	}
	text := ""
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 16<<20) // one event per line; tool results can be large
	for sc.Scan() {
		var e struct {
			Type    string `json:"type"`
			Result  string `json:"result"`
			Message struct {
				Content []struct {
					Type  string `json:"type"`
					Input struct {
						Command  string `json:"command"`
						FilePath string `json:"file_path"`
					} `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		if e.Type == "result" {
			text = strings.TrimSpace(e.Result)
		}
		if e.Type != "assistant" || progress == nil {
			continue
		}
		for _, c := range e.Message.Content {
			if step := c.Input.Command + c.Input.FilePath; c.Type == "tool_use" && step != "" {
				fmt.Fprintf(progress, "  checking: %s\n", short(oneLine(step), 100))
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("claude: %w", err)
	}
	if text == "" {
		return "", fmt.Errorf("claude gave no answer")
	}
	b, _ := json.Marshal(briefCache{At: time.Now(), Key: key, Text: text})
	if err := os.MkdirAll(filepath.Dir(briefPath()), 0o700); err == nil {
		_ = os.WriteFile(briefPath(), b, 0o600)
	}
	return text, nil
}

// briefedKey is the attentionKey the last brief was made for.
func briefedKey() string {
	var c briefCache
	b, _ := os.ReadFile(briefPath())
	_ = json.Unmarshal(b, &c)
	return c.Key
}

// nextLine is the first line of the last brief, with its age, while it is
// still about the same rows.
func nextLine(rs []row, now time.Time) string {
	var c briefCache
	b, err := os.ReadFile(briefPath())
	if err != nil || json.Unmarshal(b, &c) != nil {
		return ""
	}
	if c.Key != attentionKey(rs) {
		return ""
	}
	for _, l := range strings.Split(c.Text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return fmt.Sprintf("Next (control, %s): %s", agoText(now.Sub(c.At)), strings.TrimLeft(l, "#*> "))
		}
	}
	return ""
}

// briefItems splits a brief into its numbered items, each with the lines
// that continue it.
func briefItems(text string) []string {
	var items []string
	item := regexp.MustCompile(`^\d+\.\s`)
	for _, l := range strings.Split(text, "\n") {
		switch {
		case item.MatchString(l):
			items = append(items, l)
		case len(items) > 0 && strings.TrimSpace(l) != "" && !strings.HasPrefix(l, "Going cold"):
			items[len(items)-1] += "\n" + l
		case len(items) > 0 && strings.HasPrefix(l, "Going cold"):
			return items
		}
	}
	return items
}

// handoff is the message `ws next` sends a session: what the last brief
// said about it, and a request for the exact steps left for the user.
func handoff(name string, now time.Time) string {
	var c briefCache
	var about []string
	if b, err := os.ReadFile(briefPath()); err == nil && json.Unmarshal(b, &c) == nil && now.Sub(c.At) < 2*time.Hour {
		// The whole name: "docs" must not pick up "docs-update-version" or
		// "dapr/docs#12".
		whole := regexp.MustCompile(`(^|[^\w./#-])` + regexp.QuoteMeta(name) + `($|[^\w/#-])`)
		for _, it := range briefItems(c.Text) {
			if whole.MatchString(it) {
				// Without the ws command and time estimate, which are for the user.
				about = append(about, oneLine(forUser.ReplaceAllString(item0.ReplaceAllString(it, ""), "")))
			}
		}
	}
	msg := ""
	if len(about) > 0 {
		msg = "My control session, which looks across all my workspaces, noted this about your work: " +
			strings.Join(about, " ") + " "
	}
	return msg + "Check that against where things actually stand now. Do whatever part you can do yourself first. " +
		"Then give me a numbered list of exactly what is left for me to do, in order, each step as a command or text " +
		"I can copy and paste, with where to run or post it. Do not push or post anything yourself."
}

var (
	item0   = regexp.MustCompile(`^\d+\.\s+`)
	forUser = regexp.MustCompile("[:,]?\\s*`ws [^`]*`|\\s*\\(\\d+ min[^)]*\\)")
)

// next hands a session what the brief said about it and asks for the user's
// exact next steps, then opens it unless background is set. A workspace with
// no sandbox running gets one, with Claude started on the same message.
func next(w world, home, name string, background bool) error {
	// A session ws stopped for being idle takes it in its own
	// conversation, started again: not a new one beside it (idle.go).
	if st, err := loadState(w.statePath); err == nil {
		if _, was := asleep(w.statePath, st, w.root, parkKey(w.root, name)); was && exists(w.root, parkKey(w.root, name)) {
			if err := wakeUp(w, loadConfig(), parkKey(w.root, name)); err != nil {
				return err
			}
		}
	}
	msg := handoff(name, time.Now())
	h, err := findHolder(w.root, name)
	if err != nil {
		if !exists(w.root, name) || filepath.IsAbs(name) {
			return fmt.Errorf("no sandbox or workspace named %q (see `ws`)", name)
		}
		started, err := start(w.root, filepath.Join(w.root, name), "claude"+modelFlag(filepath.Join(w.root, name), nil)+" -- "+shellQuote(msg))
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "started %s with Claude on it\n", started)
		if h, err = findHolder(w.root, started); err != nil {
			return err
		}
	} else if err := send(w.root, w.sessionsDir, home, name, msg); err != nil {
		return err
	}
	if background {
		fmt.Fprintf(os.Stderr, "sent; `ws open %s` to read the answer\n", h.Name)
		return nil
	}
	return attach(h)
}

const systemBus = "/run/dbus/system_bus_socket"

// devBus starts a stand-in for the system bus that reaches systemd alone,
// so that the dev window can read units (systemctl status, show) and
// nothing else answers it: not logind, which would power the machine off
// for a local user without asking. Changing a unit is still refused by
// polkit, which has no agent in the sandbox.
func devBus() (sock string, stop func(), err error) {
	proxy, err := exec.LookPath("xdg-dbus-proxy")
	if err != nil {
		return "", nil, err
	}
	sock = filepath.Join(runDir(), "dev-bus.sock")
	_ = os.Remove(sock)
	cmd := exec.Command(proxy, "unix:path="+systemBus, sock, "--filter", "--talk=org.freedesktop.systemd1")
	if err := cmd.Start(); err != nil {
		return "", nil, err
	}
	stop = func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait(); _ = os.Remove(sock) }
	for range 40 {
		if _, err := os.Stat(sock); err == nil {
			return sock, stop, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	return "", nil, fmt.Errorf("xdg-dbus-proxy did not open %s", sock)
}
