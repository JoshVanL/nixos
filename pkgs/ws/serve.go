package main

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// `ws serve` is the list as web pages sized for a phone: the same views as
// the terminal, a page per row with what its session last said and shows,
// and a box to send it a message. It listens on this machine only; Tailscale
// publishes it to the user's own devices (modules/networking/ws-phone.nix),
// and that is the login. What it can do is talk to sessions and tidy the
// list, and switch the live Claude account. Stopping sandboxes stays at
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

// phoneViews are the views the page offers, as screen.view and its title,
// in the order of the tab bar: where the work is first. The control Claude
// has its tab after Projects, and the dev window the last (server.data).
var phoneViews = [][2]string{{"inbox", "Inbox"}, {"projects", "Projects"}, {"working", "Working"}, {"intake", "Intake"}, {"progress", "Progress"}, {"reminders", "Reminders"}, {"recents", "Recents"}, {"tree", "Grouped"}, {"", "Urgency"}, {"accounts", "Accounts"}}

// phoneKeys are the keys the page may press in a session that shows a
// question or a menu.
var phoneKeys = []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "Enter", "Escape", "Up", "Down"}

type server struct {
	w     world
	home  string
	token string
	// run executes a ws command and returns what it printed; replaced in
	// tests.
	run func(args ...string) (string, error)
	// Pull requests being handed to a session from the page ("Review
	// round"), and how the last hand-over of each went: by pull request,
	// a handover.
	reviewing sync.Map
	// Held while a page posts or pushes, or shows what it would.
	acting sync.Mutex
}

// handover is a "Review round" started from the page.
type handover struct {
	At   time.Time
	Done bool
	Said string // what ws review answered
	Err  string // why it did not work
}

