package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
}

func tmux(args ...string) *exec.Cmd {
	conf := os.Getenv("WS_TMUX_CONF")
	if conf == "" {
		conf = "/dev/null"
	}
	cmd := exec.Command("tmux", append([]string{"-L", "ws", "-f", conf}, args...)...)
	// When ws runs from inside a Claude session, its markers would otherwise
	// reach every sandbox through the tmux server, and Claude Code started
	// there would take itself for a child session.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CLAUDE") && !strings.HasPrefix(kv, "AI_AGENT=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}

func holders(root string) []holder {
	out, err := tmux("list-panes", "-a", "-F", "#{session_name}|#{session_attached}|#{pane_pid}|#{session_path}").Output()
	if err != nil {
		return nil // no server: no holders
	}
	var hs []holder
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// Not tabs: without a UTF-8 locale tmux replaces them. The path is
		// last because it is the one field that may contain the separator.
		f := strings.SplitN(line, "|", 4)
		if len(f) != 4 {
			continue
		}
		h := holder{Name: f[0], Attached: f[1] != "0", Dir: f[3], Workspace: workspaceOf(root, f[3])}
		// The pane process is bwrap; its child is the first process inside
		// the sandbox's namespace.
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%s/task/%s/children", f[2], f[2])); err == nil {
			if kids := strings.Fields(string(b)); len(kids) > 0 {
				h.NS, _ = os.Readlink("/proc/" + kids[0] + "/ns/pid")
			}
		}
		hs = append(hs, h)
	}
	return hs
}

func findHolder(root, name string) (holder, error) {
	for _, h := range holders(root) {
		if h.Name == name {
			return h, nil
		}
	}
	return holder{}, fmt.Errorf("no running sandbox named %q (see `ws`)", name)
}

// start runs a new sandbox for the workspace at dir in a detached holder and
// returns its name. A non-empty command runs in the sandbox before the shell.
func start(root, dir, command string) (string, error) {
	sandbox, err := exec.LookPath("__cdgo_sandbox")
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, h := range holders(root) {
		taken[h.Name] = true
	}
	// tmux reserves "." and ":" in session names.
	base := strings.NewReplacer(".", "_", ":", "_").Replace(filepath.Base(dir))
	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	args := []string{"new-session", "-d", "-s", name, "-c", dir}
	if command != "" {
		args = append(args, "-e", "CDGO_SANDBOX_CMD="+command)
	}
	if out, err := tmux(append(args, sandbox, dir)...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("failed to start sandbox: %s", strings.TrimSpace(string(out)))
	}
	return name, nil
}

// attach shows a holder in this terminal until it is closed or detached.
//
// While attached, $XDG_RUNTIME_DIR/ws/<pid>.window holds
// "<window ID> <start of this process> <workspace>", so the watcher knows
// when the user is looking at it. One file per process, since two windows can
// show the same sandbox. The watcher drops files whose process is gone:
// closing the window kills this process before its defer can run.
func attach(h holder) error {
	if id, run := os.Getenv("WINDOWID"), os.Getenv("XDG_RUNTIME_DIR"); id != "" && run != "" {
		pid := os.Getpid()
		file := filepath.Join(run, "ws", strconv.Itoa(pid)+".window")
		rec := fmt.Sprintf("%s %s %s\n", id, procStart(pid), h.Workspace)
		if os.MkdirAll(filepath.Dir(file), 0o700) == nil && os.WriteFile(file, []byte(rec), 0o600) == nil {
			defer os.Remove(file)
		}
	}
	// The tmux server outlives upgrades of ws; this gives it the current config.
	if conf := os.Getenv("WS_TMUX_CONF"); conf != "" {
		_ = tmux("source-file", conf).Run()
	}
	cmd := tmux("attach-session", "-t", "="+h.Name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// open attaches to a sandbox for the workspace at dir: one that is running
// with no window if there is one, otherwise a new one.
func open(root, dir string) error {
	dir = filepath.Clean(dir)
	ws := workspaceOf(root, dir)
	for _, h := range holders(root) {
		same := h.Workspace == ws
		if ws == "" { // outside the workspaces: only the same directory
			same = filepath.Clean(h.Dir) == dir
		}
		if same && !h.Attached {
			return attach(h)
		}
	}
	name, err := start(root, dir, "")
	if err != nil {
		return err
	}
	h, err := findHolder(root, name)
	if err != nil {
		return err
	}
	return attach(h)
}

// peek prints what a holder's terminal shows. A screen too small to read (a
// window squeezed by the tiling layout, or left at that size when it closed)
// is enlarged to this terminal's size for a moment, which makes Claude Code
// redraw at that size. Clearing the window's size option afterwards gives it
// back the size of the window showing it.
func peek(name string) error {
	target := "=" + name + ":"
	out, err := tmux("display-message", "-p", "-t", target, "#{window_height}").Output()
	if err != nil {
		return fmt.Errorf("tmux display-message: %w", err)
	}
	if h, _ := strconv.Atoi(strings.TrimSpace(string(out))); h < 20 {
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
	c := tmux("capture-pane", "-p", "-t", target)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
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
		return err
	}
	var in []session
	for _, s := range liveSessions(sessionsDir) {
		if h.NS != "" && nsRE.FindString(s.PidDomain) == h.NS {
			in = append(in, s)
		}
	}
	switch {
	case len(in) == 0:
		return fmt.Errorf("%s has no Claude session running", name)
	case len(in) > 1:
		return fmt.Errorf("%s has %d Claude sessions; cannot tell which one the terminal shows", name, len(in))
	case in[0].Status == "busy":
		return fmt.Errorf("%s is working; send when it has finished, or type it in with `ws open %s`", name, name)
	case in[0].Status == "waiting":
		return fmt.Errorf("%s is showing a question or permission prompt; answer it with `ws open %s`", name, name)
	case in[0].Status != "idle" && in[0].Status != "shell": // shell: at its prompt, with a background shell running
		return fmt.Errorf("%s is %s, not at its prompt; see `ws peek %s`", name, in[0].Status, name)
	}

	target := "=" + name + ":"
	steps := [][]string{
		{"set-buffer", "-b", "ws-send", "--", text},
		{"paste-buffer", "-p", "-d", "-b", "ws-send", "-t", target},
		{"send-keys", "-t", target, "Enter"},
	}
	if vimMode(home) {
		// Escape then A leaves the prompt in insert mode at the end of the
		// line, whichever mode it was in.
		steps = append([][]string{{"send-keys", "-t", target, "Escape", "A"}}, steps...)
	}
	for _, step := range steps {
		if out, err := tmux(step...).CombinedOutput(); err != nil {
			return fmt.Errorf("tmux %s: %s", step[0], strings.TrimSpace(string(out)))
		}
		// Claude Code drops keys that arrive in the same read as a paste.
		time.Sleep(200 * time.Millisecond)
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
