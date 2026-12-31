package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The control Claude runs in a sandbox like every other session: it sees
// the workspaces read-only and its own directory, and none of the user's
// keys, tokens or logins for other services. But its job is to run ws,
// which needs all of the host: the tmux server, GitHub, every session's
// state. So ws stays outside, and the sandbox gets one door to it: a socket
// in the control directory. Inside, `ws <args>` hands its arguments to the
// door; outside, the door runs the real ws when the command is on its list,
// and sends back what it printed.
//
// The list is the limit that counts. The permission rules the control Claude
// runs with ask the user before a command that changes something; the door
// holds whatever those rules, or the Claude inside, are talked into.

func doorPath(home string) string {
	return filepath.Join(controlDir(home), "door.sock")
}

// doorCommands are the ws commands the control session may run, by their
// first word. "" is ws alone, which prints the list.
var doorCommands = []string{
	"", "--json", "-1", "-w", "-a", "-s", "-p", "--refresh",
	"log", "peek", "view", "diff", "project", "help", "progress", "found", "intake", "link", "ref", "notion", "source", "gc",
	"send", "start", "prep", "review", "done", "undone", "snooze", "wait", "priority", "kill", "next", "idle",
	"reload", "watch-prs", "resume", "stop", "account", "backup", "remind", "restate",
}

// doorAllows reports whether the door runs a command, and why not.
func doorAllows(args []string) (bool, string) {
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	if !slices.Contains(doorCommands, first) {
		return false, fmt.Sprintf("ws %s is not available to the control session", first)
	}
	if strings.HasPrefix(first, "-") && !listOnly(args, []string{"--json", "-1", "-w", "-a", "-p", "-s", "--refresh"}) {
		return false, "after the list's options comes nothing else: a command goes first (ws project --json)"
	}
	// A design is agreed to, and its second reader started, on the host.
	// A project's limits are set from here only as the command itself
	// (ws project limit <project> ...), which the user is asked to allow.
	if first == "project" && slices.ContainsFunc(args[1:], func(a string) bool { return a == "agree" || a == "reader" }) {
		return false, "ws project agree and reader are the user's, in their own shell"
	}
	if first == "project" && len(args) > 2 && slices.Contains(args[2:], "limit") {
		return false, "ws project limit <project> ...: the command goes first"
	}
	if first == "found" && !listOnly(args[1:], []string{"--json"}) {
		return false, foundOnlyLists
	}
	// Handing an item to itself is the user's key, in the list. Right
	// after intake comes add, done, or --json and nothing more: an option
	// before the command could hide which command it is.
	if first == "intake" && len(args) > 1 && !slices.Contains([]string{"add", "done"}, args[1]) && !(args[1] == "--json" && len(args) == 2) {
		return false, "ws intake " + args[1] + " is not available to the control session (ws intake, ws intake --json, ws intake add '...' --from ..., ws intake done <n>)"
	}
	// A link is made to an item of the intake list, by its number, or to
	// an issue or project of the tracker by its address: ws link itself
	// refuses an address outside the user's own workspace there. No
	// options, which could change what the command does.
	if first == "link" {
		for i, a := range args[1:] {
			_, err := intakeNumber(a)
			_, address := linearRef(a)
			if strings.HasPrefix(a, "-") && a != "--json" || i > 0 && err != nil && !address {
				return false, "the control session links a workspace to an item of the intake list by its number, or to an issue or project in Linear by its address: ws link <workspace> <n or https://linear.app/...>"
			}
		}
	}
	// What it reads of the tracker is what the user linked or ws brought
	// in: a link of its own choosing is not read for it.
	if first == "ref" {
		if len(args) != 2 || strings.HasPrefix(args[1], "-") || strings.Contains(args[1], "/") {
			return false, "the control session reads a workspace's links or an intake item: ws ref <workspace>, ws ref <n>"
		}
	}
	// What may be removed is listed for it; removing is the user's alone.
	// Which sessions are stopped is ws's to decide, not the control session's.
	if first == "idle" && len(args) > 1 {
		return false, "ws idle only lists here: stopping sessions is ws's own, or the user's"
	}
	if first == "gc" && !listOnly(args[1:], []string{"--json"}) {
		return false, "ws gc only lists here (ws gc, ws gc --json): removing a workspace is the user's, in their own shell"
	}
	if first == "source" && !listOnly(args[1:], []string{"--json"}) {
		return false, "ws source only lists: ws source, ws source --json"
	}
	// Logging in to another account is the user's, at a terminal.
	if first == "account" && len(args) > 1 && !slices.Contains([]string{"--json", "use", "save"}, args[1]) {
		return false, fmt.Sprintf("ws account %s is not available to the control session", args[1])
	}
	// The dev window changes the machine itself, without permission
	// prompts: the control session may look at it, never type into it,
	// start it or stop it. Whatever stands before the name ("--", a flag).
	if slices.Contains([]string{"send", "next", "kill", "start", "resume", "reload", "done", "snooze", "restate"}, first) && slices.Contains(args[1:], devName) {
		return false, "the dev window is not the control session's to " + first
	}
	return true, ""
}

