package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Beside a comment and a project update, a draft for Linear may change
// what is there: create an issue in a linked project, replace a linked
// project's overview or summary line, move a linked issue into a linked
// project, or set a linked issue's state. The line after the link says
// which. Each is shown to the user as the change it would make, with what
// Linear holds now, and made on their yes, one at a time.

var (
	opCreate  = regexp.MustCompile(`(?i)^\s*create issue:\s*(\S.*?)\s*$`)
	opContent = regexp.MustCompile(`(?i)^\s*set (description|overview)\s*:?\s*$`)
	opSummary = regexp.MustCompile(`(?i)^\s*set summary\s*:?\s*$`)
	opMove    = regexp.MustCompile(`(?i)^\s*move to:\s*<?(https://linear\.app/[^\s<>()]+)>?\s*$`)
	opState   = regexp.MustCompile(`(?i)^\s*set state:\s*(\S.*?)\s*$`)
	opField   = regexp.MustCompile(`(?i)^\s*(state|team):\s*(\S.*?)\s*$`)
)

const (
	linearTitle   = 200 // characters an issue's title may have
	linearSummary = 255 // characters a project's summary line may have
	linearShown   = 1500
)

// noteOp reads what a draft is to do from the lines after its link, and
// returns the lines that are its text.
func noteOp(n *linearNote, body []string) []string {
	if len(body) == 0 {
		return body
	}
	first := body[0]
	switch {
	case n.To.Kind == "project" && opCreate.MatchString(first):
		n.Op, n.Title = "create", opCreate.FindStringSubmatch(first)[1]
		body = body[1:]
		for len(body) > 0 {
			m := opField.FindStringSubmatch(body[0])
			if m == nil {
				break
			}
			if strings.EqualFold(m[1], "state") {
				n.State = m[2]
			} else {
				n.Team = strings.ToUpper(m[2])
			}
			body = body[1:]
		}
	case n.To.Kind == "project" && opContent.MatchString(first):
		n.Op, body = "content", body[1:]
	case n.To.Kind == "project" && opSummary.MatchString(first):
		n.Op, body = "summary", body[1:]
	case n.To.Kind == "issue" && opMove.MatchString(first):
		if t, ok := linearRef(opMove.FindStringSubmatch(first)[1]); ok && t.Kind == "project" {
			n.Op, n.MoveTo, body = "move", t, body[1:]
		}
	case n.To.Kind == "issue" && opState.MatchString(first):
		n.Op, n.State, body = "state", opState.FindStringSubmatch(first)[1], body[1:]
	}
	return body
}

// opRefusal is why a draft that changes something is not offered, "" when
// it is.
func (n linearNote) opRefusal(ws string, allowed []tie, states bool) string {
	switch n.Op {
	case "create":
		if len([]rune(n.Title)) > linearTitle || unprintable(n.Title) || unprintable(n.State+n.Team) {
			return fmt.Sprintf("the title is longer than %d characters, or holds characters that do not show", linearTitle)
		}
	case "content":
		if n.Body == "" {
			return "it sets a description and gives no text"
		}
	case "summary":
		if n.Body == "" || strings.Contains(n.Body, "\n") || len([]rune(n.Body)) > linearSummary {
			return fmt.Sprintf("a summary is one line of at most %d characters", linearSummary)
		}
	case "move":
		if !slices.ContainsFunc(allowed, n.MoveTo.same) {
			return fmt.Sprintf("the project it moves the issue to is not linked to %s or its project: ws link %s %s", ws, ws, n.MoveTo.URL)
		}
	case "state":
		if !states {
			return "it sets an issue's state, which is turned off (sources.linear.states): Linear's own link to GitHub moves issues when their pull requests merge"
		}
		if unprintable(n.State) || len([]rune(n.State)) > 60 {
			return "the state's name is not one"
		}
	}
	return ""
}

type linearProject struct {
	ID, Name, URL, Description, Content string
	Teams                               struct {
		Nodes []linearTeam `json:"nodes"`
	} `json:"teams"`
}

type linearTeam struct{ ID, Key, Name string }

type linearState struct{ ID, Name, Type string }

type linearIssue struct {
	ID, Identifier, Title, URL string
	State                      *linearState
	Team                       *linearTeam
	Project                    *struct{ ID, Name string }
}

