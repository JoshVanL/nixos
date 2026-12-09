package main

import (
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// `ws serve` is the list as web pages sized for a phone: the same views as
// the terminal, a page per row with what its session last said and shows,
// and a box to send it a message. It listens on this machine only; Tailscale
// publishes it to the user's own devices (modules/networking/ws-phone.nix),
// and that is the login. What it can do is talk to sessions and tidy the
// list. Posting to GitHub, stopping sandboxes and switching accounts stay at
// the terminal.

// phoneToken is the secret every action from the page carries, so that
// another site open in the same browser cannot trigger one. It is kept
// across restarts: the buttons on notifications already sent hold it.
func phoneToken(statePath string) (string, error) {
	path := filepath.Join(filepath.Dir(statePath), "phone-token")
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return tok, os.WriteFile(path, []byte(tok+"\n"), 0o600)
}

var ansiRE = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// ansiHTML turns a line of the terminal list into HTML, its colours as
// classes.
func ansiHTML(line string) template.HTML {
	class := map[string]string{"31": "r", "33": "y", "32": "g", "34": "b", "35": "m", "2": "d", "1": "B", "7": "sel"}
	var out strings.Builder
	open, at := 0, 0
	for _, m := range ansiRE.FindAllStringSubmatchIndex(line, -1) {
		out.WriteString(html.EscapeString(line[at:m[0]]))
		at = m[1]
		for _, code := range strings.Split(line[m[2]:m[3]], ";") {
			if c, ok := class[code]; ok {
				out.WriteString(`<span class="` + c + `">`)
				open++
			} else { // a reset, or a code the list does not use
				out.WriteString(strings.Repeat("</span>", open))
				open = 0
			}
		}
	}
	out.WriteString(html.EscapeString(line[at:]))
	out.WriteString(strings.Repeat("</span>", open))
	return template.HTML(out.String())
}

// phoneViews are the views the page offers, as screen.view and its title.
var phoneViews = [][2]string{{"inbox", "Inbox"}, {"", "Urgency"}, {"tree", "Grouped"}, {"projects", "Projects"}, {"recents", "Recents"}, {"reminders", "Reminders"}, {"accounts", "Accounts"}}

// phoneKeys are the keys the page may press in a session that shows a
// question or a menu.
var phoneKeys = []string{"1", "2", "3", "4", "Enter", "Escape", "Up", "Down"}

type server struct {
	w     world
	home  string
	token string
	// run executes a ws command and returns what it printed; replaced in
	// tests.
	run func(args ...string) (string, error)
}

func (s *server) rows(now time.Time) ([]row, []projectView, []string) {
	if snap, ok := s.w.latest(now); ok {
		return snap.Rows, snap.Views, snap.Warn
	}
	rs, gh, err := s.w.collect(now, false)
	if err != nil {
		return nil, nil, []string{err.Error()}
	}
	return rs, s.w.views(rs, gh, now), nil
}

const phoneCSS = `
body{font:15px -apple-system,system-ui,sans-serif;margin:0;background:#1d2021;color:#ebdbb2}
a{color:inherit;text-decoration:none}
nav{display:flex;overflow-x:auto;background:#282828;position:sticky;top:0}
nav a{padding:.7em .8em;white-space:nowrap;color:#a89984}
nav a.on{color:#1d2021;background:#ebdbb2;font-weight:600}
pre{font:12px ui-monospace,Menlo,monospace;margin:0;white-space:pre-wrap;word-break:break-word}
.list a,.list div{display:block;padding:.28em .6em;min-height:1.2em}
.list a{border-bottom:1px solid #282828}
.r{color:#fb4934}.y{color:#fabd2f}.g{color:#b8bb26}.b{color:#83a598}.m{color:#d3869b}.d{color:#928374}.B{font-weight:700}
main{padding:.7em}
h1{font-size:1.1em;margin:.2em 0}
dl{margin:.6em 0}dt{color:#928374;font-size:.85em}dd{margin:0 0 .5em}
.box{background:#282828;border-radius:6px;padding:.6em;margin:.6em 0;overflow-x:auto}
textarea{width:100%;box-sizing:border-box;min-height:5em;font:inherit;background:#32302f;color:inherit;border:1px solid #504945;border-radius:6px;padding:.5em}
button{font:inherit;padding:.6em .9em;margin:.3em .3em 0 0;border:0;border-radius:6px;background:#504945;color:#ebdbb2}
button.go{background:#b8bb26;color:#1d2021;font-weight:600}
.note{background:#3c3836;padding:.6em;border-left:3px solid #fabd2f;margin:.6em 0}
form{display:inline}
`

var phonePage = template.Must(template.New("page").Parse(`<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="theme-color" content="#1d2021"><meta name="apple-mobile-web-app-capable" content="yes">
<link rel="manifest" href="/manifest.json">
{{if .Refresh}}<meta http-equiv="refresh" content="{{.Refresh}}">{{end}}
<title>{{.Title}}</title><style>{{.CSS}}</style></head><body>
<nav>{{range .Tabs}}<a href="/?v={{.ID}}"{{if .On}} class="on"{{end}}>{{.Name}}</a>{{end}}</nav>
{{if .Note}}<div class="note">{{.Note}}</div>{{end}}
{{if .Lines}}<pre class="list">{{range .Lines}}{{if .Href}}<a href="{{.Href}}">{{.HTML}}</a>{{else}}<div>{{.HTML}}</div>{{end}}{{end}}</pre>{{end}}
{{with .Row}}<main>
<h1>{{.Name}}</h1><pre>{{.Tag}}</pre>
<dl>{{range .Fields}}<dt>{{.K}}</dt><dd>{{.V}}</dd>{{end}}</dl>
{{if .Link}}<p><a class="b" href="{{.Link}}">Open on GitHub</a></p>{{end}}
{{if .CanSend}}<form method="post" action="/do" style="display:block">
<input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{.Key}}"><input type="hidden" name="a" value="send">
<textarea name="text" placeholder="Message to this session"></textarea><button class="go">Send</button></form>{{end}}
{{range .Actions}}<form method="post" action="/do"><input type="hidden" name="token" value="{{$.Token}}"><input type="hidden" name="k" value="{{$.Row.Key}}"><input type="hidden" name="a" value="{{.A}}"><input type="hidden" name="key" value="{{.Key}}"><button>{{.Label}}</button></form>{{end}}
{{if .Last}}<dl><dt>Claude's last message</dt></dl><div class="box"><pre>{{.Last}}</pre></div>{{end}}
{{if .Screen}}<dl><dt>Its screen now</dt></dl><div class="box"><pre>{{.Screen}}</pre></div>{{end}}
</main>{{end}}
</body></html>`))

type phoneTab struct {
	ID, Name string
	On       bool
}

type phoneLine struct {
	HTML template.HTML
	Href string
}

type phoneField struct{ K, V string }

type phoneAction struct{ A, Key, Label string }

type phoneRow struct {
	Name, Key, Tag, Link, Last, Screen string
	Fields                             []phoneField
	Actions                            []phoneAction
	CanSend                            bool
}

type phoneData struct {
	Title, Token, Note string
	CSS                template.CSS
	Refresh            int
	Tabs               []phoneTab
	Lines              []phoneLine
	Row                *phoneRow
}

func (s *server) data(title, view string) phoneData {
	d := phoneData{Title: title, Token: s.token, CSS: template.CSS(phoneCSS)}
	for _, v := range phoneViews {
		d.Tabs = append(d.Tabs, phoneTab{ID: v[0], Name: v[1], On: v[0] == view && title == "ws"})
	}
	return d
}

// list is a view of the list, each row a link to its page.
func (s *server) list(rw http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/" {
		http.NotFound(rw, req)
		return
	}
	view := "inbox"
	if req.URL.Query().Has("v") {
		view = req.URL.Query().Get("v")
	}
	if !slices.ContainsFunc(phoneViews, func(v [2]string) bool { return v[0] == view }) {
		view = "inbox"
	}
	now := time.Now()
	rs, views, warn := s.rows(now)
	// As wide as a phone held upright shows in the list's type.
	sc := screen{now: now, colour: true, width: 52, view: view, views: views, all: req.URL.Query().Has("all")}
	switch view {
	case "projects":
		rs = projectRowsOf(views, rs, sc.all)
	case "recents":
		st, _ := loadState(s.w.statePath)
		rs, sc.recent = recentRows(rs, st.Opened)
	case "reminders":
		rs = reminderRows(rs)
	case "accounts":
		sc.accounts = accounts{home: s.home, whois: tokenOwner}.list(10 * time.Minute)
		rs = accountRowsOf(sc.accounts)
	case "":
		sc.projects = projectTable(views, sc)
	}
	lines, rowOf := sc.layout(rs, warn)
	d := s.data("ws", view)
	d.Refresh = 10
	d.Note = req.URL.Query().Get("note")
	for i, l := range lines {
		pl := phoneLine{HTML: ansiHTML(l)}
		if j := rowOf[i]; j >= 0 && j < len(rs) && rs[j].Kind != "account" {
			pl.Href = "/row?k=" + url.QueryEscape(rowKey(rs[j]))
		}
		d.Lines = append(d.Lines, pl)
	}
	_ = phonePage.Execute(rw, d)
}

