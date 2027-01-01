package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// A holder is a tmux session that keeps one cdgo sandbox running whether or
// not a terminal window is attached to it.
type holder struct {
	Name      string
	Attached  bool
	Dir       string // the workspace directory
	Workspace string
	NS        string // the sandbox's PID namespace, as in /proc/<pid>/ns/pid
	PanePID   int    // the process tmux runs: bwrap, or claude itself for the control session
	// The fingerprint of the CLAUDE.md files and skills when it started
	// (reload.go); empty for one started before ws recorded it.
	Instructions string
}

// owns reports whether a session runs in this holder: in its sandbox's PID
// namespace, or, for a holder running on the host, as the pane's process.
func (h holder) owns(s session, ownNS string) bool {
	ns := nsRE.FindString(s.PidDomain)
	if ns == ownNS {
		return s.PID == h.PanePID
	}
	return h.NS != "" && ns == h.NS
}

func tmux(args ...string) *exec.Cmd {
	conf := os.Getenv("WS_TMUX_CONF")
	if conf == "" {
		conf = "/dev/null"
	}
	cmd := exec.Command("tmux", append([]string{"-L", "ws", "-f", conf}, args...)...)
	// Otherwise the markers of a Claude session ws runs in would reach every
	// sandbox through the tmux server.
	cmd.Env = cleanEnv()
	return cmd
}

// runDir is where ws keeps what need not survive a reboot.
func runDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "ws")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("ws-%d", os.Getuid()))
}

func holders(root string) []holder {
	out, err := tmux("list-panes", "-a", "-F", "#{session_name}|#{session_attached}|#{pane_pid}|#{@ws_instructions}|#{session_path}").Output()
	if err != nil {
		return nil // no server: no holders
	}
	var hs []holder
	ownNS, _ := os.Readlink("/proc/self/ns/pid")
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// Not tabs: without a UTF-8 locale tmux replaces them. The path is
		// last because it is the one field that may contain the separator.
		f := strings.SplitN(line, "|", 5)
		if len(f) != 5 {
			continue
		}
		// One holder per session, by its first pane: the dev window has a
		// second, a shell, which is not a holder of its own.
		if slices.ContainsFunc(hs, func(h holder) bool { return h.Name == f[0] }) {
			continue
		}
		h := holder{Name: f[0], Attached: f[1] != "0", Instructions: f[3], Dir: f[4], Workspace: workspaceOf(root, f[4])}
		h.PanePID, _ = strconv.Atoi(f[2])
		h.NS = sandboxNS(f[2], ownNS)
		hs = append(hs, h)
	}
	return hs
}

// findHolder returns the sandbox with this name, or the one running in the
// workspace of this name.
func findHolder(root, name string) (holder, error) {
	hs := holders(root)
	for _, h := range hs {
		if h.Name == name {
			return h, nil
		}
	}
	var in []holder
	for _, h := range hs {
		if h.Workspace != "" && h.Workspace == strings.TrimRight(name, "/") {
			in = append(in, h)
		}
	}
	switch len(in) {
	case 0:
		return holder{}, fmt.Errorf("no running sandbox named %q (see `ws`)", name)
	case 1:
		return in[0], nil
	}
	var names []string
	for _, h := range in {
		names = append(names, h.Name)
	}
	return holder{}, fmt.Errorf("%s has %d sandboxes from before ws kept one per workspace (%s); name one, and `ws kill` the other when it is done",
		name, len(in), strings.Join(names, ", "))
}