const (
	linearProjectDetail = `query Detail($id: String!) { project(id: $id) { id name url description content teams { nodes { id key name } } } }`
	linearIssueDetail   = `query Detail($id: String!) { issue(id: $id) { id identifier title url state { id name type } team { id key name } project { id name } } }`
	linearTeamStates    = `query States($id: String!) { team(id: $id) { states { nodes { id name type } } } }`
	linearViewer        = `query Me { viewer { id } }`
	linearIssueCreate   = `mutation Create($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { id identifier title url } } }`
	linearIssueUpdate   = `mutation Change($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { url } } }`
	linearProjectEdit   = `mutation Change($id: String!, $input: ProjectUpdateInput!) { projectUpdate(id: $id, input: $input) { success project { url } } }`
)

func readProject(ctx context.Context, api, key string, t tie) (linearProject, error) {
	return seen("project "+t.key(), func() (linearProject, error) { return askProject(ctx, api, key, t) })
}

func askProject(ctx context.Context, api, key string, t tie) (linearProject, error) {
	var got struct {
		Data struct {
			Project linearProject `json:"project"`
		} `json:"data"`
	}
	if _, err := linearAsk(ctx, api, key, linearProjectDetail, map[string]any{"id": t.ID}, &got); err != nil {
		return linearProject{}, err
	}
	p := got.Data.Project
	if r, ok := linearRef(p.URL); linearID(p.ID) == "" || !ok || !r.same(t) {
		return linearProject{}, fmt.Errorf("Linear did not answer with %s: it is gone, or this key may not read it", t.URL)
	}
	return p, nil
}

func readIssue(ctx context.Context, api, key string, t tie) (linearIssue, error) {
	return seen("issue "+t.key(), func() (linearIssue, error) { return askIssue(ctx, api, key, t) })
}

func askIssue(ctx context.Context, api, key string, t tie) (linearIssue, error) {
	var got struct {
		Data struct {
			Issue linearIssue `json:"issue"`
		} `json:"data"`
	}
	if _, err := linearAsk(ctx, api, key, linearIssueDetail, map[string]any{"id": t.ID}, &got); err != nil {
		return linearIssue{}, err
	}
	i := got.Data.Issue
	if r, ok := linearRef(i.URL); linearID(i.ID) == "" || !ok || !r.same(t) || i.Team == nil || linearID(i.Team.ID) == "" {
		return linearIssue{}, fmt.Errorf("Linear did not answer with %s: it is gone, or this key may not read it", t.URL)
	}
	return i, nil
}

// stateOf finds a team's state by its name. One that is not there is an
// error that names those that are.
func stateOf(ctx context.Context, api, key, team, name string) (linearState, error) {
	var got struct {
		Data struct {
			Team struct {
				States struct {
					Nodes []linearState `json:"nodes"`
				} `json:"states"`
			} `json:"team"`
		} `json:"data"`
	}
	nodes, err := seen("states "+team, func() ([]linearState, error) {
		_, err := linearAsk(ctx, api, key, linearTeamStates, map[string]any{"id": team}, &got)
		return got.Data.Team.States.Nodes, err
	})
	if err != nil {
		return linearState{}, err
	}
	var names []string
	for _, s := range nodes {
		if strings.EqualFold(strings.TrimSpace(s.Name), strings.TrimSpace(name)) && linearID(s.ID) != "" {
			return s, nil
		}
		names = append(names, one(s.Name, 40))
	}
	return linearState{}, fmt.Errorf("the team has no state named %q: it has %s", one(name, 60), strings.Join(names, ", "))
}

// linearPlan is one draft worked out against what Linear holds now: what
// it would do, in words for the user, and how it is done on their yes.
type linearPlan struct {
	head  string
	label string // what the button on the phone says
	// What of Linear was shown that a yes would lose: a yes from the
	// phone holds only for this.
	seen string
	// do makes the change with the key that may write, and gives the link
	// to what was made or changed, and the issue it made, if it made one.
	do func(ctx context.Context, key, body string) (made string, added *tie, err error)
}

func was(text string) string {
	text = strings.TrimSpace(plainLines(text))
	if text == "" {
		return "    (empty)"
	}
	if r := []rune(text); len(r) > linearShown {
		text = string(r[:linearShown]) + "\n[cut here: the rest is on Linear]"
	}
	return indent(text)
}