// find is the row with this key, or this name (as a notification gives it).
func find(rs []row, key string) (row, bool) {
	for _, r := range rs {
		if rowKey(r) == key {
			return r, true
		}
	}
	for _, r := range rs {
		if r.Name() == key && r.Parent == "" {
			return r, true
		}
	}
	for _, r := range rs {
		if r.Name() == key {
			return r, true
		}
	}
	return row{}, false
}

// rowPage is one row: where it stands, what its session last said and
// shows, and what can be done to it from here.
func (s *server) rowPage(rw http.ResponseWriter, req *http.Request) {
	now := time.Now()
	rs, _, _ := s.rows(now)
	r, ok := find(rs, req.URL.Query().Get("k"))
	if !ok {
		http.Redirect(rw, req, "/?note="+url.QueryEscape("That row is no longer on the list."), http.StatusSeeOther)
		return
	}
	d := s.data(r.Name(), "")
	d.Note = req.URL.Query().Get("note")
	p := &phoneRow{Name: r.Name(), Key: rowKey(r), Tag: plainTag(tag(r, kidsOf(rs, r))), Link: r.URL, Last: r.LastText}
	add := func(k, v string) {
		if v != "" {
			p.Fields = append(p.Fields, phoneField{k, v})
		}
	}
	add("Waiting", ago(now.Sub(r.since())))
	add("Why", why(r, kidsOf(rs, r)))
	add("Its next step for you", r.NextStep)
	add("Title", r.Title)
	add("Project", r.Project)
	add("Reviews", r.ReviewOf)
	add("Woken for", r.Woken)
	add("ws sees", r.Note)
	if r.Workspace != "" {
		evs := loadPRWatch(s.w.root).Log[r.Workspace]
		for i := len(evs) - 1; i >= 0 && i >= len(evs)-3; i-- {
			add("PR change", fmt.Sprintf("%s ago: %s %s", ago(now.Sub(evs[i].At)), evs[i].PR, evs[i].What))
		}
	}
	if p.Link == "" && r.ReviewOf != "" {
		if m := prRE.FindStringSubmatch(r.ReviewOf); m != nil {
			p.Link = fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
		}
	}
	if r.Sandbox != "" {
		if out, err := s.run("peek", r.Sandbox); err == nil {
			p.Screen = strings.TrimRight(out, "\n ")
		}
		switch r.State {
		case "waiting": // a question or menu: keys, not a message
			for _, k := range phoneKeys {
				p.Actions = append(p.Actions, phoneAction{"key", k, k})
			}
		default:
			p.CanSend = true
		}
	}
	if r.Kind != "account" {
		p.Actions = append(p.Actions, phoneAction{"done", "", "Done"}, phoneAction{"snooze", "", "Snooze 1h"})
	}
	if r.PR != "" || r.ReviewOf != "" {
		p.Actions = append(p.Actions, phoneAction{"review", "", "Review round"})
	}
	if r.Sandbox != "" && r.State != "waiting" {
		p.Actions = append(p.Actions, phoneAction{"next", "", "Ask for my next steps"})
	}
	d.Row = p
	_ = phonePage.Execute(rw, d)
}