// trust answers the question Claude Code asks the first time it runs in a
// directory, which would otherwise hold a sandbox started with no window
// until someone opened it. The workspace is ws's own: the settings Claude
// loads from it are the ones ws wrote, and it runs in the sandbox.
//
// ponytail: it reads the screen for the question's wording. If Claude Code
// rewords it, new workspaces wait on the question again until this follows.
func trust(name, dir string) {
	home, _ := os.UserHomeDir()
	var cfg struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude.json")); err == nil && json.Unmarshal(b, &cfg) == nil {
		// Trust in a directory covers those inside it.
		for _, d := range []string{dir, resolve(dir)} {
			for ; d != "/" && d != "."; d = filepath.Dir(d) {
				if cfg.Projects[d].Trusted {
					return // it will not ask
				}
			}
		}
	}
	target := pane(name)
	began := time.Now()
	// Claude can take a while to start on a busy machine.
	for end := began.Add(90 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		screen, err := tmux("capture-pane", "-p", "-t", target).Output()
		if err != nil {
			return
		}
		// Its status file is written once it is past any first question.
		files, _ := filepath.Glob(filepath.Join(sessionsFolder(home, dir), "*.json"))
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && fi.ModTime().After(began.Add(-2*time.Second)) {
				return
			}
		}
		if !strings.Contains(string(screen), "Yes, I trust this folder") {
			continue
		}
		// The dialog ignores keys for a moment after it opens, and Enter on
		// "No, exit" would quit Claude: confirm only once the cursor is seen
		// on "Yes". The cursor wraps, so Down is pressed only while it is not.
		for range 20 {
			time.Sleep(400 * time.Millisecond)
			screen, _ = tmux("capture-pane", "-p", "-t", target).Output()
			switch {
			case !strings.Contains(string(screen), "Yes, I trust this folder"):
				return // answered
			case trustOnYes(string(screen)):
				_ = tmux("send-keys", "-t", target, "Enter").Run()
			default:
				_ = tmux("send-keys", "-t", target, "Down").Run()
			}
		}
		return
	}
}

// trustDir records in Claude Code's config that the user trusts a workspace
// directory, so Claude does not stop to ask. Inside a sandbox Claude cannot
// save that answer itself (its config file is a single bound file, which
// cannot be replaced from inside), so without this every new sandbox asks
// again. Only ws's own workspaces are marked: the settings Claude loads from
// one are those ws wrote, and it runs in the sandbox.
//
// ponytail: Claude Code rewrites this file too, and nothing locks it. The
// file is read and replaced within a moment, and only when the directory is
// not yet trusted (once per workspace), so a lost update is unlikely; if it
// happens, Claude loses one write of its own bookkeeping, or asks once more.
func trustDir(configPath, dir string) error {
	path := resolve(configPath)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	projects := map[string]map[string]json.RawMessage{}
	if raw, ok := doc["projects"]; ok {
		if err := json.Unmarshal(raw, &projects); err != nil {
			return fmt.Errorf("%s: projects: %w", path, err)
		}
	}
	changed := false
	for _, d := range []string{dir, resolve(dir)} { // Claude may know it by either
		if string(projects[d]["hasTrustDialogAccepted"]) == "true" {
			continue
		}
		if projects[d] == nil {
			projects[d] = map[string]json.RawMessage{}
		}
		projects[d]["hasTrustDialogAccepted"] = json.RawMessage("true")
		changed = true
	}
	if !changed {
		return nil
	}
	if doc["projects"], err = json.Marshal(projects); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	// Replaced in one step, from a file beside it.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claude.json.ws-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(out, '\n')); err == nil {
		err = tmp.Chmod(fi.Mode().Perm())
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// trustOnYes reports whether the trust question's cursor is on "Yes".
func trustOnYes(screen string) bool {
	for _, l := range strings.Split(screen, "\n") {
		if strings.Contains(l, "Yes, I trust this folder") {
			return strings.Contains(l, "❯")
		}
	}
	return false
}

// errStuck is send's error for a message that was typed in but left the
// session on a menu.
var errStuck = errors.New("stuck on a menu")

// holderIn returns the sandbox running for the workspace at dir, or for dir
// itself outside the workspaces. A workspace has at most one sandbox: every
// way of starting one looks here first.
func holderIn(root, dir string) (holder, bool) {
	dir = filepath.Clean(dir)
	ws := workspaceOf(root, dir)
	for _, h := range holders(root) {
		if (ws != "" && h.Workspace == ws) || (ws == "" && h.Workspace == "" && filepath.Clean(h.Dir) == dir) {
			return h, true
		}
	}
	return holder{}, false
}

// start runs the sandbox for the workspace at dir in a detached holder named
// after the workspace, and returns that name. It refuses when the workspace
// already has a sandbox, so callers look with holderIn first. A non-empty
// command runs in the sandbox before the shell.
func start(root, dir, command string) (string, error) {
	// The packaged ws, whose wrapper puts bwrap on the PATH.
	sandbox, err := exec.LookPath("ws")
	if err != nil {
		if sandbox, err = os.Executable(); err != nil {
			return "", err
		}
	}
	// Before tmux: what fails inside the pane is lost with it.
	if !loadConfig().Sandbox {
		return "", fmt.Errorf("cdgo sandbox is not enabled on this machine")
	}
	hs := holders(root)
	if h, ok := holderIn(root, dir); ok {
		return "", fmt.Errorf("%s already has a sandbox running: ws open %s", filepath.Base(dir), h.Name)
	}
	privateOverHTTPS(loadConfig(), dir)
	if home, err := os.UserHomeDir(); err == nil && workspaceOf(root, dir) != "" {
		if err := trustDir(filepath.Join(home, ".claude.json"), dir); err != nil {
			// Not fatal: trust() answers the question on screen instead.
			fmt.Fprintf(os.Stderr, "ws: could not mark %s as trusted for Claude Code: %s\n", dir, err)
		}
	}
	// tmux reserves "." and ":" in session names.
	name := strings.NewReplacer(".", "_", ":", "_").Replace(filepath.Base(dir))
	if hostHolder(name) { // `ws control` and `ws dev` find their sessions by name
		return "", fmt.Errorf("a workspace cannot be named %q", name)
	}
	for _, h := range hs {
		if h.Name == name {
			return "", fmt.Errorf("the sandbox name %s is taken by the sandbox of %s; stop that one first (ws kill %s)", name, h.Dir, name)
		}
	}
	// What the session is about to read, for the watcher to tell when it
	// has gone out of date.
	stamp := ""
	if home, err := os.UserHomeDir(); err == nil && workspaceOf(root, dir) != "" {
		refreshTemplate(loadConfig(), dir)
		stamp = instructions(loadConfig(), home)
	}
	args := []string{"new-session", "-d", "-s", name, "-c", dir}
	if command != "" {
		args = append(args, "-e", "CDGO_SANDBOX_CMD="+command)
	}
	if c := os.Getenv("WS_CONFIG"); c != "" { // the tmux server has its own environment
		args = append(args, "-e", "WS_CONFIG="+c)
	}
	if out, err := tmux(append(args, sandbox, "__sandbox", dir)...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("failed to start sandbox %s: %s", name, strings.TrimSpace(string(out)))
	}
	// Never report a sandbox that did not come up.
	time.Sleep(500 * time.Millisecond)
	if tmux("has-session", "-t", "="+name).Run() != nil {
		return "", fmt.Errorf("the sandbox for %s stopped as soon as it started; run `ws __sandbox %s` to see why", name, dir)
	}
	// The target is a pane's, so the session needs its trailing colon.
	if out, err := tmux("set-option", "-t", "="+name+":", "@ws_instructions", stamp).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "ws: could not record the instructions %s started with: %s\n", name, strings.TrimSpace(string(out)))
	}
	if command != "" {
		trust(name, dir)
	}
	return name, nil
}

