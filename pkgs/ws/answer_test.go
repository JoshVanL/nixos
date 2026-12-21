package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const askMenu = `
 Which way should the test be fixed?

 ❯ 1. Add the fix to their pull request
      It lands with their change, and needs their review
   2. Open a pull request of our own
   3. Leave it, and tell them
      They may not get to it this week, so the test stays red on
      master meanwhile
   4. Type something.

 Enter to select · ↑/↓ to navigate · Esc to cancel
`

func moved(menu string, to int) string {
	lines := strings.Split(strings.ReplaceAll(menu, "❯", " "), "\n")
	for i, l := range lines {
		if strings.Contains(l, " "+string(rune('0'+to))+". ") {
			j := strings.Index(l, string(rune('0'+to))+". ")
			lines[i] = l[:j-2] + "❯ " + l[j:]
		}
	}
	return strings.Join(lines, "\n")
}

// A menu is offered for answering only when all of it is read.
func TestParseOptions(t *testing.T) {
	opts := parseOptions(askMenu)
	if len(opts) != 4 || opts[0].Label != "Add the fix to their pull request" || !opts[0].Cursor || opts[1].Cursor ||
		opts[0].Hint != "It lands with their change, and needs their review" || !strings.HasSuffix(opts[2].Hint, "master meanwhile") || opts[3].N != 4 {
		t.Fatalf("%+v", opts)
	}
	// One that asks for typing is read, and not offered.
	if p := pickable(opts); len(p) != 3 || p[2].N != 3 {
		t.Fatalf("to pick: %+v", p)
	}
	if h := optionsHint(opts); h != "Enter, then 1 Add the fix to their pull request · 2 Open a pull request of our own · 3 Leave it, and tell them" {
		t.Errorf("the hint: %q", h)
	}
	// Claude Code's own menu, in its box.
	if got := parseOptions(resumeMenu); len(got) != 3 || got[0].Label != "Resume from summary (recommended)" || !got[0].Cursor {
		t.Fatalf("resume: %+v", got)
	}
	// More than four options.
	many := " Pick one\n ❯ 1. a\n   2. b\n   3. c\n   4. d\n   5. e\n   6. f\n Enter to select\n"
	if got := parseOptions(many); len(got) != 6 || got[5].Label != "f" {
		t.Fatalf("six options: %+v", got)
	}
	// A list in the conversation above is not part of the menu.
	above := "The plan:\n  1. Read\n  2. Change\n\n Go on?\n ❯ 1. Yes\n   2. No\n Enter to select\n"
	if got := parseOptions(above); len(got) != 2 || got[0].Label != "Yes" {
		t.Fatalf("a list above the menu: %+v", got)
	}
	for name, screen := range map[string]string{
		"no menu":             "> \n  ? for shortcuts\n",
		"no hint":             " ❯ 1. Yes\n   2. No\n",
		"no cursor":           " Go on?\n   1. Yes\n   2. No\n Enter to select\n",
		"numbers left out":    " Go on?\n ❯ 1. Yes\n   3. No\n Enter to select\n",
		"not from 1":          " Go on?\n ❯ 2. Yes\n   3. No\n Enter to select\n",
		"one option":          " Go on?\n ❯ 1. Yes\n Enter to select\n",
		"other text under it": " Go on?\n ❯ 1. Yes\n   2. No\nSomething else entirely\n Enter to select\n",
		"more than nine":      " P\n ❯ 1. a\n   2. b\n   3. c\n   4. d\n   5. e\n   6. f\n   7. g\n   8. h\n   9. i\n   10. j\n Enter to select\n",
	} {
		if got := parseOptions(screen); got != nil {
			t.Errorf("%s: offered %+v", name, got)
		}
	}
	// A menu's name is of all its options: another menu has another.
	if optionsHash(opts) == optionsHash(parseOptions(resumeMenu)) || optionsHash(nil) != "" || !menuName.MatchString(optionsHash(opts)) {
		t.Error("menus are not told apart by name")
	}
}

