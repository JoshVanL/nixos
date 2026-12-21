package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// The redesign lands in stages, each behind a key that is off by default.
// The keys are in /etc/ws/config.json, which NixOS generates: changing one
// there takes a rebuild. So that a stage can be switched on, looked at and
// switched off again at once, `ws try` keeps trials in a small file in
// ws's state directory, which every ws process lays over the config, for
// these keys and no others. A key the user keeps goes into NixOS.

// tryKey is one of the redesign's keys.
type tryKey struct {
	name   string
	stage  int
	values []string // what it takes; the first is "off": what ws does today
	needs  string   // another key that must be on for this one to do anything
	built  bool     // this build reads it
	what   string
	get    func(c *config) string
	set    func(c *config, v string)
}

func onOff(p func(c *config) *bool) (func(c *config) string, func(c *config, v string)) {
	return func(c *config) string {
			if *p(c) {
				return "on"
			}
			return "off"
		}, func(c *config, v string) {
			*p(c) = v == "on"
		}
}

func oneOf(p func(c *config) *string, first string) (func(c *config) string, func(c *config, v string)) {
	return func(c *config) string {
			if *p(c) == "" {
				return first
			}
			return *p(c)
		}, func(c *config, v string) {
			*p(c) = v
		}
}

var tryKeys = func() []tryKey {
	sw := []string{"off", "on"}
	key := func(name string, stage int, built bool, needs, what string, p func(c *config) *bool) tryKey {
		get, set := onOff(p)
		return tryKey{name: name, stage: stage, values: sw, needs: needs, built: built, what: what, get: get, set: set}
	}
	theme := tryKey{name: "phone.theme", stage: 7, built: true, values: []string{"dark", "beige", "black"}, what: "the look of the phone's pages"}
	theme.get, theme.set = oneOf(func(c *config) *string { return &c.Phone.Theme }, "dark")
	size := tryKey{name: "phone.textSize", stage: 7, built: true, values: []string{"regular", "large"}, what: "the size of the phone's text"}
	size.get, size.set = oneOf(func(c *config) *string { return &c.Phone.TextSize }, "regular")
	return []tryKey{
		key("stuck.detect", 1, true, "", "say which rows are stuck on their screen, with the evidence; nothing moves, each is logged", func(c *config) *bool { return &c.Stuck.Detect }),
		key("inbox.groups", 2, true, "", "the Inbox in groups, with reasons and the new header", func(c *config) *bool { return &c.Inbox.Groups }),
		key("inbox.answerMenus", 3, true, "", "answer a menu from the list: Enter then a number, buttons on the phone", func(c *config) *bool { return &c.Inbox.AnswerMenus }),
		key("inbox.stepPanel", 3, true, "", "Enter shows the file to read, the question to answer or what a silent session last said, before any session is opened", func(c *config) *bool { return &c.Inbox.StepPanel }),
		key("stuck.move", 4, false, "stuck.detect", "stuck rows listed first, and a notification for each", func(c *config) *bool { return &c.Stuck.Move }),
		key("newWork.enable", 5, false, "", "new work proposed by the control session; nothing runs", func(c *config) *bool { return &c.NewWork.Enable }),
		key("newWork.run", 6, false, "newWork.enable", "run what was proposed, on your yes", func(c *config) *bool { return &c.NewWork.Run }),
		theme, size,
		key("phone.bottomBar", 7, true, "", "the phone's tabs in a bar at the bottom", func(c *config) *bool { return &c.Phone.BottomBar }),
		key("phone.allPushesNeedKey", 7, false, "", "pushes marked as needing the desk", func(c *config) *bool { return &c.Phone.AllPushesNeedKey }),
		key("phone.animals", 7, true, "", "the animals on the phone's empty Inbox", func(c *config) *bool { return &c.Phone.Animals }),
		key("phone.wide", 7, false, "", "the phone's pages side by side in a wide window", func(c *config) *bool { return &c.Phone.Wide }),
	}
}()

func tryKeyNamed(name string) (tryKey, bool) {
	i := slices.IndexFunc(tryKeys, func(k tryKey) bool { return k.name == name })
	if i < 0 {
		return tryKey{}, false
	}
	return tryKeys[i], true
}

// trialsPath is where the trials are kept: beside ws's state. With a
// configuration of its own (WS_CONFIG: the tests, a sandbox started for
// one), there are none unless WS_TRY names a file: the user's trials are
// for the machine's own configuration.
func trialsPath() string {
	if p := os.Getenv("WS_TRY"); p != "" {
		return p
	}
	if os.Getenv("WS_CONFIG") != "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "sandbox", ".ws", "try.json")
}

// The trials as last read, and what the file looked like then: it is
// looked at on every load of the configuration and read only when changed.
var trials struct {
	sync.Mutex
	path  string
	size  int64
	mtime int64
	got   map[string]string
}

