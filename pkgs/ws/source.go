package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Work comes in from more than one place: the issues assigned to the user
// on GitHub, and their issues and projects in the company's tracker. Each
// such place is a source. ws asks every source the same way, beside the
// watcher's loop, and what a source answers goes on the intake list once.
// A new place (a chat, another tracker) is one more source, and nothing
// else changes.

// sourceItem is one thing a source says came in.
type sourceItem struct {
	Key  string // the source's own name for it, which never changes: it comes in once
	Text string // as the list shows it
	From string // where from, as the list says it
	// Which source said so; filled in where the sources are asked.
	Source string
	URL    string
}

// source is a place work comes in from.
type source interface {
	// Name is one word: github, linear.
	Name() string
	// Every is how often it is asked.
	Every() time.Duration
	// Intake is what is waiting there for the user now. It must give up
	// after a while by itself or when ctx ends.
	Intake(ctx context.Context) ([]sourceItem, error)
}

// sourceWait is how long one question to a source may take.
const sourceWait = 45 * time.Second

// sourceBackoff is how many times longer than usual a source that keeps
// failing is left alone, at most.
const sourceBackoff = 8

// sourceAsker asks one source beside the watcher's loop, which must never
// wait on the network: take starts a question when one is due and answers
// with what an earlier one brought back. A source that fails is asked less
// often, up to sourceBackoff times its usual interval, until it answers.
type sourceAsker struct {
	src source

	mu    sync.Mutex
	at    time.Time // when it was last asked
	busy  bool
	got   []sourceItem
	fresh bool
	fails int
	okAt  time.Time // when it last answered
	err   string    // what it said the last time it failed; "" after an answer
	left  string    // what it last said is left of its allowance, when it says
}

// due reports whether the source is to be asked now.
func (a *sourceAsker) due(now time.Time) bool {
	wait := a.src.Every()
	for i := 0; i < a.fails && wait < a.src.Every()*sourceBackoff; i++ {
		wait *= 2
	}
	return !a.busy && now.Sub(a.at) >= min(wait, a.src.Every()*sourceBackoff)
}

func (a *sourceAsker) take(now time.Time) (items []sourceItem, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fresh {
		items, a.got, a.fresh = a.got, nil, false
		return items, true
	}
	if a.due(now) {
		a.busy, a.at = true, now
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), sourceWait)
			defer cancel()
			got, err := a.src.Intake(ctx)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.busy = false
			if err != nil {
				a.fails++
				a.err = err.Error()
				return
			}
			a.got, a.fresh, a.fails, a.err, a.okAt = got, true, 0, "", time.Now()
		}()
	}
	return nil, false
}

// githubSource is the open issues assigned to the user on GitHub.
type githubSource struct {
	from func(ctx context.Context) ([]ghIssue, error)
}

func (githubSource) Name() string         { return "github" }
func (githubSource) Every() time.Duration { return issuesEvery }

func (g githubSource) Intake(ctx context.Context) ([]sourceItem, error) {
	from := g.from
	if from == nil {
		from = assignedIssues
	}
	iss, err := from(ctx)
	if err != nil {
		return nil, err
	}
	return issueItems(iss), nil
}

// issueItems are GitHub issues as what comes in. The key is the one they
// have always had on the list: an issue seen before does not come in again.
func issueItems(iss []ghIssue) []sourceItem {
	out := make([]sourceItem, 0, len(iss))
	for _, is := range iss {
		out = append(out, sourceItem{Key: "issue " + strings.ToLower(is.Key), Text: is.Key + ": " + is.Title, From: "github, assigned to you", URL: is.URL})
	}
	return out
}

// askers are the watcher's askers, one per source the config has.
func askers(cfg config) []*sourceAsker {
	as := []*sourceAsker{{src: githubSource{}}}
	if l := cfg.Sources.Linear; l.Enable {
		a := &sourceAsker{}
		a.src = linearSource{cfg: l, left: func(left string) {
			a.mu.Lock()
			a.left = left
			a.mu.Unlock()
		}}
		as = append(as, a)
	}
	return as
}

// sourceSet is the watcher's askers and the config they were made from.
var sourceSet struct {
	mu   sync.Mutex
	from string // the config file as it was, by where its link leads
	as   []*sourceAsker
}

// sources are the watcher's askers. They are made again when the config
// changes (the machine was rebuilt): a source turned on starts to be
// asked, one turned off is no longer, with no restart of the watcher.
// A source that stays keeps when it was last asked and how it stands.
func sources() []*sourceAsker {
	path := os.Getenv("WS_CONFIG")
	if path == "" {
		path = "/etc/ws/config.json"
	}
	// The file is a link into the store: a new config is a new target.
	from, err := filepath.EvalSymlinks(path)
	if err != nil {
		from = path
	}
	if fi, err := os.Stat(from); err == nil {
		from += fi.ModTime().String()
	}
	sourceSet.mu.Lock()
	defer sourceSet.mu.Unlock()
	if sourceSet.as == nil || sourceSet.from != from {
		sourceSet.as, sourceSet.from = carryOver(sourceSet.as, askers(loadConfig())), from
	}
	return sourceSet.as
}

// carryOver gives new askers what the old ones of the same source knew:
// when it was last asked, and how that went.
func carryOver(old, now []*sourceAsker) []*sourceAsker {
	for _, n := range now {
		for _, o := range old {
			if o.src.Name() != n.src.Name() {
				continue
			}
			o.mu.Lock()
			n.mu.Lock()
			n.at, n.fails, n.okAt, n.err, n.left = o.at, o.fails, o.okAt, o.err, o.left
			n.mu.Unlock()
			o.mu.Unlock()
		}
	}
	return now
}

// notes are the askers as ws source shows them.
func notes(as []*sourceAsker) []sourceNote {
	out := make([]sourceNote, 0, len(as))
	for _, a := range as {
		a.mu.Lock()
		n := sourceNote{Name: a.src.Name(), Every: int(a.src.Every() / time.Minute), Err: a.err, Left: a.left}
		if !a.at.IsZero() {
			n.Asked = a.at.UnixMilli()
		}
		if !a.okAt.IsZero() {
			n.OK = a.okAt.UnixMilli()
		}
		a.mu.Unlock()
		out = append(out, n)
	}
	return out
}

func sourcesPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "sources.json")
}

// noted is what was last written of the askers: written again only when
// it has changed.
var noted []byte

// noteSources writes how the sources stand beside ws's state, for ws
// source to read: the askers live in the watcher alone.
func noteSources(statePath string, as []*sourceAsker) {
	b, err := json.MarshalIndent(notes(as), "", "  ")
	if err != nil || bytes.Equal(b, noted) {
		return
	}
	tmp := fmt.Sprintf("%s.%d.tmp", sourcesPath(statePath), os.Getpid())
	if os.WriteFile(tmp, append(b, '\n'), 0o644) == nil && os.Rename(tmp, sourcesPath(statePath)) == nil {
		noted = b
	}
}

// takeSources is what every source brought back since it was last taken.
func takeSources(as []*sourceAsker, now time.Time) []sourceItem {
	var out []sourceItem
	for _, a := range as {
		if items, ok := a.take(now); ok {
			for i := range items {
				items[i].Source = a.src.Name()
			}
			out = append(out, items...)
		}
	}
	return out
}
