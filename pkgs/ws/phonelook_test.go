package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Every colour that text is written in reads on what is behind it, in
// each theme and at each text size: 4.5 to 1, as the designer measured.
func TestPhoneContrast(t *testing.T) {
	if c := contrast("#000000", "#ffffff"); c < 20.9 || c > 21.1 {
		t.Fatalf("black on white: %v", c)
	}
	if c := contrast("#777777", "#777777"); c != 1 {
		t.Fatalf("a colour on itself: %v", c)
	}
	for name, p := range phonePalettes {
		for what, pair := range map[string][2]string{
			"text on the page": {p.fg, p.bg}, "text on a card": {p.fg, p.card},
			"grey on the page": {p.dim, p.bg}, "grey on a card": {p.dim, p.card},
			"large grey on the page": {p.strong, p.bg}, "large grey on a card": {p.strong, p.card},
			"red on the page": {p.red, p.bg}, "red on a card": {p.red, p.card}, "red on its pill": {p.fg, p.pillR},
			"yellow on the page": {p.yellow, p.bg}, "yellow on a card": {p.yellow, p.card}, "text on a yellow pill": {p.fg, p.pillY},
			"green on the page": {p.green, p.bg}, "green on a card": {p.green, p.card}, "text on a green pill": {p.fg, p.pillG},
			"blue on the page": {p.blue, p.bg}, "blue on a card": {p.blue, p.card}, "text on a blue pill": {p.fg, p.pillB},
			"purple on the page": {p.purple, p.bg}, "purple on a card": {p.purple, p.card}, "text on a purple pill": {p.fg, p.pillM},
			"text on a filled button": {p.on, p.blue}, "text on a note": {p.on, p.green}, "text on a bad note": {p.on, p.red},
			"text on a plain button or pill": {p.fg, p.line},
			"the stuck colour on its tint":   {p.red, p.pillR},
		} {
			if c := contrast(pair[0], pair[1]); c < 4.5 {
				t.Errorf("%s, %s: %s on %s is %.2f to 1", name, what, pair[0], pair[1], c)
			}
		}
	}
	// The designer's own values are the ones in use.
	b, k := phonePalettes["beige"], phonePalettes["black"]
	if b.bg != "#efe6d2" || b.fg != "#1c1c1c" || b.dim != "#6b6457" || b.blue != "#0e6b72" || b.red != "#a8235a" || b.pillR != "#f7e1e8" ||
		k.bg != "#1c1c1c" || k.fg != "#f8f6f2" || k.blue != "#44bfbf" || k.red != "#ff77aa" || k.pillR != "#2a1620" {
		t.Error("a colour of the design was changed")
	}
}