// attach shows a holder in this terminal until it is closed or detached.
//
// While attached, $XDG_RUNTIME_DIR/ws/<pid>.window holds
// "<window ID> <start of this process> <workspace or directory>", so the watcher knows
// when the user is looking at it. One file per process, since two windows can
// show the same sandbox. The watcher drops files whose process is gone:
// closing the window kills this process before its defer can run.
func attach(h holder) error {
	noteOpened(h)
	if id := os.Getenv("WINDOWID"); id != "" {
		pid := os.Getpid()
		file := filepath.Join(runDir(), strconv.Itoa(pid)+".window")
		where := h.Workspace
		if where == "" { // outside the workspaces, such as the control session
			where = filepath.Clean(h.Dir)
		}
		rec := fmt.Sprintf("%s %s %s\n", id, procStart(pid), where)
		if os.MkdirAll(filepath.Dir(file), 0o700) == nil && os.WriteFile(file, []byte(rec), 0o600) == nil {
			defer os.Remove(file)
		}
	}
	// The tmux server outlives upgrades of ws; this gives it the current config.
	if conf := os.Getenv("WS_TMUX_CONF"); conf != "" {
		_ = tmux("source-file", conf).Run()
	}
	// The control session must never be taken for a workspace's: its own
	// bar, in its own colour, set on the session so the others keep theirs.
	if h.Name == controlName {
		for opt, v := range map[string]string{
			"status-style":       "bg=colour208,fg=colour232",
			"status-left":        " #[bold]CONTROL#[nobold]  sees every session, changes nothing until you approve",
			"status-left-length": "90",
			"status-right":       "F7 copy  F8 paste | ws control | Ctrl+\\ leaves it running ",
			"set-titles-string":  "ws: CONTROL",
		} {
			_ = tmux("set-option", "-t", "="+controlName+":", opt, v).Run()
		}
	}
	// And the dev window: it changes the machine itself, not a workspace.
	if h.Name == devName {
		for opt, v := range map[string]string{
			"status-style": "bg=colour67,fg=colour232",
			// The line between the panes, in the bar's blue where it
			// borders the pane in use, not tmux's green.
			"pane-active-border-style": "fg=colour67",
			"status-left":              " #[bold]DEV#[nobold]  ws and this machine's configuration: Claude in its sandbox, your shell beside it",
			"status-left-length":       "90",
			"status-right":             "F9 other pane  F7 copy  F8 paste | ws dev | Ctrl+\\ leaves it running ",
			"set-titles-string":        "ws: DEV",
		} {
			_ = tmux("set-option", "-t", "="+devName+":", opt, v).Run()
		}
	}
	cmd := tmux("attach-session", "-t", "="+h.Name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// open shows the sandbox for the workspace at dir, starting it when the
// workspace has none, with command run in it first. A sandbox another window
// already shows is shown here too, never duplicated.
func open(root, dir, command string) error {
	h, ok := holderIn(root, dir)
	if !ok {
		name, err := start(root, dir, command)
		if err != nil {
			return err
		}
		if h, err = findHolder(root, name); err != nil {
			return err
		}
	}
	return attach(h)
}

// sessionsIn returns the live Claude sessions running in a holder.
func sessionsIn(h holder, sessionsDir string) []session {
	var in []session
	ownNS, _ := os.Readlink("/proc/self/ns/pid")
	for _, s := range liveSessions(sessionsDir) {
		if h.owns(s, ownNS) {
			in = append(in, s)
		}
	}
	return in
}

// atShell reports whether a holder's terminal is at its shell prompt, with
// nothing running in the foreground: the terminal's foreground process group
// (field 8 of the pane process's stat) is led by a shell.
func atShell(h holder) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", h.PanePID))
	if err != nil {
		return false
	}
	// The fields after the command name, which may itself contain spaces.
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 6 {
		return false
	}
	// The sandbox's shell is `zsh -l`. The `zsh -lic <command>` that `ws
	// start` runs first is a command starting up, not a prompt.
	cmdline, _ := os.ReadFile("/proc/" + f[5] + "/cmdline")
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	return len(args) == 2 && filepath.Base(args[0]) == "zsh" && args[1] == "-l"
}

// run has the sandbox already running for a workspace take a command meant
// for a new one, since a workspace never gets a second sandbox: the prompt
// goes to its Claude session when there is one, and otherwise the command is
// typed at its shell prompt.
//
// options says claude options were given: they cannot apply to a Claude that
// is already running, so that is refused rather than silently dropped.
func run(root, sessionsDir, home string, h holder, command, prompt string, options bool) error {
	_, starting := claudeSandboxes()[h.NS]
	if len(sessionsIn(h, sessionsDir)) > 0 || starting {
		switch {
		case options:
			return fmt.Errorf("%s already has Claude running, so its model and permission options cannot be changed from here; send the prompt alone with `ws send %s '...'`, or restart Claude in `ws open %s`", h.Name, h.Name, h.Name)
		case prompt == "":
			return fmt.Errorf("%s is already running with Claude in it: ws open %s", h.Name, h.Name)
		}
		// Fails clearly when that Claude is starting, busy or untracked.
		return send(root, sessionsDir, home, h.Name, prompt)
	}
	if !atShell(h) {
		return fmt.Errorf("%s is already running and busy with something other than Claude: ws open %s", h.Name, h.Name)
	}
	target := pane(h.Name)
	for _, step := range [][]string{{"send-keys", "-l", "-t", target, command}, {"send-keys", "-t", target, "Enter"}} {
		if out, err := tmux(step...).CombinedOutput(); err != nil {
			return fmt.Errorf("tmux %s: %s", step[0], strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// claudeSandboxes finds the PID namespaces with a Claude Code process in
// them, and how long the oldest one there has run.
func claudeSandboxes() map[string]time.Duration {
	out := map[string]time.Duration{}
	var up float64
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		up, _ = strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	}
	links, _ := filepath.Glob("/proc/[0-9]*/ns/pid")
	for _, l := range links {
		proc := filepath.Dir(filepath.Dir(l))
		// The packaged binary runs as ".claude-wrapped".
		if comm, _ := os.ReadFile(filepath.Join(proc, "comm")); !strings.Contains(string(comm), "claude") {
			continue
		}
		ns, err := os.Readlink(l)
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(filepath.Base(proc))
		ticks, _ := strconv.ParseFloat(procStart(pid), 64)
		// Clock ticks since boot; USER_HZ is 100 on Linux.
		if age := time.Duration((up - ticks/100) * float64(time.Second)); age > out[ns] {
			out[ns] = max(age, time.Nanosecond)
		}
	}
	return out
}

// How long a Claude may run before its missing status file means ws cannot
// track it, rather than that it is still starting.
const untrackedAfter = 2 * time.Minute

// peek prints what a holder's terminal shows. A screen too small to read (a
// window squeezed by the tiling layout, or left at that size when it closed)
// is enlarged to this terminal's size for a moment, which makes Claude Code
// redraw at that size. Clearing the window's size option afterwards gives it
// back the size of the window showing it.
func peek(name string, back int) error {
	target := "=" + name + ":"
	out, err := tmux("display-message", "-p", "-t", target, "#{window_height}").Output()
	if err != nil {
		return fmt.Errorf("tmux display-message: %w", err)
	}
	// Not with what scrolled off: resizing has the session draw again,
	// and the capture would catch that half done, time after time.
	if h, _ := strconv.Atoi(strings.TrimSpace(string(out))); h < 20 && back <= 0 {
		cols, rows := termSize()
		if cols < 40 || rows < 20 {
			cols, rows = 120, 41
		}
		// One line less, so the shell prompt after it does not scroll the top away.
		if tmux("resize-window", "-t", target, "-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows-1)).Run() == nil {
			defer tmux("set-option", "-w", "-t", target, "-u", "window-size").Run()
			// ponytail: a fixed wait for the redraw. Lengthen it if peeks come
			// back half drawn.
			time.Sleep(500 * time.Millisecond)
		}
	}
	args := []string{"capture-pane", "-p", "-t", pane(name)}
	if back > 0 {
		// With that many lines of what scrolled off above it.
		args = append(args, "-S", strconv.Itoa(-min(back, peekBackMax)))
	}
	c := tmux(args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

// pane is the tmux target of a holder's Claude: its first pane. A workspace's
// sandbox has only that one; the dev window has a shell beside it, which
// must never be typed into or read in Claude's place.
func pane(name string) string {
	return "=" + name + ":.0"
}

// shown is the sessions a terminal can show: not the background jobs, which
// run beside the one in the terminal without one of their own.
func shown(in []session) []session {
	return slices.DeleteFunc(slices.Clone(in), func(s session) bool { return s.Kind == "bg" })
}

// send types text into the Claude Code session running in a holder and
// submits it, as if the user had typed it there.
//
// ponytail: this is blind typing. It refuses unless the one session there is
// idle at its prompt, but cannot see a half-typed draft or an open menu. If
// that bites, read the screen with capture-pane first.
func send(root, sessionsDir, home, name, text string) error {
	h, err := findHolder(root, name)
	if err != nil {
		// A session ws stopped for being idle is started for it (idle.go).
		w := world{root: root, sessionsDir: sessionsDir, projectsDir: filepath.Join(home, ".claude", "projects"), statePath: statePathOf(root)}
		ws := parkKey(root, name)
		st, serr := loadState(w.statePath)
		if _, was := asleep(w.statePath, st, root, ws); serr != nil || !was || !exists(root, ws) {
			return err
		}
		if werr := wakeUp(w, loadConfig(), ws); werr != nil {
			return fmt.Errorf("%s was stopped for being idle, and could not be started: %w", ws, werr)
		}
		if h, err = findHolder(root, ws); err != nil {
			return err
		}
	}
	name = h.Name // the name given may have been the workspace's
	in := shown(sessionsIn(h, sessionsDir))
	switch {
	case len(in) == 0:
		if _, ok := claudeSandboxes()[h.NS]; ok {
			return fmt.Errorf("%s has Claude running but ws cannot see its state: it is still starting, or it shares a status file with another sandbox from before each had its own; type it in with `ws open %s`", name, name)
		}
		return fmt.Errorf("%s has no Claude session running", name)
	case len(in) > 1:
		return fmt.Errorf("%s has %d Claude sessions; cannot tell which one the terminal shows", name, len(in))
	case in[0].Status == "waiting":
		return fmt.Errorf("%s is showing a question or permission prompt; answer it with `ws open %s`", name, name)
	// busy: Claude Code takes what is typed while it works and reads it at
	// its next pause. shell: at its prompt, with a background shell running.
	case in[0].Status != "idle" && in[0].Status != "shell" && in[0].Status != "busy":
		return fmt.Errorf("%s is %s, not at its prompt; see `ws peek %s`", name, in[0].Status, name)
	}

	target := pane(name)
	// Named per send: two at once, from two processes or from one (the
	// watcher wakes and asks beside its loop), must not paste each
	// other's text.
	buf := fmt.Sprintf("ws-send-%d-%d", os.Getpid(), sendN.Add(1))
	steps := [][]string{
		{"set-buffer", "-b", buf, "--", text},
		{"paste-buffer", "-p", "-d", "-b", buf, "-t", target},
		{"send-keys", "-t", target, "Enter"},
	}
	busy := in[0].Status == "busy"
	if vimMode(home) && !busy {
		// Escape then A leaves the prompt in insert mode at the end of the
		// line, whichever mode it was in. Not while it works: there Escape
		// would interrupt the turn, and its prompt is in insert mode.
		steps = append([][]string{{"send-keys", "-t", target, "Escape", "A"}}, steps...)
	}
	for _, step := range steps {
		if out, err := tmux(step...).CombinedOutput(); err != nil {
			return fmt.Errorf("tmux %s: %s", step[0], strings.TrimSpace(string(out)))
		}
		// Claude Code drops keys that arrive in the same read as a paste.
		time.Sleep(200 * time.Millisecond)
	}
	// A slash command such as /model opens a menu instead of starting a
	// turn, and the session then waits on it with nobody watching.
	time.Sleep(1500 * time.Millisecond)
	for _, s := range sessionsIn(h, sessionsDir) {
		if s.Status == "waiting" {
			return fmt.Errorf("sent, but %s is now showing a menu or question and is stuck until it is answered: ws open %s%.0w", name, name, errStuck)
		}
	}
	// What a task is told while it is planned goes to its builder too,
	// which starts on a conversation of its own (plan.go).
	if ws := parkKey(root, name); plainWorkspace(ws) {
		w := world{root: root, statePath: statePathOf(root)}
		_ = planNote(w, ws, func(r planRec, ok bool) (planRec, bool) {
			if !ok || r.Phase != phasePlan || strings.HasPrefix(text, "[ws] ") {
				return r, ok
			}
			if r.Said = append(r.Said, short(text, planSaidMost)); len(r.Said) > planSaidKept {
				r.Said = r.Said[len(r.Said)-planSaidKept:]
			}
			return r, true
		})
	}
	if busy {
		fmt.Fprintf(os.Stderr, "%s is working: the message is queued, and it reads it at its next pause\n", name)
	}
	return nil
}

func vimMode(home string) bool {
	var cfg struct {
		EditorMode string `json:"editorMode"`
	}
	b, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	_ = json.Unmarshal(b, &cfg)
	return cfg.EditorMode == "vim"
}

// prep checks a pull request out in its workspace with cdpr, then starts a
// held sandbox there running the skill that drafts what the user owes it. It
// returns the sandbox's name and what it did: "started" it on the skill,
// "resumed" its earlier conversation (which waits at its prompt), or found
// one "running" there already.
// ownPR reports whether the user wrote a pull request: from the fetched
// list of their own, else by asking GitHub, since that list is empty until
// the first fetch and holds only the recent ones.
func ownPR(pr string) (bool, error) {
	if c, ok := loadGitHub(); ok && slices.ContainsFunc(c.Mine, func(p myPR) bool { return strings.EqualFold(p.PR, pr) }) {
		return true, nil
	}
	m := prRE.FindStringSubmatch(pr)
	url := fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
	out, err := exec.Command("gh", "pr", "view", url, "--json", "author", "--jq", ".author.login").Output()
	if err != nil {
		return false, fmt.Errorf("gh pr view %s: %w", url, err)
	}
	me, _ := exec.Command("gh", "api", "user", "--jq", ".login").Output()
	return strings.EqualFold(strings.TrimSpace(string(out)), strings.TrimSpace(string(me))), nil
}

func prep(root, pr string, claudeArgs []string) (name, did string, err error) {
	m := prRE.FindStringSubmatch(pr)
	url := fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
	// cdpr checks the pull request out again, under whoever works there.
	if h, ok := holderIn(root, filepath.Join(root, m[2]+"-pr-"+m[3])); ok {
		fmt.Fprintf(os.Stderr, "%s already has a sandbox running: %s\n", pr, h.Name)
		return h.Name, "running", nil
	}

	skill := ""
	if c, ok := loadGitHub(); ok {
		for _, it := range c.Items {
			if it.PR == pr {
				skill = map[string]string{"review": "actionable-pr-review", "re-review": "actionable-pr-review",
					"reply": "review-pr", "ci-fail": "check-pr"}[it.State]
			}
		}
	}
	if skill == "" { // not in the inbox: the user's own pull request or not
		own, err := ownPR(pr)
		if err != nil {
			return "", "", err
		}
		skill = "actionable-pr-review"
		if own {
			skill = "review-pr"
		}
	}

	f, err := os.CreateTemp("", "ws-prep-")
	if err != nil {
		return "", "", err
	}
	f.Close()
	defer os.Remove(f.Name())
	cdpr := exec.Command("__cdpr", "--cwd-file", f.Name(), url)
	cdpr.Stdout, cdpr.Stderr = os.Stderr, os.Stderr
	if err := cdpr.Run(); err != nil {
		return "", "", fmt.Errorf("cdpr: %w", err)
	}
	b, err := os.ReadFile(f.Name())
	if err != nil || len(b) == 0 {
		return "", "", fmt.Errorf("cdpr did not say where it checked out %s", pr)
	}
	ws := workspaceOf(root, strings.TrimSpace(string(b)))
	if ws == "" {
		return "", "", fmt.Errorf("cdpr checked out %s outside the workspaces", pr)
	}
	if h, ok := holderIn(root, filepath.Join(root, ws)); ok {
		fmt.Fprintf(os.Stderr, "%s already has a sandbox running: %s\n", pr, h.Name)
		return h.Name, "running", nil
	}

	// Work already done on it is carried on, not started over.
	home, _ := os.UserHomeDir()
	if cmd := resumeCommand(filepath.Join(home, ".claude", "projects"), filepath.Join(root, ws), ""); cmd != "" && len(claudeArgs) == 0 {
		name, err := start(root, filepath.Join(root, ws), cmd)
		if err != nil {
			return "", "", err
		}
		fmt.Fprintf(os.Stderr, "started %s on %s, resuming its earlier conversation\n", name, pr)
		return name, "resumed", nil
	}

	noteModel(filepath.Join(root, ws), claudeArgs)
	words := []string{sandboxClaude + modelFlag(filepath.Join(root, ws), claudeArgs)}
	for _, a := range claudeArgs {
		words = append(words, shellQuote(a))
	}
	words = append(words, "--", shellQuote("/"+skill+" "+url))
	name, err = start(root, filepath.Join(root, ws), strings.Join(words, " "))
	if err != nil {
		return "", "", err
	}
	fmt.Fprintf(os.Stderr, "started %s on %s with /%s\n", name, pr, skill)
	return name, "started", nil
}

// sendN numbers the sends of this process, for the name of each one's
// tmux buffer.
var sendN atomic.Int64

// peekBackMax bounds how far back ws peek --back reads; phoneBack is how
// far the phone's page of a session does, for scrolling up in it.
const (
	peekBackMax = 5000
	phoneBack   = 600
)

// sandboxNS is the PID namespace of the sandbox a pane runs: that of the
// first process below the pane's that is in another namespace than ws's
// own; ownNS when there is none. The pane process is bwrap, and its child
// is the first process inside. The control session's bwrap is one further
// down, under the process that keeps its door (door.go), and the dev
// window's two: its pane runs that process from a shell. Every child is
// looked at, level by level: the process that keeps a door has others
// beside bwrap (the dev window's filtered bus), and which comes first is
// not fixed.
func sandboxNS(pid, ownNS string) string {
	level := []string{pid}
	for depth := 0; depth < 4 && len(level) > 0; depth++ {
		var next []string
		for _, pid := range level {
			// Of every thread: a child is listed under the thread that
			// started it, and for a Go program (ws keeping a door) that
			// need not be the first.
			tasks, _ := filepath.Glob("/proc/" + pid + "/task/*/children")
			for _, t := range tasks {
				b, _ := os.ReadFile(t)
				next = append(next, strings.Fields(string(b))...)
			}
		}
		for _, kid := range next {
			if ns, err := os.Readlink("/proc/" + kid + "/ns/pid"); err == nil && ns != ownNS {
				return ns
			}
		}
		level = next
	}
	return ownNS
}