// planLinear reads what a draft needs of Linear with the read key. Nothing
// is changed here.
func planLinear(ctx context.Context, api, key string, n linearNote, states bool) (linearPlan, error) {
	if api == "" {
		api = linearAPI
	}
	changed := func(ctx context.Context, wkey, query string, vars map[string]any, path string) (string, error) {
		var got struct {
			Data map[string]struct {
				Success bool
				Issue   *struct{ ID, Identifier, Title, URL string }
				Project *struct{ URL string }
			} `json:"data"`
		}
		if _, err := linearAsk(ctx, api, wkey, query, vars, &got); err != nil {
			return "", err
		}
		r := got.Data[path]
		if !r.Success {
			return "", fmt.Errorf("Linear did not say it was done: look at %s before doing it again", n.To.URL)
		}
		switch {
		case r.Issue != nil:
			return linearLink("", r.Issue.URL), nil
		case r.Project != nil:
			return linearLink("", r.Project.URL), nil
		}
		return "", nil
	}
	switch n.Op {
	case "":
		it, err := seen("item "+n.To.key(), func() (linearItem, error) { return linearRead(ctx, api, key, n.To) })
		if err != nil {
			return linearPlan{}, err
		}
		what := "A comment on " + it.Name
		if n.To.Kind == "project" {
			what = "An update on the project"
			if n.Health != "" {
				what += ", health " + n.Health
			}
		}
		state := ""
		if it.State != "" {
			state = " (" + one(it.State, 40) + ")"
		}
		return linearPlan{label: "Post it to Linear, as you",
			head: fmt.Sprintf("  %s %q%s\n  %s\n", what, one(it.Title, linkTitle), state, link(n.To.URL)),
			do: func(ctx context.Context, wkey, body string) (string, *tie, error) {
				sent := n
				sent.Body = body
				made, err := linearSend(ctx, api, wkey, sent, it.ID)
				return made, nil, err
			}}, nil
	case "create":
		p, err := readProject(ctx, api, key, n.To)
		if err != nil {
			return linearPlan{}, err
		}
		teams := p.Teams.Nodes
		if n.Team != "" {
			teams = slices.DeleteFunc(slices.Clone(teams), func(t linearTeam) bool { return !strings.EqualFold(t.Key, n.Team) })
		}
		if len(teams) != 1 || linearID(teams[0].ID) == "" {
			var keys []string
			for _, t := range p.Teams.Nodes {
				keys = append(keys, one(t.Key, 12))
			}
			return linearPlan{}, fmt.Errorf("the issue needs one team of the project, named in a line \"team: KEY\" after the title: the project has %s", strings.Join(keys, ", "))
		}
		team := teams[0]
		input := map[string]any{"teamId": team.ID, "projectId": p.ID, "title": n.Title}
		state := "the team's first state"
		if n.State != "" {
			s, err := stateOf(ctx, api, key, team.ID, n.State)
			if err != nil {
				return linearPlan{}, err
			}
			input["stateId"], state = s.ID, one(s.Name, 40)
		}
		me, err := seen("me", func() (string, error) {
			var got struct {
				Data struct {
					Viewer struct{ ID string }
				} `json:"data"`
			}
			if _, err := linearAsk(ctx, api, key, linearViewer, nil, &got); err != nil || linearID(got.Data.Viewer.ID) == "" {
				return "", fmt.Errorf("Linear did not say who you are, to assign the issue to you")
			}
			return got.Data.Viewer.ID, nil
		})
		if err != nil {
			return linearPlan{}, err
		}
		input["assigneeId"] = me
		return linearPlan{label: "Create this issue, assigned to you",
			head: fmt.Sprintf("  Create an issue in project %q, team %s, state %s, assigned to you:\n  %s%s%s\n  %s\n",
				one(p.Name, linkTitle), one(team.Key, 12), state, bold, n.Title, reset, link(n.To.URL)),
			do: func(ctx context.Context, wkey, body string) (string, *tie, error) {
				in := mapsClone(input)
				if body != "" {
					in["description"] = body
				}
				made, err := changed(ctx, wkey, linearIssueCreate, map[string]any{"input": in}, "issueCreate")
				if err != nil {
					return "", nil, err
				}
				if t, ok := linearRef(made); ok && t.Kind == "issue" && t.Org == n.To.Org {
					t.Title = short(n.Title, linkTitle)
					return made, &t, nil
				}
				return made, nil, nil
			}}, nil
	case "content", "summary":
		p, err := readProject(ctx, api, key, n.To)
		if err != nil {
			return linearPlan{}, err
		}
		field, name, old := "content", "description (the long text)", p.Content
		if n.Op == "summary" {
			field, name, old = "description", "summary line", p.Description
		}
		return linearPlan{label: "Replace the project's " + name, seen: old,
			head: fmt.Sprintf("  Replace the %s of project %q\n  %s\n  What it says now, which is lost:\n%s\n  What it would say:\n", name, one(p.Name, linkTitle), link(n.To.URL), was(old)),
			do: func(ctx context.Context, wkey, body string) (string, *tie, error) {
				// What is lost is what was shown: asked again now, with
				// the key that reads, and left alone when it has changed.
				forgetSeen()
				now, err := askProject(ctx, api, key, n.To)
				if err != nil {
					return "", nil, err
				}
				if is := map[string]string{"content": now.Content, "description": now.Description}[field]; is != old {
					return "", nil, fmt.Errorf("the project's %s was changed on Linear since it was shown to you: nothing is replaced. Run it again to see what it says now", name)
				}
				made, err := changed(ctx, wkey, linearProjectEdit, map[string]any{"id": p.ID, "input": map[string]any{field: body}}, "projectUpdate")
				return made, nil, err
			}}, nil
	case "move":
		is, err := readIssue(ctx, api, key, n.To)
		if err != nil {
			return linearPlan{}, err
		}
		p, err := readProject(ctx, api, key, n.MoveTo)
		if err != nil {
			return linearPlan{}, err
		}
		from := "no project"
		if is.Project != nil {
			if is.Project.ID == p.ID {
				return linearPlan{}, fmt.Errorf("%s is in that project already", one(is.Identifier, 20))
			}
			from = fmt.Sprintf("project %q", one(is.Project.Name, linkTitle))
		}
		return linearPlan{label: "Move the issue",
			head: fmt.Sprintf("  Move %s %q\n  from %s to project %q\n  %s\n", n.To.ID, one(is.Title, linkTitle), from, one(p.Name, linkTitle), link(n.To.URL)),
			do: func(ctx context.Context, wkey, _ string) (string, *tie, error) {
				made, err := changed(ctx, wkey, linearIssueUpdate, map[string]any{"id": is.ID, "input": map[string]any{"projectId": p.ID}}, "issueUpdate")
				return made, nil, err
			}}, nil
	case "state":
		if !states {
			return linearPlan{}, fmt.Errorf("setting an issue's state is turned off (sources.linear.states)")
		}
		is, err := readIssue(ctx, api, key, n.To)
		if err != nil {
			return linearPlan{}, err
		}
		s, err := stateOf(ctx, api, key, is.Team.ID, n.State)
		if err != nil {
			return linearPlan{}, err
		}
		now := ""
		if is.State != nil {
			if is.State.ID == s.ID {
				return linearPlan{}, fmt.Errorf("%s is %s already", n.To.ID, one(s.Name, 40))
			}
			now = one(is.State.Name, 40)
		}
		return linearPlan{label: "Set the issue's state",
			head: fmt.Sprintf("  %s %q: from %s to %s\n  %s\n", n.To.ID, one(is.Title, linkTitle), now, one(s.Name, 40), link(n.To.URL)),
			do: func(ctx context.Context, wkey, _ string) (string, *tie, error) {
				made, err := changed(ctx, wkey, linearIssueUpdate, map[string]any{"id": is.ID, "input": map[string]any{"stateId": s.ID}}, "issueUpdate")
				return made, nil, err
			}}, nil
	}
	return linearPlan{}, fmt.Errorf("ws does not know what %q is to do", n.Op)
}