func loadTrials(path string) map[string]string {
	if path == "" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	trials.Lock()
	defer trials.Unlock()
	if trials.path == path && trials.size == fi.Size() && trials.mtime == fi.ModTime().UnixNano() {
		return trials.got
	}
	got := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &got)
	}
	trials.path, trials.size, trials.mtime, trials.got = path, fi.Size(), fi.ModTime().UnixNano(), got
	return got
}

func saveTrials(path string, t map[string]string) error {
	if path == "" {
		return fmt.Errorf("there is nowhere to keep a trial: this ws runs on a configuration of its own")
	}
	if len(t) == 0 {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// applyTrials lays the trials over a configuration: for the redesign's
// keys only, and only values a key takes. Then a key that needs another
// counts as off while that one is off.
func applyTrials(c *config, t map[string]string) {
	layTrials(c, t)
	forceNeeds(c)
}

// layTrials sets the keys that have a trial, as the trial says.
func layTrials(c *config, t map[string]string) {
	for _, k := range tryKeys {
		if v, ok := t[k.name]; ok && slices.Contains(k.values, v) {
			k.set(c, v)
		}
	}
}

// forceNeeds switches off every key whose needed key is off.
func forceNeeds(c *config) {
	for _, k := range tryKeys {
		if k.needs == "" {
			continue
		}
		if n, ok := tryKeyNamed(k.needs); ok && n.get(c) == n.values[0] {
			k.set(c, k.values[0])
		}
	}
}

// tryValue reads what the user typed for a key: on and off for a switch,
// or one of the key's own values.
func tryValue(k tryKey, v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if slices.Contains(k.values, v) {
		return v, nil
	}
	return "", fmt.Errorf("%s takes %s, not %q", k.name, strings.Join(k.values, " or "), v)
}

// tryCommand is `ws try`: the list, a trial set or dropped, or all dropped.
// base is the configuration without trials, to say where a value is from.
func tryCommand(out io.Writer, path string, base config, args []string) error {
	t := map[string]string{}
	for k, v := range loadTrials(path) {
		t[k] = v
	}
	switch {
	case len(args) == 0:
		// As set (by NixOS or a trial), and as it takes effect: a key
		// that needs another is off while that one is.
		set := base
		layTrials(&set, t)
		with := set
		forceNeeds(&with)
		for _, k := range tryKeys {
			from := "NixOS"
			if _, ok := t[k.name]; ok {
				from = "a trial"
			}
			note := ""
			switch n, ok := tryKeyNamed(k.needs); {
			case !k.built:
				note = "  (not built yet: stage " + fmt.Sprint(k.stage) + ")"
			case ok && n.get(&with) == n.values[0] && k.get(&set) != k.values[0]:
				note = "  (off while " + k.needs + " is off)"
			}
			fmt.Fprintf(out, "  %-24s %-8s from %-8s %s%s\n", k.name, k.get(&with), from, k.what, note)
		}
		fmt.Fprintln(out, "\nws try <key> <value> sets a trial at once, with no rebuild; ws try <key> reset drops it; ws try reset drops all.")
		fmt.Fprintln(out, "A key you keep goes into your NixOS configuration (me.shell.cdgo.<key>).")
		return nil
	case len(args) == 1 && args[0] == "reset":
		if err := saveTrials(path, nil); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s dropped: every key is as NixOS has it.\n", plural(len(t), "trial"))
		return nil
	case len(args) != 2:
		return fmt.Errorf("ws try, ws try <key> <value>, ws try <key> reset, or ws try reset")
	}
	k, ok := tryKeyNamed(args[0])
	if !ok {
		return fmt.Errorf("%q is not a key to try (ws try lists them)", args[0])
	}
	if args[1] == "reset" {
		delete(t, k.name)
		if err := saveTrials(path, t); err != nil {
			return err
		}
		with := base
		applyTrials(&with, t)
		fmt.Fprintf(out, "%s: as NixOS has it, %s.\n", k.name, k.get(&with))
		return nil
	}
	v, err := tryValue(k, args[1])
	if err != nil {
		return err
	}
	t[k.name] = v
	if err := saveTrials(path, t); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s: %s, as a trial. The list, the watcher and the phone take it up within a few seconds.\n", k.name, v)
	if n, ok := tryKeyNamed(k.needs); ok && v != k.values[0] {
		// As set (by NixOS or a trial), and as it takes effect: a key
		// that needs another is off while that one is.
		set := base
		layTrials(&set, t)
		with := set
		forceNeeds(&with)
		if n.get(&with) == n.values[0] {
			fmt.Fprintf(out, "It does nothing while %s is off: ws try %s on.\n", k.needs, k.needs)
		}
	}
	if !k.built {
		fmt.Fprintf(out, "This build does not have it yet (stage %d): the trial is kept, and does nothing until then.\n", k.stage)
	}
	return nil
}

// configWithoutTrials is the machine's configuration as NixOS wrote it.
func configWithoutTrials() config {
	path := os.Getenv("WS_CONFIG")
	if path == "" {
		path = "/etc/ws/config.json"
	}
	var c config
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}