// An answer is given only to the menu it was meant for, and Enter is
// never pressed on a menu that was not read a moment before.
func TestAnswerOption(t *testing.T) {
	name := optionsHash(parseOptions(askMenu))
	for _, c := range []struct {
		what    string
		n       int
		menu    string
		screens []string // what each read of the screen gives, in turn
		keys    string
		fails   string
	}{
		{"the number alone picks it: the menu is gone", 2, name, []string{askMenu, "> working on it\n"}, "2", ""},
		{"the number moves the cursor: Enter confirms", 2, name, []string{askMenu, moved(askMenu, 2), "> working\n"}, "2 Enter", ""},
		{"another menu than the one shown: nothing pressed", 2, name, []string{resumeMenu}, "", "the screen changed"},
		{"no menu any more: nothing pressed", 1, name, []string{"> \n"}, "", "the screen changed"},
		{"another menu opened after the number: no Enter", 2, name, []string{askMenu, resumeMenu}, "2", "another menu shows now"},
		{"the cursor did not move to it: no Enter", 3, name, []string{askMenu, askMenu}, "3", "did not move to it"},
		{"the menu stays after Enter", 2, name, []string{askMenu, moved(askMenu, 2), moved(askMenu, 2)}, "2 Enter", "still there"},
		{"an option that asks for typing", 4, name, []string{askMenu}, "", "no option 4 to pick"},
		{"a number the menu has not", 7, name, []string{askMenu}, "", "no option 7"},
		{"the cursor is on it already: Enter alone", 1, name, []string{askMenu, "> working\n"}, "Enter", ""},
		{"the cursor on it, and the menu stays", 1, name, []string{askMenu, askMenu}, "Enter", "still there"},
		{"the cursor is on one that takes typing: nothing pressed", 2, name, []string{moved(askMenu, 4)}, "", "takes typing"},
		{"the same options under another question: nothing pressed", 2, name, []string{strings.Replace(askMenu, "Which way should the test be fixed?", "Delete the branch as well?", 1)}, "", "the screen changed"},
		{"another question with these options after the number: no Enter", 2, name, []string{askMenu, strings.Replace(moved(askMenu, 2), "Which way should the test be fixed?", "Delete the branch as well?", 1)}, "2", "another menu shows now"},
		{"no name given", 1, "", []string{askMenu}, "", "the screen changed"},
	} {
		var keys []string
		read := func() (string, error) {
			s := c.screens[0]
			if len(c.screens) > 1 {
				c.screens = c.screens[1:]
			}
			return s, nil
		}
		err := answerOption(c.n, c.menu, read, func(k string) error { keys = append(keys, k); return nil }, func() {})
		if got := strings.Join(keys, " "); got != c.keys {
			t.Errorf("%s: pressed %q, want %q", c.what, got, c.keys)
		}
		if (c.fails == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.fails)) {
			t.Errorf("%s: %v, want %q", c.what, err, c.fails)
		}
	}
	// A screen that cannot be read: nothing is pressed.
	pressed := 0
	if err := answerOption(1, name, func() (string, error) { return "", errors.New("no pane") }, func(string) error { pressed++; return nil }, func() {}); err == nil || pressed != 0 {
		t.Errorf("with no screen: %v, %d keys", err, pressed)
	}
}

// The watcher reads the menu off a waiting session's screen, onto its
// row and the pull request's row it is listed under, with the key on.
func TestMenusOnRows(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	sw := newStuckWatch(filepath.Join(dir, "workspace"), filepath.Join(dir, ".ws", "state.json"))
	reads := 0
	sw.read = func(sandbox string) (string, error) {
		reads++
		return map[string]string{"asks": askMenu, "r-pr-7": resumeMenu, "plain": "> \n"}[sandbox], nil
	}
	sw.staged = func(string) bool { return false }
	rows := func() []row {
		return []row{
			{Kind: "session", Workspace: "asks", Sandbox: "asks", State: "waiting", Asks: "question", Since: now},
			{Kind: "github", PR: "o/r#7", Workspace: "r-pr-7", State: "review", Lead: true, Since: now},
			{Kind: "session", Workspace: "r-pr-7", Sandbox: "r-pr-7", State: "waiting", Parent: "o/r#7", Asks: "menu", Since: now},
			{Kind: "session", Workspace: "plain", Sandbox: "plain", State: "waiting", Since: now},
			{Kind: "session", Workspace: "idle", Sandbox: "idle", State: "idle", Since: now},
		}
	}
	rs := rows()
	sw.mark(rs, false, now)
	if reads != 0 || rs[0].Options != nil {
		t.Fatalf("with both keys off: %d reads, %+v", reads, rs[0].Options)
	}
	sw.menus = true
	rs = rows()
	sw.mark(rs, false, now)
	if len(rs[0].Options) != 4 || rs[0].OptionsOf != "asks" || len(rs[1].Options) != 3 || rs[1].OptionsOf != "r-pr-7" || len(rs[2].Options) != 3 ||
		rs[3].Options != nil || rs[4].Options != nil || reads != 3 {
		t.Fatalf("menus: %d %q, %d %q, %d reads", len(rs[0].Options), rs[0].OptionsOf, len(rs[1].Options), rs[1].OptionsOf, reads)
	}
	// Reading menus is not detecting stuck rows: nothing is marked or logged.
	for _, r := range rs {
		if r.Stuck != nil {
			t.Errorf("%s marked stuck with detection off", r.Name())
		}
	}
	if _, err := os.Stat(sw.logPath); err == nil {
		t.Error("a stuck log written with detection off")
	}
}

