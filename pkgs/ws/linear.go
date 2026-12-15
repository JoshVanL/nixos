package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Linear is the company's tracker. ws reads it with a key of the user's
// that may only read: the issues assigned to them and the projects they
// lead come in on the intake list. ws asks Linear itself and nothing else
// does: no session holds a key, and no command passes a question of a
// session's on to Linear.

// linearConfig is the config's sources.linear.
type linearConfig struct {
	Enable        bool   `json:"enable"`
	WorkspaceFile string `json:"workspaceFile"` // a file holding its name in links (linear.app/<name>/...); "" for any
	ReadKeyFile   string `json:"readKeyFile"`   // a personal API key that may only read
	WriteKeyFile  string `json:"writeKeyFile"`  // a key that may write: opened by ws post alone, after the user said yes
	States        bool   `json:"states"`        // let a draft set an issue's state; off while Linear's own link to GitHub does that
	Projects      bool   `json:"projects"`      // whether the projects the user leads come in
	PollMinutes   int    `json:"pollMinutes"`
}

const (
	linearAPI    = "https://api.linear.app/graphql"
	linearRecent = issuesRecent // how lately an issue must have moved to come in
	linearTake   = 50           // issues, and projects, asked for at a time
	linearBody   = 2 << 20      // bytes read of one answer
	linearKey    = 512          // bytes read of a key file
	linearEvery  = 10 * time.Minute
)

// linearSource asks Linear what is waiting for the user.
type linearSource struct {
	cfg linearConfig
	api string           // linearAPI, or a stand-in
	now func() time.Time // time.Now, or a stand-in
	// What the last answer said is left of the hour's allowance, for ws
	// source; "" when it did not say.
	left func(string)
}

func (linearSource) Name() string { return "linear" }

func (s linearSource) Every() time.Duration {
	if s.cfg.PollMinutes >= 5 {
		return time.Duration(s.cfg.PollMinutes) * time.Minute
	}
	return linearEvery
}

// linearSecret reads a key from its file: one line, of a bounded length.
// It is read at each use and kept nowhere.
func linearSecret(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("no key file is set (sources.linear.readKeyFile)")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("the key file cannot be read: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, linearKey))
	if err != nil {
		return "", fmt.Errorf("the key file cannot be read: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("%s does not hold a key: one line of printable characters", path)
	}
	return key, nil
}

// linearWorkspace reads the workspace's name from its file: the name is
// the company's, and is kept out of the configuration, which is public.
// With no file set there is no name, and any link on linear.app counts.
// A file that is set and does not hold a name is an error: links must not
// be taken more widely than was meant.
func linearWorkspace(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("the workspace file cannot be read: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, linearKey))
	if err != nil {
		return "", fmt.Errorf("the workspace file cannot be read: %w", err)
	}
	name := strings.TrimSpace(string(b))
	if name == "" || strings.ContainsFunc(name, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) {
		return "", fmt.Errorf("%s does not hold a workspace's name: one word, as in linear.app/<name>/", path)
	}
	return name, nil
}

// linearQuery is what is asked: the user's open issues that moved lately,
// and the projects they lead.
const linearQuery = `query Intake($since: DateTimeOrDuration!, $n: Int!, $projects: Boolean!) {
  viewer {
    assignedIssues(first: $n, orderBy: updatedAt, filter: {updatedAt: {gt: $since}, state: {type: {nin: ["completed", "canceled", "duplicate"]}}}) {
      nodes { id identifier title url }
    }
  }
  projects(first: $n, orderBy: updatedAt, filter: {lead: {isMe: {eq: true}}, status: {type: {nin: ["completed", "canceled"]}}}) @include(if: $projects) {
    nodes { id name url }
  }
}`

// linearAnswer is Linear's answer to linearQuery.
type linearAnswer struct {
	Data struct {
		Viewer struct {
			AssignedIssues struct {
				Nodes []struct {
					ID         string `json:"id"`
					Identifier string `json:"identifier"`
					Title      string `json:"title"`
					URL        string `json:"url"`
				} `json:"nodes"`
			} `json:"assignedIssues"`
		} `json:"viewer"`
		Projects struct {
			Nodes []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				URL  string `json:"url"`
			} `json:"nodes"`
		} `json:"projects"`
	} `json:"data"`
	Errors []struct {
		Message    string `json:"message"`
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	} `json:"errors"`
}

// linearAsk sends one question to Linear with a key and reads the answer
// into out. An answer that carries errors is an error, the hour's
// allowance used up among them.
func linearAsk(ctx context.Context, api, key, query string, vars map[string]any, out any) (left string, err error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", key) // a personal key goes in bare, with no "Bearer"
	resp, err := (&http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // the key goes to Linear and nowhere it points to
	}}).Do(req)
	if err != nil {
		// Not the error as it is: it may name the address, never the key,
		// but nothing of a request is worth a line in a log.
		return "", fmt.Errorf("Linear did not answer: %s", short(plain(err.Error()), 200))
	}
	defer resp.Body.Close()
	left = short(plain(resp.Header.Get("X-RateLimit-Requests-Remaining")), 20)
	b, err := io.ReadAll(io.LimitReader(resp.Body, linearBody))
	if err != nil {
		return left, fmt.Errorf("Linear's answer broke off: %s", short(plain(err.Error()), 200))
	}
	var errs struct {
		Errors []struct {
			Message    string `json:"message"`
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	_ = json.Unmarshal(b, &errs)
	limited := resp.StatusCode == http.StatusTooManyRequests
	for _, e := range errs.Errors {
		limited = limited || strings.EqualFold(e.Extensions.Code, "RATELIMITED")
	}
	switch {
	case limited:
		return left, fmt.Errorf("Linear says the hour's allowance of this user's keys is used up")
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return left, fmt.Errorf("Linear refused the key (HTTP %d): it is wrong, was revoked, or may not read this", resp.StatusCode)
	case len(errs.Errors) > 0:
		return left, fmt.Errorf("Linear answered with an error: %s", short(strings.Join(strings.Fields(plain(errs.Errors[0].Message)), " "), 200))
	case resp.StatusCode != http.StatusOK:
		return left, fmt.Errorf("Linear answered HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return left, fmt.Errorf("Linear's answer is not what was asked for: %s", short(plain(err.Error()), 200))
	}
	return left, nil
}

// linearLink is a link as Linear gave it, when it is one into the user's
// workspace; "" otherwise. With no workspace set, any link on linear.app.
func linearLink(workspace, link string) string {
	u, err := url.Parse(tidyURL(link))
	if err != nil || u.Scheme != "https" || u.Host != "linear.app" {
		return ""
	}
	if first, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/"); workspace != "" && !strings.EqualFold(first, workspace) {
		return ""
	}
	return tidyURL(link)
}

// linearID is an id as Linear gives them (a UUID), fit to be part of a
// key; "" for anything else.
func linearID(id string) string {
	if len(id) < 8 || len(id) > 64 || strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}) {
		return ""
	}
	return strings.ToLower(id)
}