// do carries out one action on a row and goes back to its page.
func (s *server) do(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(rw, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.known(req.FormValue("token")) {
		http.Error(rw, "not from the ws page", http.StatusForbidden)
		return
	}
	rs, _, _ := s.rows(time.Now())
	r, ok := find(rs, req.FormValue("k"))
	if !ok {
		http.Error(rw, "no such row", http.StatusNotFound)
		return
	}
	pr := r.PR
	if pr == "" {
		pr = r.ReviewOf
	}
	var out string
	var err error
	note := ""
	back := "/row?k=" + url.QueryEscape(rowKey(r))
	switch a := req.FormValue("a"); {
	case a == "send" && r.Sandbox != "":
		text := strings.TrimSpace(req.FormValue("text"))
		if text == "" {
			note = "Nothing to send."
			break
		}
		// As one line: a line break would submit the message early.
		out, err = s.run("send", r.Sandbox, strings.Join(strings.Fields(text), " "))
		note = "Sent to " + r.Sandbox + "."
	case a == "key" && r.Sandbox != "" && slices.Contains(phoneKeys, req.FormValue("key")):
		out, err = s.run("__key", r.Sandbox, req.FormValue("key"))
		note = "Pressed " + req.FormValue("key") + "."
	case a == "done":
		out, err = s.run("done", parkedName(r))
		note, back = r.Name()+" marked done.", "/"
	case a == "snooze":
		out, err = s.run("snooze", r.Name(), "1h")
		note, back = r.Name()+" snoozed for an hour.", "/"
	case a == "review" && pr != "":
		out, err = s.run("review", pr)
		note = lastLine(out)
	case a == "next" && r.Sandbox != "":
		out, err = s.run("next", "--background", r.Sandbox)
		note = "Asked " + r.Sandbox + " for your next steps."
	default:
		http.Error(rw, "not something the page can do", http.StatusBadRequest)
		return
	}
	if err != nil {
		note = "Did not work: " + lastLine(out)
	}
	sep := "?"
	if strings.Contains(back, "?") {
		sep = "&"
	}
	http.Redirect(rw, req, back+sep+"note="+url.QueryEscape(note), http.StatusSeeOther)
}

// parkedName is the name `ws done` takes for a row.
func parkedName(r row) string {
	if r.Kind == "reminder" {
		return r.Name()
	}
	return parkedKey(r)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// phoneCookie holds the token in a browser that has opened the login link.
const phoneCookie = "ws"

func (s *server) known(tok string) bool {
	return subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) == 1
}

// handler serves the pages to a browser that holds the token, and to no
// one else: every program on this machine can reach the port, the sandboxed
// sessions among them, and they are not to read each other's screens here.
// A browser gets the token by opening the link `ws phone` shows, once.
func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.list)
	mux.HandleFunc("/row", s.rowPage)
	// Added to a phone's home screen, the pages open as an app of their
	// own, which on iOS does not share the browser's cookies. So the app
	// starts at the login link and signs itself in each time. The manifest
	// carries the token, and like every page is only given to a browser
	// that already holds it.
	mux.HandleFunc("/manifest.json", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/manifest+json")
		_ = json.NewEncoder(rw).Encode(map[string]string{
			"name": "ws", "short_name": "ws", "display": "standalone",
			"start_url": "/login?t=" + s.token, "background_color": "#1d2021", "theme_color": "#1d2021",
		})
	})
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/do": // checks the token it is sent itself
			s.do(rw, req)
		case req.URL.Path == "/login":
			if !s.known(req.URL.Query().Get("t")) {
				http.Error(rw, "That link is not valid. Run `ws phone` for the current one.", http.StatusForbidden)
				return
			}
			http.SetCookie(rw, &http.Cookie{Name: phoneCookie, Value: s.token, Path: "/", MaxAge: 400 * 24 * 3600,
				Secure: req.TLS != nil, HttpOnly: true, SameSite: http.SameSiteLaxMode})
			http.Redirect(rw, req, "/", http.StatusSeeOther)
		default:
			if c, err := req.Cookie(phoneCookie); err != nil || !s.known(c.Value) {
				http.Error(rw, "Not signed in. On the computer, run `ws phone` and open the link it shows on this device.", http.StatusForbidden)
				return
			}
			mux.ServeHTTP(rw, req)
		}
	})
}