func mapsClone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// linearAt is where ws post reaches Linear: "" for Linear itself, a
// stand-in in tests.
var linearAt = ""

// closeAfter is how long after a workspace's pull request merged its
// linked issue may stay open before the user is told. ws sets no state
// (unless sources.linear.states), so closing is left to Linear's own link
// to GitHub, and this is the check that it did.
const closeAfter = 6 * time.Hour

type leftOpen struct{ Key, Text, URL string }

// merge is what is kept of a workspace's merged pull requests: when the
// last one merged, and their titles and branches, which is where Linear's
// link to GitHub looks for the issue a pull request is about.
type merge struct {
	At   int64  `json:"at"`
	Said string `json:"said,omitempty"`
}

func (m merge) names(id string) bool {
	ok, _ := regexp.MatchString(`(?i)(^|[^a-z0-9])`+regexp.QuoteMeta(id)+`($|[^0-9])`, m.Said)
	return ok
}

// unclosed is the issues still open though a pull request that was about
// them merged closeAfter ago or more, by what Linear said of each since.
// A pull request is about an issue when its title or branch names it, or
// when the issue is the only one its own workspace (no project) is linked
// to. own is each workspace's links, project those of its manager. Each
// issue is named once per merge.
func unclosed(own, project map[string][]tie, alone map[string]bool, refs map[string]refNote, merged map[string]merge, now time.Time) []leftOpen {
	var out []leftOpen
	for _, ws := range slices.Sorted(maps.Keys(merged)) {
		m := merged[ws]
		if now.Sub(time.UnixMilli(m.At)) < closeAfter {
			continue
		}
		issues := 0
		for _, l := range own[ws] {
			if l.Kind == "issue" {
				issues++
			}
		}
		for i, l := range append(slices.Clone(own[ws]), project[ws]...) {
			n, ok := refs[l.key()]
			if l.Kind != "issue" || !ok || n.Err != "" || n.At < m.At+closeAfter.Milliseconds() {
				continue // not read since: said at a later round
			}
			switch n.Type {
			case "completed", "canceled", "duplicate", "":
				continue
			}
			if only := i < len(own[ws]) && issues == 1 && alone[ws]; !only && !m.names(l.ID) {
				continue
			}
			out = append(out, leftOpen{
				Key: fmt.Sprintf("unclosed:%s:%s:%d", ws, l.key(), m.At),
				Text: fmt.Sprintf("%s is still %q on Linear, though a pull request of %s merged %s ago: Linear's link to GitHub did not close it. Close it there if that was the last of its work (%s).",
					l.ID, one(n.State, 40), ws, ago(now.Sub(time.UnixMilli(m.At))), one(n.Title, linkTitle)),
				URL: l.URL,
			})
		}
	}
	return out
}