// devDoorAllows is the door of the dev window, which works on ws and so
// needs to see what ws shows: only commands that read. It changes the
// machine without permission prompts, so nothing that types into, starts
// or stops a session, or changes what ws remembers.
func devDoorAllows(args []string) (bool, string) {
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	if !slices.Contains([]string{"", "--json", "-1", "-w", "-a", "-s", "-p", "log", "peek", "view", "diff", "project", "progress", "found", "intake", "source", "gc", "inbox", "help"}, first) {
		return false, fmt.Sprintf("ws %s is not available to the dev window; run it in the shell beside it", first)
	}
	if strings.HasPrefix(first, "-") && !listOnly(args, []string{"--json", "-1", "-w", "-a", "-p", "-s"}) {
		return false, "after the list's options comes nothing else in the dev window: a command goes first (ws project --json)"
	}
	if first == "inbox" && !listOnly(args[1:], []string{"--audit", "--json"}) {
		return false, "ws inbox takes only --audit and --json"
	}
	// A design is agreed to, and its second reader started, on the host.
	if first == "project" && slices.ContainsFunc(args[1:], func(a string) bool { return a == "agree" || a == "reader" || a == "limit" }) {
		return false, "ws project agree, reader and limit are the user's, in their own shell"
	}
	if first == "found" && !listOnly(args[1:], []string{"--json"}) {
		return false, foundOnlyLists
	}
	// What may be removed is listed for it; removing is the user's alone.
	// Which sessions are stopped is ws's to decide, not the control session's.
	if first == "idle" && len(args) > 1 {
		return false, "ws idle only lists here: stopping sessions is ws's own, or the user's"
	}
	if first == "gc" && !listOnly(args[1:], []string{"--json"}) {
		return false, "ws gc only lists here (ws gc, ws gc --json): removing a workspace is the user's, in their own shell"
	}
	if first == "source" && !listOnly(args[1:], []string{"--json"}) {
		return false, "ws source only lists: ws source, ws source --json"
	}
	if first == "intake" && !listOnly(args[1:], []string{"--json"}) {
		return false, "in the dev window ws intake only lists: run the rest in the shell beside it"
	}
	if first == "project" && (slices.ContainsFunc(args[1:], func(a string) bool { return slices.Contains([]string{"new", "add", "drop", "manage", "design"}, a) })) {
		return false, "ws project " + args[1] + " is not available to the dev window; run it in the shell beside it"
	}
	return true, ""
}

// serveDoor answers a sandbox until the listener closes: one command per
// connection, run as self on the host when allows says so.
func serveDoor(l net.Listener, self string, allows func([]string) (bool, string), env []string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			line, err := bufio.NewReaderSize(conn, 1<<20).ReadBytes('\n')
			if err != nil {
				return
			}
			var args []string
			if json.Unmarshal(line, &args) != nil {
				return
			}
			code := 0
			var errs bytes.Buffer
			if ok, why := allows(args); !ok {
				fmt.Fprintln(&errs, "ws: "+why)
				code = 2
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
				cmd := exec.CommandContext(ctx, self, args...)
				cmd.Stdout, cmd.Stderr = conn, &errs
				cmd.Env = append(append(os.Environ(), env...), viaDoorEnv+"=1")
				if err := cmd.Run(); err != nil {
					code = 1
					if ee, ok := err.(*exec.ExitError); ok {
						code = ee.ExitCode()
					} else {
						fmt.Fprintln(&errs, "ws: "+err.Error())
					}
				}
				cancel()
			}
			// After everything printed: how it ended, then what it said
			// on stderr, kept apart so that output piped on stays clean.
			fmt.Fprintf(conn, "%s%d\n", doorEnd, code)
			_, _ = conn.Write(errs.Bytes())
		}()
	}
}

