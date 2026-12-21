package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The redesign's keys: off unless set, set by NixOS or by a trial, and a
// trial reaches these keys and nothing else.
func TestTryKeys(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "config.json")
	try := filepath.Join(dir, "state", "try.json")
	t.Setenv("WS_CONFIG", conf)
	t.Setenv("WS_TRY", try)
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(conf, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// With none of the keys set, a configuration loads as it always did.
	write(`{"maxLive": 30, "sandbox": true, "phone": {"enable": true, "idleMinutes": 2}}`)
	c := loadConfig()
	if c.Stuck.Detect || c.Stuck.Move || c.Inbox.Groups || c.Inbox.AnswerMenus || c.NewWork.Enable || c.NewWork.Run ||
		c.Phone.Theme != "" || c.Phone.BottomBar || c.MaxLive != 30 || !c.Phone.Enable {
		t.Fatalf("with no key set: %+v", c)
	}
	// With all of them set, it loads.
	write(`{"maxLive": 30, "stuck": {"detect": true, "move": true}, "inbox": {"groups": true, "answerMenus": true},
		"newWork": {"enable": true, "run": true},
		"phone": {"enable": true, "theme": "beige", "textSize": "large", "bottomBar": true, "allPushesNeedKey": true, "animals": true, "wide": true}}`)
	c = loadConfig()
	if !c.Stuck.Detect || !c.Stuck.Move || !c.Inbox.Groups || !c.Inbox.AnswerMenus || !c.NewWork.Enable || !c.NewWork.Run ||
		c.Phone.Theme != "beige" || c.Phone.TextSize != "large" || !c.Phone.BottomBar || !c.Phone.AllPushesNeedKey || !c.Phone.Animals || !c.Phone.Wide {
		t.Fatalf("with every key set: %+v", c)
	}
	// One that needs another is off while that one is off.
	write(`{"stuck": {"move": true}, "newWork": {"run": true}}`)
	if c = loadConfig(); c.Stuck.Move || c.NewWork.Run {
		t.Fatalf("a key on without the one it needs: %+v %+v", c.Stuck, c.NewWork)
	}

	// A trial sets a key at once, over NixOS, and says where it is from.
	write(`{"maxLive": 30, "phone": {"enable": true}}`)
	base := func() config { return configWithoutTrials() }
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return tryCommand(&out, try, base(), args)
	}
	if err := run("stuck.detect", "on"); err != nil || !loadConfig().Stuck.Detect {
		t.Fatalf("set: %v %s", err, out.String())
	}
	if err := run(); err != nil || !strings.Contains(out.String(), "stuck.detect") {
		t.Fatal(err)
	}
	for _, l := range strings.Split(out.String(), "\n") {
		switch {
		case strings.Contains(l, "stuck.detect") && (!strings.Contains(l, " on ") || !strings.Contains(l, "a trial")):
			t.Errorf("the list: %q", l)
		case strings.Contains(l, "inbox.answerMenus") && (!strings.Contains(l, " off ") || !strings.Contains(l, "NixOS") || !strings.Contains(l, "not built yet")):
			t.Errorf("the list: %q", l)
		}
	}
	// One that needs another says so, and does nothing meanwhile.
	if err := run("stuck.detect", "off"); err != nil {
		t.Fatal(err)
	}
	if err := run("stuck.move", "on"); err != nil || !strings.Contains(out.String(), "does nothing while stuck.detect is off") || loadConfig().Stuck.Move {
		t.Fatalf("a key that needs another: %v %s", err, out.String())
	}
	if err := run("stuck.detect", "on"); err != nil || !loadConfig().Stuck.Move {
		t.Fatalf("with the one it needs on: %v %+v", err, loadConfig().Stuck)
	}
	// A value of its own.
	if err := run("phone.theme", "beige"); err != nil || loadConfig().Phone.Theme != "beige" {
		t.Fatalf("a named value: %v", err)
	}
	// What is no key, or no value of the key, fails and changes nothing.
	before, _ := os.ReadFile(try)
	for _, bad := range [][]string{{"maxLive", "5"}, {"phone.enable", "off"}, {"stuck.detect", "maybe"}, {"phone.theme", "pink"}, {"phone.theme", "on"}, {"nope", "on"}, {"stuck.detect"}, {"a", "b", "c"}} {
		if err := run(bad...); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
	if after, _ := os.ReadFile(try); string(after) != string(before) {
		t.Error("a refused trial changed the file")
	}
	// A trial written by hand for a key that is none of these is not laid over.
	if err := os.WriteFile(try, []byte(`{"stuck.detect":"on","maxLive":"1","phone.enable":"off","phone.theme":"pink"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if c = loadConfig(); !c.Stuck.Detect || c.MaxLive != 30 || !c.Phone.Enable || c.Phone.Theme != "" {
		t.Fatalf("a trial reached past the new keys: %+v", c)
	}
	// Dropped one by one, and all at once.
	if err := run("stuck.detect", "reset"); err != nil || loadConfig().Stuck.Detect {
		t.Fatalf("reset one: %v", err)
	}
	if err := run("stuck.detect", "on"); err != nil {
		t.Fatal(err)
	}
	if err := run("reset"); err != nil || loadConfig().Stuck.Detect {
		t.Fatalf("reset all: %v", err)
	}
	if _, err := os.Stat(try); err == nil {
		t.Error("the file of trials stayed after reset")
	}
	// With a configuration of its own and no file named, there are no trials.
	t.Setenv("WS_TRY", "")
	if trialsPath() != "" {
		t.Errorf("trials beside a configuration of its own: %q", trialsPath())
	}
	// No session can set one: not control, not a manager, not the dev window.
	for _, args := range [][]string{{"try"}, {"try", "stuck.detect", "on"}, {"try", "reset"}} {
		if ok, _ := doorAllows(args); ok {
			t.Errorf("%v allowed to control", args)
		}
		if ok, _ := devDoorAllows(args); ok {
			t.Errorf("%v allowed to the dev window", args)
		}
		if ok, _ := projectDoorAllows(world{root: dir}, "proj")(args); ok {
			t.Errorf("%v allowed to a manager", args)
		}
	}
}

// A key NixOS has on, whose needed key is off, is listed as off with the
// reason, and a reset says what it comes to.
func TestTryNeeds(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "config.json")
	try := filepath.Join(dir, "try.json")
	t.Setenv("WS_CONFIG", conf)
	t.Setenv("WS_TRY", try)
	if err := os.WriteFile(conf, []byte(`{"stuck": {"move": true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// As if stage 4 were built, for the note to show.
	for i := range tryKeys {
		if tryKeys[i].name == "stuck.move" {
			tryKeys[i].built = true
			defer func() { tryKeys[i].built = false }()
		}
	}
	var out bytes.Buffer
	if err := tryCommand(&out, try, configWithoutTrials(), nil); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "stuck.move") {
			found = strings.Contains(l, " off ") && strings.Contains(l, "off while stuck.detect is off")
		}
	}
	if !found {
		t.Errorf("the list: %s", out.String())
	}
	out.Reset()
	if err := tryCommand(&out, try, configWithoutTrials(), []string{"stuck.move", "reset"}); err != nil || !strings.Contains(out.String(), "as NixOS has it, off") {
		t.Errorf("reset: %v %s", err, out.String())
	}
}