// certLoader hands out a certificate from files, read again whenever they
// change: Let's Encrypt renews it every couple of months, and the pages
// must not need a restart for that.
func certLoader(certFile, keyFile string) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	var mu sync.Mutex
	var cert *tls.Certificate
	var stamp time.Time
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		fi, err := os.Stat(certFile)
		if err != nil {
			return nil, err
		}
		if cert == nil || fi.ModTime().After(stamp) {
			c, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				if cert != nil { // mid-renewal: keep serving the one in hand
					return cert, nil
				}
				return nil, err
			}
			cert, stamp = &c, fi.ModTime()
		}
		return cert, nil
	}
}

// serve runs the pages until it fails: over HTTPS when the settings name a
// certificate, as when the phone reaches them directly; otherwise plainly,
// on this machine only, for something else to publish.
func serve(w world, home, addr string) error {
	tok, err := phoneToken(w.statePath)
	if err != nil {
		return err
	}
	self, err := exec.LookPath("ws")
	if err != nil {
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	s := &server{w: w, home: home, token: tok, run: func(args ...string) (string, error) {
		out, err := exec.Command(self, args...).CombinedOutput()
		return string(out), err
	}}
	srv := &http.Server{Addr: addr, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	if cfg := loadConfig().Phone; cfg.Cert != "" && cfg.Key != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certLoader(cfg.Cert, cfg.Key)}
		fmt.Fprintf(os.Stderr, "ws serve: listening on https://%s\n", addr)
		return srv.ListenAndServeTLS("", "")
	}
	fmt.Fprintf(os.Stderr, "ws serve: listening on http://%s\n", addr)
	return srv.ListenAndServe()
}