// doorEnd comes after a command's output: then its exit code, a newline,
// and what it wrote to stderr.
const doorEnd = "\x00ws-door-end "

// throughDoor runs a ws command on the host from inside the control
// sandbox, prints what it printed, and returns how it ended.
func throughDoor(sock string, args []string, out, errOut io.Writer) int {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		fmt.Fprintf(errOut, "ws: this session's door to ws is closed (%s). Restart its window: ws kill, then ws control or ws dev\n", err)
		return 1
	}
	defer conn.Close()
	if args == nil {
		args = []string{}
	}
	b, _ := json.Marshal(args)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		fmt.Fprintln(errOut, "ws: "+err.Error())
		return 1
	}
	got, _ := io.ReadAll(conn)
	code := 1
	if i := bytes.LastIndex(got, []byte(doorEnd)); i >= 0 {
		end, said, _ := bytes.Cut(got[i+len(doorEnd):], []byte("\n"))
		code, _ = strconv.Atoi(string(end))
		_, _ = errOut.Write(said)
		got = got[:i]
	}
	_, _ = out.Write(got)
	return code
}

// secretEnv reports whether an environment variable may hold a credential,
// by its name. None of those go into the control sandbox.
func secretEnv(kv string) bool {
	name, _, _ := strings.Cut(kv, "=")
	name = strings.ToUpper(name)
	for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "API_KEY", "APIKEY", "PRIVATE_KEY", "SSH_AUTH_SOCK", "GPG_AGENT_INFO"} {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

// controlSandboxArgs are the bwrap arguments for the control Claude: a
// sandbox as a workspace gets (sandboxArgs), in the control directory, with
// the workspaces added read-only and Claude itself as what runs.
func controlSandboxArgs(cfg config, home, username string, uid int, root string, claudeArgs []string) []string {
	dir := controlDir(home)
	cfg.ContainersStorageConf = "" // no containers in there
	args := sandboxArgs(cfg, home, username, uid, dir, false)
	// Up to where sandboxArgs sets the directory and what runs: the mounts.
	args = args[:slices.Index(args, "--chdir")]
	args = append(args,
		"--ro-bind", root, root,
		"--chdir", dir,
		"--setenv", "HOME", home,
		"--setenv", "USER", username,
		"--setenv", "CDGO_SANDBOX", "1",
		"--setenv", "WS_DOOR", doorPath(home),
		"--setenv", "CLAUDE_CODE_DISABLE_BG_SHELL_PRESSURE_REAP", "1",
		// The user switches accounts with ws: a conversation carries on under the new one, unasked.
		"--setenv", "CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG", "1",
		// A login shell first, for the PATH every session has.
		"--", "/run/current-system/sw/bin/zsh", "-lc", `exec claude "$@"`, "claude",
	)
	return append(args, claudeArgs...)
}

// controlBox is what the control holder runs: it opens the door, then runs
// the control Claude in its sandbox until that ends.
func controlBox(w world, cfg config, home string) error {
	if !cfg.Sandbox {
		return fmt.Errorf("cdgo sandbox is not enabled on this machine")
	}
	dir := controlDir(home)
	if ok, err := lockFile(filepath.Join(dir, ".sandbox.lock")); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("the control session is already running: ws control")
	}
	claudeArgs, err := controlArgs(home)
	if err != nil {
		return err
	}
	for _, d := range []string{sessionsFolder(home, dir), filepath.Join(home, ".claude", "sessions")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	self, err := exec.LookPath("ws")
	if err != nil {
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	sock := doorPath(home)
	_ = os.Remove(sock) // left by a control session that was killed
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	defer os.Remove(sock)
	defer l.Close()
	if err := os.Chmod(sock, 0o600); err != nil {
		return err
	}
	go serveDoor(l, self, controlDoorAllows(w), nil)

	username := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	cmd := exec.Command("bwrap", controlSandboxArgs(cfg, home, username, os.Getuid(), w.root, claudeArgs)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	for _, kv := range os.Environ() {
		if !secretEnv(kv) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd.Run()
}

// foundOnlyLists is said when a door is asked to file a finding: that is
// written by a session in its own workspace, and a door only lists.
const foundOnlyLists = "through this door ws found only lists what was filed: ws found, or ws found --json"