func (s linearSource) Intake(ctx context.Context) ([]sourceItem, error) {
	workspace, err := linearWorkspace(s.cfg.WorkspaceFile)
	if err != nil {
		return nil, err
	}
	key, err := linearSecret(s.cfg.ReadKeyFile)
	if err != nil {
		return nil, err
	}
	api, now := s.api, s.now
	if api == "" {
		api = linearAPI
	}
	if now == nil {
		now = time.Now
	}
	var got linearAnswer
	left, err := linearAsk(ctx, api, key, linearQuery, map[string]any{
		"since": now().Add(-linearRecent).UTC().Format(time.RFC3339), "n": linearTake, "projects": s.cfg.Projects}, &got)
	if s.left != nil {
		s.left(left)
	}
	if err != nil {
		return nil, err
	}
	return linearItems(workspace, s.cfg.Projects, got), nil
}

// linearItems is an answer as what comes in. The key of each is Linear's
// own id for it, which stays when an issue is renamed or moves team. What
// other people wrote (titles, names) is only ever shown and quoted.
func linearItems(workspace string, projects bool, got linearAnswer) []sourceItem {
	var out []sourceItem
	for _, is := range got.Data.Viewer.AssignedIssues.Nodes {
		id := linearID(is.ID)
		if id == "" || len(out) >= linearTake {
			continue
		}
		name := short(strings.Join(strings.Fields(plain(is.Identifier)), ""), 30)
		out = append(out, sourceItem{Key: "linear issue " + id, Text: strings.TrimPrefix(name+": "+is.Title, ": "),
			From: "linear, assigned to you", URL: linearLink(workspace, is.URL)})
	}
	if !projects {
		return out
	}
	for i, p := range got.Data.Projects.Nodes {
		if id := linearID(p.ID); id != "" && i < linearTake {
			out = append(out, sourceItem{Key: "linear project " + id, Text: "Project: " + p.Name,
				From: "linear, a project you lead", URL: linearLink(workspace, p.URL)})
		}
	}
	return out
}

// sourceNote is what ws source says of one source.
type sourceNote struct {
	Name  string `json:"name"`
	Every int    `json:"everyMinutes"`
	Asked int64  `json:"asked,omitempty"` // Unix milliseconds
	OK    int64  `json:"ok,omitempty"`    // when it last answered
	Err   string `json:"err,omitempty"`   // what it said when it last failed, if it has not answered since
	Left  string `json:"left,omitempty"`  // what is left of its allowance, when it says
}

func (n sourceNote) line(now time.Time) string {
	ago := func(ms int64) string {
		if ms == 0 {
			return "never"
		}
		return agoText(now.Sub(time.UnixMilli(ms)))
	}
	line := fmt.Sprintf("%-8s every %s, last asked %s, last answered %s", n.Name, strconv.Itoa(n.Every)+"m", ago(n.Asked), ago(n.OK))
	if n.Left != "" {
		line += ", " + n.Left + " requests left this hour"
	}
	if n.Err != "" {
		line += "\n         failing: " + n.Err
	}
	return line
}
