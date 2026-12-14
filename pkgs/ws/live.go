package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// A sandbox sees the system as it was when the sandbox started: its
// /etc/profiles is that day's. After the machine is switched to a new
// build, the ws a session runs there would stay the old one until its
// sandbox is restarted, and would not know what the instructions it was
// just reloaded with ask of it. So the watcher keeps a link to the ws it
// runs itself (noteLive), every sandbox is shown the folder that holds it
// (liveEnv), and a ws run inside hands over to that one when it is
// another build.

const (
	liveEnv  = "WS_LIVE"      // in a sandbox: where the machine's current ws is
	livedEnv = "WS_LIVE_DONE" // set on the ws handed over to: it does not look again
)

// storeDir is the store path a file lies in: /nix/store/<name>; "" for a
// file outside the store.
func storeDir(path string) string {
	rest, ok := strings.CutPrefix(path, "/nix/store/")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	if name == "" {
		return ""
	}
	return "/nix/store/" + name
}

// storeName is a store path's name without its hash: ws-0.1.0.
func storeName(dir string) string {
	_, name, _ := strings.Cut(filepath.Base(dir), "-")
	return name
}

// liveTarget is the ws to hand over to: the one at live, when it is a
// build other than self; "" to carry on as this one. All are resolved to
// where they are in the store. Only the ws the sandbox itself has
// installed (onPath) hands over: one built and run by hand, to try it, is
// the one that was meant. And only to a program called ws of the same
// package: the path comes from the environment, which a session can set.
func liveTarget(live, self, onPath string) string {
	if live == "" || !filepath.IsAbs(live) {
		return ""
	}
	to, err := filepath.EvalSymlinks(live)
	if err != nil {
		return ""
	}
	me, err := filepath.EvalSymlinks(self)
	if err != nil {
		return ""
	}
	installed, err := filepath.EvalSymlinks(onPath)
	if err != nil {
		return ""
	}
	a, b := storeDir(to), storeDir(me)
	if a == "" || b == "" || a == b || storeDir(installed) != b {
		return ""
	}
	if filepath.Base(to) != "ws" || storeName(a) != storeName(b) {
		return ""
	}
	return to
}

// followLive hands a ws run inside a sandbox over to the machine's current
// one. It returns when there is nothing to hand over to.
func followLive() {
	if os.Getenv("CDGO_SANDBOX") == "" || os.Getenv(livedEnv) != "" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	onPath, err := exec.LookPath("ws")
	if err != nil {
		return
	}
	if to := liveTarget(os.Getenv(liveEnv), self, onPath); to != "" {
		// On failure this one carries on: an old ws is better than none.
		_ = syscall.Exec(to, os.Args, append(os.Environ(), livedEnv+"=1"))
	}
}

// liveDir is the folder, beside ws's state, that holds a link to the ws
// the machine runs now, and liveMount where every sandbox sees it. The
// folder is bound, not the link: what the link names can change while a
// sandbox runs.
func liveDir(root string) string { return filepath.Join(filepath.Dir(root), ".ws", "live") }

const liveMount = "/run/ws-live"

// noteLive records the ws that runs now as the machine's current one. The
// watcher does, when it starts: it is restarted with the system, and runs
// the build the machine was switched to, whatever the boot menu's default
// is. self is this program as os.Executable gives it.
func noteLive(root, self string) error {
	me, err := filepath.EvalSymlinks(self)
	if err != nil {
		return err
	}
	dir := storeDir(me)
	if dir == "" {
		return nil // not an installed build: nothing for sandboxes to follow
	}
	if err := os.MkdirAll(liveDir(root), 0o755); err != nil {
		return err
	}
	link, tmp := filepath.Join(liveDir(root), "ws"), filepath.Join(liveDir(root), ".ws.new")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join(dir, "bin", "ws"), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}