// text is how a hand-over stands, for the row's page; "" once it is old.
func (h handover) text(now time.Time) string {
	switch {
	case !h.Done && now.Sub(h.At) < 10*time.Minute:
		return "being handed to a session (started " + ago(now.Sub(h.At)) + " ago)"
	case !h.Done:
		return "handing it to a session has not finished after " + ago(now.Sub(h.At)) + ": look at the desk"
	case now.Sub(h.At) > 30*time.Minute:
		return ""
	case h.Err != "":
		return "did not work: " + h.Err
	case h.Said != "":
		return h.Said
	}
	return "handed to its session"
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

type phoneTab struct {
	ID, Name, Href string
	On             bool
}

// phonePill is a piece of a row's tag, with its colour's class.
type phonePill struct{ Text, Class string }

// phoneLine is a line of the list: a row as a card, a heading, or a line
// of text (Mono for the views that are tables, such as the accounts).
type phoneLine struct {
	HTML             template.HTML
	Card, Head, Mono bool
	// A card:
	Href, Name, Age, Why, Level string
	Indent                      bool // a row under its project
	Segs                        []phonePill
}

// phoneProject is the head of a project's own page: what it is for, where
// it stands, and a box to write to its manager.
type phoneProject struct {
	Name, Goal string
	Segs       []phonePill
	Key        string // the manager's row, to send it a message
	Manager    string // its sandbox, "" when it has no session running
}

type phoneField struct {
	K string
	V template.HTML // with its links made tappable
}

type phoneAction struct{ A, Key, Label string }

type phoneRow struct {
	Name, Key, Link, Last string
	Screen                template.HTML
	LastHTML              template.HTML
	Brief                 template.HTML // what its session says it staged (brief.go)
	Segs                  []phonePill
	Fields                []phoneField
	Actions               []phoneAction
	Keys                  []string // to press, when it shows a question
	// The menu its screen shows, each option a button (answer.go), and
	// the name of that menu, sent back with the answer.
	Options []option
	Menu    string
	CanSend bool
	// The user's step for it, what the phone says to do about it, and
	// whether that waits for the desk.
	Step, StepNote string
	// For a task: whose it is. For a manager: its tasks, as cards.
	TaskNote string
	Tasks    []phoneLine
	AtDesk   bool
	// Where what it staged is shown and confirmed, and what the way there says.
	ActHref, ActLabel string
}

// pills is a row's tag as coloured pills.
func pills(segs []seg) []phonePill {
	class := map[string]string{red: "r", yellow: "y", green: "g", blue: "b", magenta: "m", dim: "d"}
	var out []phonePill
	for _, sg := range segs {
		if sg.text != "" {
			out = append(out, phonePill{sg.text, class[sg.colour]})
		}
	}
	return out
}

var ansiStrip = regexp.MustCompile("\x1b\\[[0-9;]*m")

type phoneData struct {
	Title, Token, Note string
	IsList             bool
	JS                 template.JS
	Control            string // the control Claude's row, for its link
	Dev                string // the dev window's row, when this machine has one
	PushKey            string // on the list: the key a browser subscribes to notifications with
	Bad                bool   // the note says something did not work
	At                 string // when the page was made
	CSS                template.CSS
	StartControl       bool // the control Claude is not running: offer to start it
	Tabs               []phoneTab
	Lines              []phoneLine
	Row                *phoneRow
	Project            *phoneProject
	Intake             *phoneIntake // the intake list, in place of rows
	Act                *phoneAct    // what there is to post or push for a row, each with its buttons
	// The look (phonelook.go): the page's classes and the colour of the
	// browser's bar, the pages under More, and the animals of an empty Inbox.
	Class, ThemeColor string
	More              []phoneTab
	Zoo               template.JS
	ZooStill          string
	// On the Accounts page: the accounts that are not the live login,
	// each with a button that makes it so.
	Accounts []string
}

func (s *server) data(title, view string) phoneData {
	d := phoneData{Title: title, Token: s.token, Control: controlName, CSS: template.CSS(phoneCSS), JS: template.JS(phoneJS), At: time.Now().Format("15:04:05")}
	if loadConfig().Dev.Dir != "" {
		d.Dev = devName
	}
	for i, v := range phoneViews {
		d.Tabs = append(d.Tabs, phoneTab{ID: v[0], Name: v[1], Href: "/?v=" + v[0], On: v[0] == view && title == "ws"})
		if i == 1 { // after Inbox and Projects: the one to talk to about all of it
			d.Tabs = append(d.Tabs, phoneTab{Name: "Control", Href: "/row?k=" + controlName, On: title == controlName})
		}
	}
	if d.Dev != "" {
		d.Tabs = append(d.Tabs, phoneTab{Name: "Dev", Href: "/row?k=" + devName, On: title == devName})
	}
	// The look, by the keys set for it; with none, as it was.
	look := loadConfig().Phone
	class, css, bar := phoneLook(look)
	d.Class, d.ThemeColor = class, bar
	if css != "" {
		d.CSS = template.CSS(phoneCSS + css)
	}
	if look.BottomBar {
		d.Tabs, d.More = bottomTabs(d.Tabs, view == "more")
		if view != "more" {
			d.More = nil
		}
	}
	return d
}

// list is a view of the list, each row a link to its page.
func (s *server) list(rw http.ResponseWriter, req *http.Request) {
	var switchTo []string // on the Accounts page: the accounts that are not live
	if req.URL.Path != "/" {
		http.NotFound(rw, req)
		return
	}
	view := "inbox"
	if req.URL.Query().Has("v") {
		view = req.URL.Query().Get("v")
	}
	// The pages the bar at the foot has no room for (phonelook.go).
	if view == "more" && loadConfig().Phone.BottomBar {
		_ = phonePage.Execute(rw, s.data("ws", "more"))
		return
	}
	if !slices.ContainsFunc(phoneViews, func(v [2]string) bool { return v[0] == view }) {
		view = "inbox"
	}
	now := time.Now()
	if view == "intake" {
		s.intake(rw, req, now)
		return
	}
	rs, views, warn := s.rows(now)
	// As wide as a phone held upright shows in the list's type.
	sc := screen{now: now, colour: true, width: 52, view: view, views: views, all: req.URL.Query().Has("all"), progress: progressOf(s.w.statePath, now), root: s.w.root, phone: true}
	sc.groups = loadConfig().Inbox.Groups
	// One project from the inside (?p=): its manager, tasks and pull
	// requests, as the terminal's Projects tab shows on Enter.
	var inside *phoneProject
	if p := req.URL.Query().Get("p"); view == "projects" && slices.ContainsFunc(views, func(v projectView) bool { return v.Name == p }) {
		inside = &phoneProject{Name: p}
	}
	switch view {
	case "projects":
		if inside != nil {
			sc.project = inside.Name
			rs = slices.DeleteFunc(slices.Clone(rs), func(r row) bool { return partOf(r, inside.Name) == 0 })
			slices.SortStableFunc(rs, func(a, b row) int { return partOf(a, inside.Name) - partOf(b, inside.Name) })
			lead := row{Project: inside.Name}
			if i := slices.IndexFunc(rs, func(r row) bool { return partOf(r, inside.Name) == 1 }); i >= 0 {
				lead = rs[i]
				inside.Key = rowKey(lead)
				if lead.State != "waiting" { // a question takes keys, on its own page
					inside.Manager = lead.Sandbox
				}
			}
			inside.Segs = pills(projectTag(lead, views))
			for _, v := range views {
				if v.Name == inside.Name {
					inside.Goal = v.Goal
				}
			}
			break
		}
		rs = projectRowsOf(views, rs, sc.all)
	case "recents":
		st, _ := loadState(s.w.statePath)
		rs, sc.recent = recentRows(rs, st.Opened)
	case "working":
		rs = workingOf(rs)
	case "reminders":
		rs = reminderRows(rs)
	case "accounts":
		sc.accounts = accounts{home: s.home, whois: tokenOwner}.list(usageEvery)
		rs = accountRowsOf(sc.accounts)
		for _, a := range sc.accounts {
			if !a.Live && a.Name != "" {
				switchTo = append(switchTo, a.Name)
			}
		}
	case "":
		sc.projects = projectTable(views, sc)
	}
	lines, rowOf := sc.layout(rs, warn)
	d := s.data("ws", view)
	if _, priv, err := loadPush(s.w.statePath); err == nil {
		d.PushKey = vapidPublic(priv)
	}
	d.Note = req.URL.Query().Get("note")
	d.Bad = req.URL.Query().Has("bad")
	d.Accounts = switchTo
	d.IsList = true
	d.Project = inside
	// The terminal's layout gives the order and the headings; each row is
	// drawn as a card, once, however many lines it took there.
	drawn := map[int]bool{}
	for i, l := range lines {
		j := rowOf[i]
		plain := ansiStrip.ReplaceAllString(l, "")
		switch {
		case view == "accounts", view == "progress": // tables of bars: as the terminal shows them
			d.Lines = append(d.Lines, phoneLine{HTML: ansiHTML(l), Mono: true})
		case j >= 0 && j < len(rs):
			if drawn[j] {
				continue
			}
			drawn[j] = true
			r := rs[j]
			kids := kidsOf(rs, r)
			indent := strings.HasPrefix(plain, "  ")
			// What each view says of a row, as the terminal's does.
			name, segs, since := r.Name(), tag(r, kids), r.since()
			reason := why(r, kids)
			href := "/row?k=" + url.QueryEscape(rowKey(r))
			// The project its work is part of, where the view does not
			// say so already.
			project := projectFor(r, kids)
			switch {
			case inside != nil:
			case view == "inbox":
				// As the terminal's Inbox: the step first, then a few words.
				// Only that pill: the rest is on the row's own page.
				step, colour := stepOf(r, kids, s.w.root), yellow
				if deskOnly(step) {
					colour = dim
				}
				segs = []seg{{step, colour}}
				if project != "" {
					segs = append([]seg{{project, magenta}}, segs...)
				}
				reason = gist(r, kids)
				// In groups: why it is there, before what it says.
				if sc.groups {
					_, gw, detail := inboxGroup(r, kids, step, false, now)
					reason = groupWhy(groupWhy(gw, detail), reason)
				}
			case view == "projects":
				// Into the project: its manager's own page is in there.
				segs = projectTag(r, views)
				href = "/?v=projects&p=" + url.QueryEscape(r.Project)
			case view == "reminders":
				segs = reminderTag(r, now)
			case view == "recents" && j < len(sc.recent):
				since = sc.recent[j].At
				if sc.recent[j].Opened {
					segs = append(segs, seg{"you opened it", dim})
				}
			case view == "tree" && indent && r.Project != "" && r.Kind != "github":
				name = "session" // under its project's heading, which names it
				own := r
				own.WavesTotal = 0
				segs = tag(own, nil)
			case view == "tree" && indent: // under its project's heading
			case project != "":
				segs = append([]seg{{project, magenta}}, segs...)
			}
			age := ago(now.Sub(since))
			if left := since.Sub(now); r.Kind == "reminder" && left > 0 {
				age = until(left)
			}
			d.Lines = append(d.Lines, phoneLine{Card: true, Href: href,
				Name: name, Age: age, Why: reason, Level: r.Level, Segs: pills(segs), Indent: indent})
		case strings.TrimSpace(plain) == "":
		case inside != nil && strings.HasPrefix(plain, inside.Name): // its name and goal: the page's own head
		case plain == strings.ToUpper(plain) && !strings.ContainsAny(plain, "·%"): // NEEDS YOU, REVIEWS, ...
			d.Lines = append(d.Lines, phoneLine{HTML: ansiHTML(strings.TrimSpace(l)), Head: true})
		default:
			d.Lines = append(d.Lines, phoneLine{HTML: ansiHTML(strings.TrimSpace(l))})
		}
	}
	// An empty Inbox, with the animals of the terminal's (phonelook.go).
	if view == "inbox" && inside == nil && loadConfig().Phone.Animals && !slices.ContainsFunc(d.Lines, func(l phoneLine) bool { return l.Card }) {
		frames, still := zooFrames(44, zooSeed())
		d.Zoo, d.ZooStill = zooJS(frames), still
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
	if !ok && req.URL.Query().Get("k") == controlName {
		// Not running: a button starts it. Never the opening of the page,
		// which any link from elsewhere could cause.
		d := s.data(controlName, "")
		d.Note, d.StartControl = req.URL.Query().Get("note"), true
		d.Bad = strings.HasPrefix(d.Note, "Did not work")
		_ = phonePage.Execute(rw, d)
		return
	}
	if !ok && req.URL.Query().Get("k") == devName {
		// Started at the desk only: it works on the machine itself.
		http.Redirect(rw, req, "/?note="+url.QueryEscape("The dev window is not running. Start it at the desk: ws dev"), http.StatusSeeOther)
		return
	}
	if !ok {
		http.Redirect(rw, req, "/?note="+url.QueryEscape("That row is no longer on the list."), http.StatusSeeOther)
		return
	}
	d := s.data(r.Name(), "")
	d.Note = req.URL.Query().Get("note")
	p := &phoneRow{Name: r.Name(), Key: rowKey(r), Segs: pills(tag(r, kidsOf(rs, r))), Link: r.URL, Last: r.LastText, LastHTML: mdLite(r.LastText)}
	add := func(k, v string) {
		if v != "" {
			p.Fields = append(p.Fields, phoneField{k, linked(v)})
		}
	}
	add("Waiting", ago(now.Sub(r.since())))
	add("Why", why(r, kidsOf(rs, r)))
	add("Its next step for you", r.NextStep)
	// What it staged, as its session rated and described it.
	staged := stepOf(r, kidsOf(rs, r), s.w.root)
	if risk, _ := stagedBy(r, kidsOf(rs, r), staged); risk != "" {
		add("Risk", risk+" (as its session rated it)")
	}
	if v := verdictFor(s.w.root, r, kidsOf(rs, r)); v != "" {
		add("Verifier", v)
	}
	if b := briefOf(s.w.root, r, kidsOf(rs, r), staged); b != "" {
		p.Brief = mdLite(b)
	}
	add("Title", r.Title)
	// The project its work is part of, as a way to that project's page.
	project := projectFor(r, kidsOf(rs, r))
	hasTasks := func(name string) bool {
		return name != "" && slices.ContainsFunc(rs, func(t row) bool { return t.TaskOf == name })
	}
	if project != "" {
		p.Fields = append(p.Fields, phoneField{"Project", template.HTML(`<a style="text-decoration:underline" href="/?v=projects&amp;p=` +
			url.QueryEscape(project) + `">` + html.EscapeString(project) + `</a>`)})
	}
	if r.TaskOf != "" {
		p.TaskNote = "A task of " + r.TaskOf + ". Its manager directs it; what you write here goes straight to this task."
	}
	// A manager's page lists its tasks.
	if r.Kind != "github" && r.Project != "" && r.Project == r.Workspace {
		for _, t := range rs {
			if t.TaskOf != r.Project {
				continue
			}
			tk := kidsOf(rs, t)
			p.Tasks = append(p.Tasks, phoneLine{Card: true, Href: "/row?k=" + url.QueryEscape(rowKey(t)), Name: t.Name(),
				Age: ago(now.Sub(t.since())), Why: why(t, tk), Level: t.Level, Segs: pills(tag(t, tk))})
		}
	}
	add("Reviews", r.ReviewOf)
	for _, pr := range []string{r.PR, r.ReviewOf, r.SaidPR} {
		if v, ok := s.reviewing.Load(pr); ok && pr != "" {
			add("Review round", v.(handover).text(now))
			break
		}
	}
	add("Woken for", r.Woken)
	add("ws sees", r.Note)
	if r.Workspace != "" {
		evs := loadPRWatch(s.w.root).Log[r.Workspace]
		for i := len(evs) - 1; i >= 0 && i >= len(evs)-3; i-- {
			add("PR change", fmt.Sprintf("%s ago: %s %s", ago(now.Sub(evs[i].At)), evs[i].PR, evs[i].What))
		}
	}
	// The pull request it reviews, or the one its session named: where
	// "Open on GitHub" goes for a session's row.
	for _, pr := range []string{r.ReviewOf, r.SaidPR} {
		if m := prRE.FindStringSubmatch(pr); p.Link == "" && m != nil {
			p.Link = fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
		}
	}
	// Its step, and what to do about it from here.
	if needsUser(r.Level) && r.Kind != "reminder" {
		step := stepOf(r, kidsOf(rs, r), s.w.root)
		p.Step, p.StepNote, p.AtDesk = step, phoneStep(step, target(r)), deskOnly(step)
		if s.actCommand(rs, r) != nil {
			p.ActHref = "/act?k=" + url.QueryEscape(rowKey(r))
			p.ActLabel = map[string]string{"post": "See it and post", "push": "See it, commit and push", "read": "Read the design and agree"}[step]
			p.AtDesk = false
		}
	}
	// Its screen and its keys: its own session's, or for a pull request
	// whose review shows a menu, that session's (answer.go).
	sandbox, state := r.Sandbox, r.State
	if menus := loadConfig().Inbox.AnswerMenus; menus && sandbox == "" && r.OptionsOf != "" {
		sandbox, state = r.OptionsOf, "waiting"
	} else if !menus {
		r.Options = nil
	}
	if sandbox != "" {
		// With what scrolled off above it: the box scrolls.
		if out, err := s.run("peek", "--back", strconv.Itoa(phoneBack), sandbox); err == nil {
			p.Screen = linked(strings.TrimRight(out, "\n "))
		}
		switch state {
		case "waiting": // a question or menu: keys, not a message
			p.Keys = phoneKeys
			if opts := pickable(r.Options); len(opts) > 0 && r.OptionsOf != "" {
				p.Options, p.Menu = opts, optionsHash(r.Options)
			}
		default:
			p.CanSend = true
		}
	}
	if r.Kind != "account" {
		p.Actions = append(p.Actions, phoneAction{"done", "", "Done"}, phoneAction{"snooze", "", "Snooze 1h"})
		// What comes first, for the row or on a project's row the project.
		for _, l := range priLevels {
			if l != r.Pri || !r.PriSet {
				p.Actions = append(p.Actions, phoneAction{"pri-" + l, "", strings.ToUpper(l[:1]) + l[1:]})
			}
		}
		if r.PriSet {
			p.Actions = append(p.Actions, phoneAction{"pri-auto", "", "Priority: leave to ws"})
		}
		if r.Waits {
			p.Actions = append(p.Actions, phoneAction{"unwait", "", "Mine again"})
		} else if needsUser(r.Level) {
			p.Actions = append(p.Actions, phoneAction{"wait", "", "Wait for GitHub"})
		}
	}
	if r.PR != "" || r.ReviewOf != "" {
		// A project with tasks hands the round out itself (ws review).
		label := "Review round"
		if hasTasks(project) {
			label = "Ask its manager for a review round"
		}
		p.Actions = append(p.Actions, phoneAction{"review", "", label})
	}
	if r.Sandbox != "" && r.State != "waiting" {
		p.Actions = append(p.Actions, phoneAction{"next", "", "Ask for my next steps"})
	}
	d.Bad = strings.HasPrefix(d.Note, "Did not work")
	d.Row = p
	// A session's page carries its screen with what scrolled off, and is
	// fetched anew every few seconds: packed, it is a tenth of the size.
	writePacked(rw, req, func(out io.Writer) { _ = phonePage.Execute(out, d) })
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
	// The list pulled down: GitHub is asked now, not at the watcher's
	// next minute.
	if req.FormValue("a") == "refresh" {
		res := map[string]any{"note": "Refreshed.", "bad": false}
		if out, err := s.run("--refresh", "-1"); err != nil {
			res = map[string]any{"note": "Did not work: " + lastLine(out), "bad": true}
		}
		if req.Header.Get("X-WS") != "" {
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(res)
			return
		}
		http.Redirect(rw, req, "/?note="+url.QueryEscape(res["note"].(string)), http.StatusSeeOther)
		return
	}
	// The live Claude account, from the Accounts page: only to an account
	// ws knows, by its name as ws lists it.
	if req.FormValue("a") == "account" {
		name := req.FormValue("name")
		note, bad := name+" is the live login now: new sessions use it at once, running ones at their next request.", false
		known := slices.ContainsFunc(accounts{home: s.home, whois: tokenOwner}.list(usageEvery), func(a account) bool { return name != "" && a.Name == name && !a.Live })
		if !known {
			note, bad = "There is no such account.", true
		} else if out, err := s.run("account", "use", name); err != nil {
			note, bad = "Did not work: "+lastLine(out), true
		}
		q := "/?v=accounts&note=" + url.QueryEscape(note)
		if bad {
			q += "&bad=1"
		}
		if req.Header.Get("X-WS") != "" {
			// Done: the page is drawn again, with the note. Not done: the
			// reason stays where it is read.
			res := map[string]any{"note": note, "bad": bad}
			if !bad {
				res["back"] = q
			}
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(res)
			return
		}
		http.Redirect(rw, req, q, http.StatusSeeOther)
		return
	}
	if a := req.FormValue("a"); strings.HasPrefix(a, "intake-") {
		s.intakeDo(rw, req, strings.TrimPrefix(a, "intake-"))
		return
	}
	rs, _, _ := s.rows(time.Now())
	r, ok := find(rs, req.FormValue("k"))
	if !ok && req.FormValue("a") == "control" {
		// The control Claude has no row until it runs: start it, and have
		// the page look again once it has had time to come up.
		res := map[string]any{"note": "Starting the control Claude…", "bad": false, "reload": 5}
		if out, err := s.run("__control"); err != nil {
			res = map[string]any{"note": "Did not work: " + lastLine(out), "bad": true}
		}
		if req.Header.Get("X-WS") != "" {
			rw.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rw).Encode(res)
			return
		}
		http.Redirect(rw, req, "/row?k="+controlName+"&note="+url.QueryEscape(res["note"].(string)), http.StatusSeeOther)
		return
	}
	if !ok {
		http.Error(rw, "That row is no longer on the list.", http.StatusNotFound)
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
		note = "Sent to " + r.Sandbox + ". Its answer shows here when it has written it."
	case a == "opt":
		// An option of the menu the page showed: ws looks at the screen
		// again, and presses nothing if it is not that menu (answer.go).
		n, menu := req.FormValue("n"), req.FormValue("menu")
		if !loadConfig().Inbox.AnswerMenus || r.OptionsOf == "" || len(n) != 1 || n < "1" || n > "9" || !menuName.MatchString(menu) {
			err, out = fmt.Errorf("refused"), "There is no such menu to answer."
			break
		}
		out, err = s.run("__opt", r.OptionsOf, n, menu)
		note = "Picked " + n + "."
	case a == "key" && keysOf(r) != "" && slices.Contains(phoneKeys, req.FormValue("key")):
		out, err = s.run("__key", keysOf(r), req.FormValue("key"))
		note = "Pressed " + req.FormValue("key") + "."
	case a == "done":
		out, err = s.run("done", parkedName(r))
		note, back = r.Name()+" marked done.", "/"
	case strings.HasPrefix(a, "pri-"):
		name := r.Name()
		if r.Lead && r.Project != "" {
			name = r.Project
		}
		out, err = s.run("priority", name, strings.TrimPrefix(a, "pri-"))
		note = name + ": " + strings.TrimPrefix(a, "pri-") + "."
	case a == "wait":
		out, err = s.run("wait", r.Name())
		note, back = r.Name()+" waits for GitHub: it comes back when something happens there.", "/"
	case a == "unwait":
		out, err = s.run("wait", "--off", r.Name())
		note, back = r.Name()+" is yours to act on again.", "/"
	case a == "snooze":
		out, err = s.run("snooze", r.Name(), "1h")
		note, back = r.Name()+" snoozed for an hour.", "/"
	case a == "review" && pr != "":
		// Beside the request: for a pull request with no session yet this
		// clones a repository and starts a sandbox, far longer than a phone
		// waits for an answer. The row's page says how it went.
		if v, running := s.reviewing.Load(pr); running && !v.(handover).Done && time.Since(v.(handover).At) < 10*time.Minute {
			note = "Still handing " + pr + " to a session."
			break
		}
		s.reviewing.Store(pr, handover{At: time.Now()})
		go func() {
			out, err := s.run("review", pr)
			h := handover{At: time.Now(), Done: true, Said: lastLine(out)}
			if err != nil {
				if h.Err = whyFailed([]string{"review", pr}, out); h.Err == "" {
					h.Err = err.Error()
				}
			}
			s.reviewing.Store(pr, h)
		}()
		note = "Handing " + pr + " to a session. That can take a minute or two; this page says when it has it."
	case a == "next" && r.Sandbox != "":
		out, err = s.run("next", "--background", r.Sandbox)
		note = "Asked " + r.Sandbox + " for your next steps. Its answer shows here when it has written it."
	default:
		http.Error(rw, "not something the page can do", http.StatusBadRequest)
		return
	}
	if err != nil {
		note = "Did not work: " + whyFailed([]string{req.FormValue("a"), r.Name()}, out)
	}
	sep := "?"
	if strings.Contains(back, "?") {
		sep = "&"
	}
	// The page's own buttons ask in the background, and stay where they
	// are: they get the result to show. Anything else is sent to the page.
	if req.Header.Get("X-WS") != "" {
		rw.Header().Set("Content-Type", "application/json")
		res := map[string]any{"note": note, "bad": err != nil}
		if back == "/" { // the row left the list: nothing more to show of it
			res["back"] = back + sep + "note=" + url.QueryEscape(note)
		}
		_ = json.NewEncoder(rw).Encode(res)
		return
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

// whyFailed is the end of what a failed command printed: its last lines,
// since the very last is often only "exit status 1" and the reason stands
// above it. All of it goes to the service's log.
func whyFailed(args []string, out string) string {
	fmt.Fprintf(os.Stderr, "ws serve: ws %s failed:\n%s\n", strings.Join(args, " "), strings.TrimSpace(out))
	var lines []string
	for _, l := range strings.Split(ansiStrip.ReplaceAllString(out, ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return strings.Join(lines, " | ")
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
	mux.HandleFunc("/act", s.act)
	// Added to a phone's home screen, the pages open as an app of their
	// own, which on iOS does not share the browser's cookies. So the app
	// starts at the login link and signs itself in each time. The manifest
	// carries the token, and like every page is only given to a browser
	// that already holds it.
	// Notifications: the script that receives them, and where a browser
	// hands in its subscription once the user has allowed them.
	mux.HandleFunc("/sw.js", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "text/javascript")
		_, _ = rw.Write([]byte(pushWorker))
	})
	mux.HandleFunc("/subscribe", func(rw http.ResponseWriter, req *http.Request) {
		var sub pushSub
		if req.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(rw, req.Body, 1<<16)).Decode(&sub) != nil {
			http.Error(rw, "a subscription, by POST", http.StatusBadRequest)
			return
		}
		added, err := subscribe(s.w.statePath, sub)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		// To the device that just turned them on, so its user sees that it
		// works; not for one only handing its subscription in again.
		if _, priv, err := loadPush(s.w.statePath); added && err == nil {
			go pushTo(s.w.statePath, priv, []pushSub{sub}, loadConfig().Phone.URL, "critical",
				pushNote{Title: "ws", Body: "Notifications are on for this device.", URL: "/"})
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/manifest.json", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/manifest+json")
		_ = json.NewEncoder(rw).Encode(map[string]string{
			"name": "ws", "short_name": "ws", "display": "standalone",
			"start_url": "/login?t=" + s.token, "background_color": manifestColour(), "theme_color": manifestColour(),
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
		// Starting the control Claude may start the tmux server that holds
		// every sandbox. That must not be born as part of this service,
		// or a restart of the service would take all of them with it: it
		// is handed to the user's own service manager instead.
		if len(args) > 0 && args[0] == "__control" {
			scoped := append([]string{"--user", "--scope", "--collect", "--quiet", self}, args...)
			if out, err := exec.Command("systemd-run", scoped...).CombinedOutput(); err == nil {
				return string(out), nil
			}
		}
		// What is posted or pushed from a page: nobody is at a terminal to
		// answer git or ssh, and a page must not wait on them for long.
		if slices.Contains(args, "--script") {
			ctx, cancel := context.WithTimeout(context.Background(), scriptedFor)
			defer cancel()
			c := exec.CommandContext(ctx, self, args...)
			c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=15", "SSH_ASKPASS_REQUIRE=never")
			c.WaitDelay = 5 * time.Second
			out, err := c.CombinedOutput()
			if ctx.Err() != nil {
				err = fmt.Errorf("it took longer than %s and was stopped: nothing more was sent. A push that needs a key's touch or a passphrase is one for the desk", scriptedFor)
			}
			return string(out), err
		}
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

// phoneIntake is the intake list as the phone shows it: a box to add to
// it, and each item with what can be done with it.
type phoneIntake struct {
	Items []phoneIntakeItem
}

type phoneIntakeItem struct {
	N                    int
	Name, Age, From, URL string
	Text                 string
}

// intake is the phone's Intake tab.
func (s *server) intake(rw http.ResponseWriter, req *http.Request, now time.Time) {
	d := s.data("ws", "intake")
	d.Note = req.URL.Query().Get("note")
	d.Bad = req.URL.Query().Has("bad")
	d.Intake = &phoneIntake{}
	l, err := loadIntake(s.w.statePath)
	if err != nil {
		d.Note, d.Bad = err.Error(), true
	}
	slices.SortStableFunc(l.Items, func(a, b intakeItem) int { return int(a.At - b.At) })
	for _, it := range l.Items {
		pi := phoneIntakeItem{N: it.N, Name: intakeName(it.N), Age: ago(now.Sub(time.UnixMilli(it.At))), From: it.From, Text: it.Text}
		// Only a web address becomes a link.
		if strings.HasPrefix(it.URL, "https://") {
			pi.URL = it.URL
		}
		d.Intake.Items = append(d.Intake.Items, pi)
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	_ = phonePage.Execute(rw, d)
}

// intakeDo adds to the intake list, takes an item off it, or hands one to
// the control Claude, from the phone.
func (s *server) intakeDo(rw http.ResponseWriter, req *http.Request, what string) {
	var out, note string
	var err error
	n := strings.TrimSpace(req.FormValue("k"))
	if _, nerr := intakeNumber(n); what != "add" && nerr != nil {
		http.Error(rw, "That item is no longer on the list.", http.StatusNotFound)
		return
	}
	switch what {
	case "add":
		text := tidyIntake(req.FormValue("text"))
		if text == "" {
			http.Error(rw, "Nothing to add.", http.StatusBadRequest)
			return
		}
		out, err = s.run("intake", "add", "--from", "phone", "--", text)
		note = "Added to the intake."
	case "done":
		out, err = s.run("intake", "done", "--", n)
		note = "Off the list."
	case "give":
		out, err = s.run("intake", "give", "--", n)
		note = "Handed to the control Claude."
	default:
		http.Error(rw, "Not something the intake does.", http.StatusBadRequest)
		return
	}
	bad := err != nil
	if bad {
		note = "Did not work: " + lastLine(out)
	}
	if req.Header.Get("X-WS") != "" {
		res := map[string]any{"note": note, "bad": bad}
		if !bad {
			res["reload"] = 1
		}
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(res)
		return
	}
	back := "/?v=intake&note=" + url.QueryEscape(note)
	if bad {
		back += "&bad"
	}
	http.Redirect(rw, req, back, http.StatusSeeOther)
}

// writePacked writes a page gzipped to a browser that takes it so.
func writePacked(rw http.ResponseWriter, req *http.Request, write func(io.Writer)) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Add("Vary", "Accept-Encoding")
	if !strings.Contains(req.Header.Get("Accept-Encoding"), "gzip") {
		write(rw)
		return
	}
	rw.Header().Set("Content-Encoding", "gzip")
	z := gzip.NewWriter(rw)
	write(z)
	_ = z.Close()
}

// What is posted and pushed from the phone. The desk's commands ask about
// each thing at a terminal; here they are run scripted (script.go): once
// to show what they would ask, and again with the one answer the user
// gave on the page. Which command and for what comes from the row, never
// from the request.

type phoneAsk struct {
	ID      string
	Text    template.HTML
	Choices []choice
}

type phoneAct struct {
	Key, What string
	For       string // the pull request or workspace it is about
	Items     []phoneAsk
	Rest      template.HTML
	Result    template.HTML // what the answer just given did
	Stale     bool
}

// termHTML is a command's output as the page shows it.
func termHTML(s string) template.HTML {
	lines := strings.Split(s, "\n")
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = string(ansiHTML(l))
	}
	return template.HTML(strings.Join(out, "\n"))
}

// actCommand is the command that posts or pushes for a row, nil when its
// step is neither.
func (s *server) actCommand(rs []row, r row) []string {
	kids := kidsOf(rs, r)
	step := stepOf(r, kids, s.w.root)
	// A project's design put to the user: read and agreed to from here.
	if isDesignStep(s.w.root, loadStateOr(s.w.statePath), r, step) && plainWorkspace(r.Workspace) {
		return []string{"agree", r.Workspace}
	}
	if step == "post" || step == "push" {
		// The target is a pull request by its name, or the row's own
		// workspace: what a session wrote as its pull request is not a
		// way to another workspace.
		if cmd := doCommand(step, r, kids); len(cmd) == 2 && cmd[0] == step {
			if _, isPR := prKey(cmd[1]); isPR && prRE.MatchString(cmd[1]) || cmd[1] == r.Workspace && plainWorkspace(cmd[1]) {
				return cmd
			}
		}
		return nil
	}
	// A review made a draft on GitHub from here a while ago: submitting
	// it is still to do, though nothing is staged any more.
	if pr := stepPR("post", r, kids); pr != "" && prRE.MatchString(pr) && r.Workspace != "" && !filepath.IsAbs(r.Workspace) {
		marks, _ := filepath.Glob(filepath.Join(s.w.root, r.Workspace, "pr*review*", createdMark))
		for _, m := range marks {
			if fi, err := os.Lstat(m); err == nil && time.Since(fi.ModTime()) < draftOpen {
				return []string{"post", pr}
			}
		}
	}
	return nil
}

const (
	scriptedFor = 90 * time.Second // how long a page waits on a command that posts or pushes
	draftOpen   = 24 * time.Hour   // how long a review made a draft stays offered for submitting
)

func scriptMarkNew() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *server) act(rw http.ResponseWriter, req *http.Request) {
	// Opened from the page, not sent here by another site: showing what
	// is staged runs a command.
	if site := req.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
		http.Error(rw, "open it from the ws page", http.StatusForbidden)
		return
	}
	// One at a time: each runs git or asks GitHub.
	s.acting.Lock()
	defer s.acting.Unlock()
	post := req.Method == http.MethodPost
	if post && !s.known(req.FormValue("token")) {
		http.Error(rw, "not from the ws page", http.StatusForbidden)
		return
	}
	key := req.FormValue("k")
	rs, _, _ := s.rows(time.Now())
	r, ok := find(rs, key)
	if !ok {
		http.Redirect(rw, req, "/?note="+url.QueryEscape("That row is no longer on the list."), http.StatusSeeOther)
		return
	}
	cmd := s.actCommand(rs, r)
	if cmd == nil {
		http.Redirect(rw, req, "/row?k="+url.QueryEscape(key)+"&note="+url.QueryEscape("Nothing is left to post, push or agree to for it."), http.StatusSeeOther)
		return
	}
	d := s.data(r.Name(), "")
	a := &phoneAct{Key: key, What: cmd[0], For: cmd[1]}
	d.Act = a
	plan := func() (qs []asked, rest string, err error) {
		mark := scriptMarkNew()
		out, err := s.run(cmd[0], "--script", mark, "--", cmd[1])
		qs, rest = readScript(mark, out)
		return qs, rest, err
	}
	if post {
		id, ans := req.FormValue("id"), req.FormValue("ans")
		// Only what is on offer now: an answer to what was there before
		// is no answer to what took its place.
		before, _, _ := plan()
		at := slices.IndexFunc(before, func(q asked) bool { return q.ID == id })
		if at < 0 || !slices.ContainsFunc(before[at].Choices, func(c choice) bool { return c.A == ans }) {
			a.Stale = true
		} else {
			mark := scriptMarkNew()
			out, err := s.run(cmd[0], "--script", mark, "--answer", id+"="+ans, "--", cmd[1])
			qs, rest := readScript(mark, out)
			// What it said after that question, up to the next one.
			said := rest
			if i := slices.IndexFunc(qs, func(q asked) bool { return q.ID == id }); i >= 0 && i+1 < len(qs) {
				said = qs[i+1].Text
				// Without what stands above the next question, which is
				// shown below with its own buttons.
				if at+1 < len(before) {
					said = strings.TrimRight(strings.TrimSuffix(said, before[at+1].Text), "\n")
				}
			}
			if err != nil && strings.TrimSpace(said) == "" {
				said = "Did not work: " + lastLine(out)
			}
			a.Result = termHTML(said)
		}
	}
	qs, rest, err := plan()
	for _, q := range qs {
		a.Items = append(a.Items, phoneAsk{ID: q.ID, Text: termHTML(q.Text), Choices: q.Choices})
	}
	a.Rest = termHTML(rest)
	if err != nil && len(qs) == 0 && strings.TrimSpace(rest) == "" {
		d.Note, d.Bad = "Did not work: "+err.Error(), true
	}
	writePacked(rw, req, func(out io.Writer) { _ = phonePage.Execute(out, d) })
}