// From the phone every tap runs ws post afresh, and each run works out
// every draft that is left: the same project, team and states asked of
// Linear again and again. What Linear answered is therefore kept for a
// few minutes in a file only the user reads, and thrown away when a
// change is made that it would no longer describe. At a terminal, where
// one run asks each thing once, nothing is kept.
const seenFor = 5 * time.Minute

// linearSeenFile is that file; "" keeps nothing.
var linearSeenFile = ""

type seenAnswer struct {
	At  int64           `json:"at"`
	Was json.RawMessage `json:"was"`
}

func loadSeen() map[string]seenAnswer {
	out := map[string]seenAnswer{}
	if linearSeenFile == "" {
		return out
	}
	if b, err := readOwn(linearSeenFile, 4<<20); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	if out == nil {
		out = map[string]seenAnswer{}
	}
	return out
}

// seen gives what get answered under that name within seenFor, and asks
// with get otherwise. An error is never kept.
func seen[T any](name string, get func() (T, error)) (T, error) {
	if linearSeenFile == "" {
		return get()
	}
	now := time.Now()
	all := loadSeen()
	if a, ok := all[name]; ok && now.Sub(time.UnixMilli(a.At)) < seenFor && now.UnixMilli() >= a.At {
		var v T
		if json.Unmarshal(a.Was, &v) == nil {
			return v, nil
		}
	}
	v, err := get()
	if err != nil {
		return v, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return v, nil
	}
	all = loadSeen() // another run may have added to it meanwhile
	for k, a := range all {
		if now.Sub(time.UnixMilli(a.At)) >= seenFor {
			delete(all, k)
		}
	}
	all[name] = seenAnswer{At: now.UnixMilli(), Was: b}
	if out, err := json.Marshal(all); err == nil {
		tmp := fmt.Sprintf("%s.%d.tmp", linearSeenFile, os.Getpid())
		if os.WriteFile(tmp, out, 0o600) == nil {
			_ = os.Rename(tmp, linearSeenFile)
		}
	}
	return v, nil
}

func forgetSeen() {
	if linearSeenFile != "" {
		_ = os.Remove(linearSeenFile)
	}
}