// With none of the look's keys set the page is the one it was; each key
// adds its class and its rules, and nothing of the page's working parts
// goes with any of them.
func TestPhoneLook(t *testing.T) {
	if class, css, bar := phoneLook(phoneConfig{}); class != "" || css != "" || bar != "#282828" {
		t.Fatalf("with no key set: %q %q %q", class, css, bar)
	}
	if class, css, bar := phoneLook(phoneConfig{Theme: "dark", TextSize: "regular"}); class != "" || css != "" || bar != "#282828" {
		t.Fatalf("with today's values named: %q %q %q", class, css, bar)
	}
	class, css, bar := phoneLook(phoneConfig{Theme: "beige", TextSize: "large", BottomBar: true})
	if class != "t-beige s-large bb" || bar != "#efe6d2" || !strings.Contains(css, "--bg:#efe6d2") || !strings.Contains(css, "font-size:18.5px") ||
		!strings.Contains(css, "--dim:#4f4a40") || !strings.Contains(css, "html.bb nav{position:fixed") {
		t.Fatalf("beige, large, with the bar: %q %q\n%s", class, bar, css)
	}
	if class, css, _ := phoneLook(phoneConfig{Theme: "pink"}); class != "" || css != "" {
		t.Fatalf("a theme there is none of: %q %q", class, css)
	}
	if _, css, _ := phoneLook(phoneConfig{TextSize: "large"}); !strings.Contains(css, "--dim:"+darkStrong) {
		t.Fatalf("large on today's theme: %s", css)
	}

	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	now := time.Now()
	rows := []row{{Kind: "session", SessionID: "a", Level: act, State: "idle", Eff: "blocked", Line: "cannot push", Do: "push", Push: []pushSpec{{Clone: "r", Remote: "fork", Branch: "b"}}, Workspace: "proj", Sandbox: "proj", Since: now}}
	writeSnapshot(snapshot{At: now, Rows: rows})
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) { return "", nil }}
	h := s.handler()
	get := func(path string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	// The time the page was made is the one thing that differs from one
	// fetch to the next.
	clock := regexp.MustCompile(`\d\d:\d\d:\d\d`)
	stamp := func(s string) string { return clock.ReplaceAllString(s, "") }
	set := func(phone string) { _ = os.WriteFile(conf, []byte(`{"phone":`+phone+`}`), 0o644) }
	set(`{"enable":true}`)
	today := stamp(get("/?v=inbox"))
	if !strings.Contains(today, "<!doctype html><html><head>") || !strings.Contains(today, `content="#282828"`) || strings.Contains(today, "html.t-") {
		t.Fatalf("today's page:\n%s", today[:300])
	}
	// Today's values, named: the same page, to the byte.
	set(`{"enable":true,"theme":"dark","textSize":"regular","bottomBar":false,"animals":false}`)
	if named := stamp(get("/?v=inbox")); named != today {
		t.Fatal("the page differs with today's values named")
	}
	for _, c := range []struct{ phone, class, has string }{
		{`{"theme":"beige"}`, `<html class="t-beige">`, "--bg:#efe6d2"},
		{`{"theme":"black"}`, `<html class="t-black">`, "--bg:#1c1c1c"},
		{`{"textSize":"large"}`, `<html class="s-large">`, "font-size:18.5px"},
		{`{"theme":"beige","textSize":"large"}`, `<html class="t-beige s-large">`, "--dim:#4f4a40"},
	} {
		set(c.phone)
		page := get("/?v=inbox")
		if !strings.Contains(page, c.class) || !strings.Contains(page, c.has) {
			t.Errorf("%s: no %q or %q", c.phone, c.class, c.has)
		}
		// The page's working parts are all there, whatever its look: the
		// row, its step, and the token every action is sent with.
		for _, part := range []string{">proj<", ">push<", `data-token="tok"`, "function wsLive"} {
			if !strings.Contains(page, part) {
				t.Errorf("%s: the page lost %q", c.phone, part)
			}
		}
	}
	// The bar at the foot: four places and More, which holds the rest.
	set(`{"bottomBar":true}`)
	page := get("/?v=inbox")
	nav := page[strings.Index(page, "<nav>"):strings.Index(page, "</nav>")]
	for _, want := range []string{">Inbox<", ">Projects<", ">Sessions<", ">Control<", ">More<"} {
		if !strings.Contains(nav, want) {
			t.Errorf("no %s in the bar: %s", want, nav)
		}
	}
	if strings.Count(nav, "<a ") != 5 || strings.Contains(nav, ">Reminders<") {
		t.Errorf("the bar: %s", nav)
	}
	more := get("/?v=more")
	for _, want := range []string{">Working<", ">Intake<", ">Progress<", ">Reminders<", ">Recents<", ">Accounts<"} {
		if !strings.Contains(more, want) {
			t.Errorf("no %s under More", want)
		}
	}
	if !strings.Contains(more, `href="/?v=more" class="on"`) {
		t.Error("More is not marked as the page in view")
	}
	// A page under More marks More.
	if p := get("/?v=reminders"); !strings.Contains(p, `href="/?v=more" class="on"`) {
		t.Error("a page under More does not mark More")
	}
	// Without the bar there is no such page: it is the Inbox, as any
	// view there is none of.
	set(`{}`)
	if p := get("/?v=more"); strings.Contains(p, ">More<") {
		t.Error("the More page without the bar")
	}
}

// The phone's animals are the terminal's, frame for frame, and show only
// on an empty Inbox with their key on.
func TestPhoneAnimals(t *testing.T) {
	frames, still := zooFrames(44, 7)
	if len(frames) < 100 || strings.TrimSpace(still) == "" {
		t.Fatalf("%d frames, still %q", len(frames), still)
	}
	for i, f := range frames {
		if f != strings.Join(animalLines(i, 44, 7), "\n") {
			t.Fatalf("frame %d differs from the terminal's", i)
		}
	}
	if f, _ := zooFrames(10, 7); f != nil {
		t.Error("animals in a field too narrow")
	}
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	conf := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WS_CONFIG", conf)
	now := time.Now()
	s := &server{w: world{root: root, statePath: filepath.Join(root, "state.json")}, token: "tok", run: func(args ...string) (string, error) { return "", nil }}
	h := s.handler()
	get := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/?v=inbox", nil)
		req.AddCookie(&http.Cookie{Name: phoneCookie, Value: "tok"})
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	busy := []row{{Kind: "session", SessionID: "w", Level: working, State: "busy", Workspace: "busy", Sandbox: "busy", Since: now}}
	needs := []row{{Kind: "session", SessionID: "a", Level: act, State: "idle", Eff: "asking", Workspace: "asks", Sandbox: "asks", Since: now}}
	_ = os.WriteFile(conf, []byte(`{"phone":{"animals":true}}`), 0o644)
	writeSnapshot(snapshot{At: now, Rows: busy})
	if p := get(); !strings.Contains(p, `id="zoo"`) || !strings.Contains(p, "prefers-reduced-motion") {
		t.Error("no animals on an empty Inbox")
	}
	writeSnapshot(snapshot{At: now, Rows: needs})
	if p := get(); strings.Contains(p, `id="zoo"`) {
		t.Error("animals beside rows that need the user")
	}
	_ = os.WriteFile(conf, []byte(`{}`), 0o644)
	writeSnapshot(snapshot{At: now, Rows: busy})
	if p := get(); strings.Contains(p, `id="zoo"`) {
		t.Error("animals with their key off")
	}
}

// A theme's own card border must not take the colour that says what a
// row needs off its left edge.
func TestPhoneThemeKeepsLevels(t *testing.T) {
	for _, theme := range []string{"beige", "black"} {
		_, css, _ := phoneLook(phoneConfig{Theme: theme})
		if strings.Contains(css, ".card{border:") || strings.Contains(css, "border-left") {
			t.Errorf("%s: its card rule sets the left border", theme)
		}
	}
}