// The phone's page of a row offers the menu's options as buttons, above
// the keys, and an answer goes through ws __opt with the menu's name.
func TestServeMenus(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	now := time.Now()
	opts := parseOptions(askMenu)
	name := optionsHash(opts)
	writeSnapshot(snapshot{At: now, Rows: []row{
		{Kind: "session", SessionID: "q", Level: act, State: "waiting", Eff: "asking", Workspace: "asks", Sandbox: "asks", Since: now, Options: opts, OptionsOf: "asks"},
		{Kind: "github", PR: "o/r#7", Level: act, State: "review", Workspace: "r-pr-7", Lead: true, Since: now, Options: opts, OptionsOf: "r-pr-7"},
		{Kind: "session", SessionID: "k", Level: act, State: "waiting", Workspace: "r-pr-7", Sandbox: "r-pr-7", Parent: "o/r#7", Since: now, Options: opts, OptionsOf: "r-pr-7"},
	}})
	var ran [][]string
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) {
		ran = append(ran, args)
		return "its screen", nil
	}}
	h := s.handler()
	do := func(method, path string, form url.Values) (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	answer := func(k, n, menu string) [][]string {
		ran = nil
		do("POST", "/do", url.Values{"token": {"tok"}, "k": {k}, "a": {"opt"}, "n": {n}, "menu": {menu}})
		var opt [][]string
		for _, r := range ran {
			if r[0] == "__opt" {
				opt = append(opt, r)
			}
		}
		return opt
	}
	// With the key off: no buttons, today's keys, and no answer taken.
	_ = os.WriteFile(conf, []byte(`{}`), 0o644)
	_, page := do("GET", "/row?k=s%3Aq", nil)
	if strings.Contains(page, `value="opt"`) || !strings.Contains(page, `value="key"`) || !strings.Contains(page, ">9<") {
		t.Fatalf("with the key off: buttons %v, keys %v", strings.Contains(page, `value="opt"`), strings.Contains(page, `value="key"`))
	}
	if got := answer("s:q", "2", name); len(got) != 0 {
		t.Fatalf("an answer taken with the key off: %v", got)
	}
	_ = os.WriteFile(conf, []byte(`{"inbox":{"answerMenus":true}}`), 0o644)
	_, page = do("GET", "/row?k=s%3Aq", nil)
	for _, want := range []string{">1 Add the fix to their pull request<", ">3 Leave it, and tell them<", `name="menu" value="` + name + `"`, "Or press a key yourself", `value="key"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q on the row's page", want)
		}
	}
	if strings.Contains(page, "Type something") && strings.Contains(page, ">4 Type something") {
		t.Error("an option that asks for typing is a button")
	}
	if got := answer("s:q", "2", name); len(got) != 1 || strings.Join(got[0], " ") != "__opt asks 2 "+name {
		t.Fatalf("an answer: %v", got)
	}
	// A pull request's row answers in the session that reviews it, and
	// shows that session's screen and keys.
	ran = nil
	_, page = do("GET", "/row?k="+url.QueryEscape(rowKey(row{Kind: "github", PR: "o/r#7"})), nil)
	if !strings.Contains(page, ">2 Open a pull request of our own<") || !strings.Contains(page, "its screen") {
		t.Errorf("the pull request's page has no menu or screen")
	}
	// The keys on that page go to the same session.
	ran = nil
	do("POST", "/do", url.Values{"token": {"tok"}, "k": {rowKey(row{Kind: "github", PR: "o/r#7"})}, "a": {"key"}, "key": {"Escape"}})
	if len(ran) == 0 || strings.Join(ran[0], " ") != "__key r-pr-7 Escape" {
		t.Errorf("a key on a pull request's page: %v", ran)
	}
	if got := answer(rowKey(row{Kind: "github", PR: "o/r#7"}), "1", name); len(got) != 1 || got[0][1] != "r-pr-7" {
		t.Fatalf("an answer on a pull request's row: %v", got)
	}
	// What is no option's number, or no menu's name, runs nothing.
	for _, bad := range [][2]string{{"0", name}, {"12", name}, {"x", name}, {"2", "nope"}, {"2", ""}, {"2", name + "; rm -rf"}} {
		if got := answer("s:q", bad[0], bad[1]); len(got) != 0 {
			t.Errorf("%v ran %v", bad, got)
		}
	}
}

// In the list: Enter on a row whose session shows a menu, then a number,
// answers it; any other key drops it; and digits switch views otherwise.
func TestUIAnswerMode(t *testing.T) {
	now := time.Now()
	opts := parseOptions(askMenu)
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	m := ui{w: world{statePath: filepath.Join(t.TempDir(), "state.json")}, width: 120, height: 30, now: now, loaded: true, view: "inbox"}
	m.rs = []row{{Kind: "session", SessionID: "q", Level: act, State: "waiting", Eff: "asking", Workspace: "asks", Sandbox: "asks", Since: now, Options: opts, OptionsOf: "asks"}}
	m.answerMenus = true
	m.render()
	press := func(k string) bool {
		next, cmd := m.key(k)
		m = next.(ui)
		return cmd != nil
	}
	if !strings.Contains(m.View(), "Enter, then 1 Add the fix") {
		t.Errorf("the footer does not say how to answer:\n%s", m.View())
	}
	if ran := press("enter"); ran || m.answering == "" || !strings.Contains(m.note, "2 Open a pull request of our own") {
		t.Fatalf("enter: ran %v, answering %q, note %q", ran, m.answering, m.note)
	}
	if ran := press("2"); !ran || m.answering != "" || !strings.Contains(m.note, "answering asks with 2") || m.view != "inbox" {
		t.Fatalf("2: ran %v, answering %q, note %q, view %q", ran, m.answering, m.note, m.view)
	}
	// Esc, a number the menu has not, or one that asks for typing: nothing sent.
	for _, k := range []string{"esc", "7", "4", "j"} {
		press("enter")
		if ran := press(k); ran || m.answering != "" || !strings.Contains(m.note, "not answered") {
			t.Errorf("%s after enter: ran %v, answering %q, note %q", k, ran, m.answering, m.note)
		}
	}
	// The answer is for the menu shown at Enter: with another on the row
	// by then, or its line replaced, or after a while, nothing is sent.
	press("enter")
	m.rs[0].Options = parseOptions(strings.Replace(askMenu, "Which way", "Which other way", 1))
	m.render()
	if ran := press("2"); ran || !strings.Contains(m.note, "its menu changed") {
		t.Errorf("a new menu under the old prompt: ran %v, note %q", ran, m.note)
	}
	m.rs[0].Options = opts
	m.render()
	press("enter")
	next, _ := m.Update(noteMsg("refreshed"))
	m = next.(ui)
	if ran := press("2"); ran || m.view == "inbox" {
		t.Errorf("after another line replaced the prompt: ran %v, view %q", ran, m.view)
	}
	m.view = "inbox"
	m.render()
	press("enter")
	m.answerAt = time.Now().Add(-2 * answerFor)
	if ran := press("2"); ran || !strings.Contains(m.note, "a while ago") {
		t.Errorf("long after Enter: ran %v, note %q", ran, m.note)
	}
	// Outside answer mode a digit switches views, as it always did.
	if press("2"); m.view == "inbox" {
		t.Error("a digit did not switch views outside answer mode")
	}
	m.view = "inbox"
	m.render()
	// With the key off, Enter does what it did: no answer mode.
	m.answerMenus = false
	if press("enter"); m.answering != "" {
		t.Error("answer mode with the key off")
	}
}

// The question is part of a menu's name: two that offer the same answers
// to different questions are different menus.
func TestMenuNameHasQuestion(t *testing.T) {
	a := parseOptions(" Use plan A?\n\n ❯ 1. Yes\n   2. No\n Enter to select\n")
	b := parseOptions(" Delete the branch?\n\n ❯ 1. Yes\n   2. No\n Enter to select\n")
	if len(a) != 2 || a[0].Question != "Use plan A?" || optionsHash(a) == optionsHash(b) {
		t.Fatalf("%+v %+v", a, b)
	}
	if q := parseOptions(askMenu)[0].Question; q != "Which way should the test be fixed?" {
		t.Errorf("the question: %q", q)
	}
}

// The Accounts page offers each account that is not live, and a tap
// switches to it through ws account use: only to an account ws knows.
func TestServeAccountSwitch(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sandbox", "workspace")
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("WS_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	accs := accounts{home: home}
	for _, name := range []string{"personal", "work"} {
		if err := os.MkdirAll(filepath.Dir(accs.creds(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(accs.creds(name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSnapshot(snapshot{At: time.Now()})
	var ran [][]string
	s := &server{w: world{root: root, statePath: filepath.Join(home, "sandbox", ".ws", "state.json")}, home: home, token: "tok", run: func(args ...string) (string, error) {
		ran = append(ran, args)
		return "", nil
	}}
	h := s.handler()
	do := func(method, path string, form url.Values) (int, string, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), rec.Header().Get("Location")
	}
	_, page, _ := do("GET", "/?v=accounts", nil)
	for _, name := range []string{"personal", "work"} {
		if !strings.Contains(page, `name="name" value="`+name+`"`) {
			t.Errorf("no button for %s", name)
		}
	}
	if _, page, _ := do("GET", "/", nil); strings.Contains(page, `value="account"`) {
		t.Error("account buttons on another page")
	}
	code, _, to := do("POST", "/do", url.Values{"token": {"tok"}, "a": {"account"}, "name": {"work"}})
	if code != http.StatusSeeOther || !strings.HasPrefix(to, "/?v=accounts") || len(ran) != 1 || strings.Join(ran[0], " ") != "account use work" {
		t.Fatalf("a switch: %d %q %v", code, to, ran)
	}
	ran = nil
	for _, bad := range []string{"", "nobody", "../work", "work --off", "-h"} {
		ran = nil
		if _, _, to := do("POST", "/do", url.Values{"token": {"tok"}, "a": {"account"}, "name": {bad}}); len(ran) != 0 || !strings.Contains(to, "bad=1") {
			t.Errorf("%q: ran %v, to %q", bad, ran, to)
		}
	}
	// As the page sends it: done goes back to the page with the note;
	// not done keeps the reason on screen, with no reload to wipe it.
	bg := func(name string, fail error) map[string]any {
		s.run = func(args ...string) (string, error) { return "the live login is not saved", fail }
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/do", strings.NewReader(url.Values{"token": {"tok"}, "a": {"account"}, "name": {name}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-WS", "1")
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		var res map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		return res
	}
	if res := bg("work", nil); res["bad"] != false || res["reload"] != nil || !strings.HasPrefix(fmt.Sprint(res["back"]), "/?v=accounts&note=") {
		t.Errorf("done, in the background: %v", res)
	}
	if res := bg("work", errors.New("exit 1")); res["bad"] != true || res["reload"] != nil || res["back"] != nil || !strings.Contains(fmt.Sprint(res["note"]), "not saved") {
		t.Errorf("not done, in the background: %v", res)
	}
	ran = nil
	s.run = func(args ...string) (string, error) { ran = append(ran, args); return "", nil }
	if !strings.Contains(phoneJS, "if(e.defaultPrevented)return;") || !strings.Contains(page, `id="accs" data-live="idle"`) {
		t.Error("a refused question still sends, or the buttons are not kept current")
	}
	// Not without the page's token.
	if code, _, _ := do("POST", "/do", url.Values{"token": {"x"}, "a": {"account"}, "name": {"work"}}); code != http.StatusForbidden || len(ran) != 0 {
		t.Errorf("without the token: %d %v", code, ran)
	}
}
