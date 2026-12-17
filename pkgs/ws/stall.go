package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// With many sessions running, some waste time unseen: one turns in circles
// for an hour without a word, another fills its conversation until it is
// summarised and loses the thread. And nothing says what a project costs.
// The watcher reads each session's transcript as it grows and keeps, per
// session, how full its conversation is, and per day and project, the
// tokens used. A turn that runs long without the session saying where it
// stands is shown as stalled (longTurn, in rows).

// stallConfig is the "stall" part of the configuration.
type stallConfig struct {
	// Minutes a turn may run without the session saying where it stands
	// before its row needs the user; 0 for the default, below 0 for never.
	LongTurnMinutes int `json:"longTurnMinutes"`
	// Tokens of conversation from which a session is shown as nearly full
	// and asked once to bring its HANDOVER.md up to date; 0 for the
	// default, below 0 for never. Sessions with a larger window want a
	// larger number.
	ContextTokens int `json:"contextTokens"`
}

const (
	longTurnDefault = 45 * time.Minute
	contextDefault  = 160000
)

func (c stallConfig) longTurn() time.Duration {
	switch {
	case c.LongTurnMinutes < 0:
		return 0
	case c.LongTurnMinutes == 0:
		return longTurnDefault
	}
	return time.Duration(c.LongTurnMinutes) * time.Minute
}

func (c stallConfig) context() int64 {
	switch {
	case c.ContextTokens < 0:
		return 0
	case c.ContextTokens == 0:
		return contextDefault
	}
	return int64(c.ContextTokens)
}

// longTurn says that a session has been in one turn for longer than limit
// without saying where it stands; "" when it has not. since is when Claude
// Code last showed it start working. A session at long work says so now
// and then (ws status working), which starts the count again.
func longTurn(observed string, since time.Time, d declared, ok bool, now time.Time, limit time.Duration) string {
	if limit <= 0 || observed != "busy" || since.IsZero() {
		return ""
	}
	quiet := now.Sub(since)
	if ok && d.At > 0 {
		quiet = min(quiet, now.Sub(time.UnixMilli(d.At)))
	}
	if quiet < limit {
		return ""
	}
	return fmt.Sprintf("in one turn for %s without saying where it stands", ago(now.Sub(since)))
}

// tokenUse is tokens by kind: what Claude wrote, what it was sent fresh,
// and what was written to and read from the cache.
type tokenUse struct {
	Out   int64 `json:"out,omitempty"`
	In    int64 `json:"in,omitempty"`
	Write int64 `json:"cache_write,omitempty"`
	Read  int64 `json:"cache_read,omitempty"`
}

func (t tokenUse) add(u tokenUse) tokenUse {
	return tokenUse{t.Out + u.Out, t.In + u.In, t.Write + u.Write, t.Read + u.Read}
}

func (t tokenUse) zero() bool { return t == tokenUse{} }

// sessionTokens is how far a session's transcript is read, and what it
// showed last.
type sessionTokens struct {
	Off    int64  `json:"off"`               // bytes of the transcript read
	LastID string `json:"last,omitempty"`    // the message counted last: its lines repeat its use
	Ctx    int64  `json:"context,omitempty"` // tokens of conversation its last request carried
	Behind bool   `json:"behind,omitempty"`  // not read to its end yet: Ctx is of an earlier time
	Seen   int64  `json:"seen"`              // when it was last running, Unix milliseconds
}

// tokenBook is what the watcher keeps of tokens, beside ws's state.
type tokenBook struct {
	Sessions map[string]*sessionTokens `json:"sessions"`
	// By day (2006-01-02, local) and project ("" for none): what was used.
	Days map[string]map[string]tokenUse `json:"days"`
	// The same by kind of session (manager, task, review, verifier,
	// control, other) and by model, to see where the tokens go.
	Kinds  map[string]map[string]tokenUse `json:"kinds,omitempty"`
	Models map[string]map[string]tokenUse `json:"models,omitempty"`
	// By workspace: its session was asked for its hand-over at this fill
	// of its conversation. By workspace, because a conversation carried
	// on after a restart has another session ID.
	Asked map[string]bool `json:"asked,omitempty"`
}

const (
	tokenRead  = 8 << 20             // bytes of one transcript read in one round
	tokenKeep  = 90 * 24 * time.Hour // how long a day's use is kept
	tokenEvery = 30 * time.Second    // how often the transcripts are looked at
	tokenGone  = 14 * 24 * time.Hour // how long a session not running is remembered
)

func tokenPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "tokens.json")
}

func loadTokens(statePath string) tokenBook {
	var b tokenBook
	if raw, err := os.ReadFile(tokenPath(statePath)); err == nil {
		_ = json.Unmarshal(raw, &b)
	}
	if b.Sessions == nil {
		b.Sessions = map[string]*sessionTokens{}
	}
	if b.Asked == nil {
		b.Asked = map[string]bool{}
	}
	if b.Days == nil {
		b.Days = map[string]map[string]tokenUse{}
	}
	for id, s := range b.Sessions {
		if s == nil {
			delete(b.Sessions, id)
		}
	}
	return b
}

func (b tokenBook) save(statePath string, now time.Time) error {
	for _, by := range []map[string]map[string]tokenUse{b.Days, b.Kinds, b.Models} {
		for day := range by {
			if at, err := time.ParseInLocation("2006-01-02", day, time.Local); err != nil || now.Sub(at) > tokenKeep {
				delete(by, day)
			}
		}
	}
	for id, s := range b.Sessions {
		if now.Sub(time.UnixMilli(s.Seen)) > tokenGone {
			delete(b.Sessions, id)
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	path := tokenPath(statePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// scan reads what a session's transcript gained since the last look, and
// counts each message's tokens once, for the day it was written on, to
// project. A message written before from is not counted: a conversation
// carried on after a restart starts its new transcript with a copy of what
// went before, which was counted when it was written. It reports whether
// anything was read.
//
// ponytail: transcripts are Claude Code's own files, not a documented
// interface (transcript.go). The work of sub-agents is in files of their
// own and is not counted.
func (b *tokenBook) scan(path, id, project, kind string, from, now time.Time) bool {
	s := b.Sessions[id]
	if s == nil {
		s = &sessionTokens{}
		b.Sessions[id] = s
	}
	s.Seen = now.UnixMilli()
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Size() < s.Off { // written anew
		s.Off, s.LastID = 0, ""
	}
	if fi.Size() == s.Off {
		was := s.Behind
		s.Behind = false
		return was
	}
	buf := make([]byte, min(fi.Size()-s.Off, tokenRead))
	n, err := f.ReadAt(buf, s.Off)
	if err != nil && err != io.EOF {
		return false
	}
	buf = buf[:n]
	// Whole lines only: the last may still be being written.
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		if len(buf) == tokenRead { // one line longer than a round reads: passed over
			s.Off += int64(len(buf))
			s.Behind = s.Off < fi.Size()
			return true
		}
		return false
	}
	s.Off += int64(end + 1)
	s.Behind = s.Off < fi.Size()
	for _, line := range bytes.Split(buf[:end], []byte("\n")) {
		if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Timestamp   string `json:"timestamp"`
			Message     struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					In    int64 `json:"input_tokens"`
					Write int64 `json:"cache_creation_input_tokens"`
					Read  int64 `json:"cache_read_input_tokens"`
					Out   int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.Usage == nil || e.Message.ID == "" {
			continue
		}
		u := *e.Message.Usage
		if u.In < 0 || u.Write < 0 || u.Read < 0 || u.Out < 0 {
			continue
		}
		if !e.IsSidechain {
			s.Ctx = u.In + u.Write + u.Read
		}
		if e.Message.ID == s.LastID { // the same message, in another line
			continue
		}
		s.LastID = e.Message.ID
		day := now
		if at, err := time.Parse(time.RFC3339, e.Timestamp); err == nil && !at.After(now) {
			if at.Before(from) {
				continue
			}
			day = at.Local()
		}
		key := day.Format("2006-01-02")
		if b.Days[key] == nil {
			b.Days[key] = map[string]tokenUse{}
		}
		b.Days[key][project] = b.Days[key][project].add(tokenUse{Out: u.Out, In: u.In, Write: u.Write, Read: u.Read})
		use := tokenUse{Out: u.Out, In: u.In, Write: u.Write, Read: u.Read}
		for _, by := range []struct {
			book *map[string]map[string]tokenUse
			name string
		}{{&b.Kinds, kind}, {&b.Models, modelName(e.Message.Model)}} {
			if *by.book == nil {
				*by.book = map[string]map[string]tokenUse{}
			}
			if (*by.book)[key] == nil {
				(*by.book)[key] = map[string]tokenUse{}
			}
			(*by.book)[key][by.name] = (*by.book)[key][by.name].add(use)
		}
	}
	return true
}

// tokenTallies is the tokens used, as the Progress view shows them.
type tokenTallies struct {
	Today    tokenUse            `json:"today"`
	Days     tokenUse            `json:"last_7_days"`
	Projects map[string]tokenUse `json:"by_project_last_7_days,omitempty"`
	Kinds    map[string]tokenUse `json:"by_kind_last_7_days,omitempty"`
	Models   map[string]tokenUse `json:"by_model_last_7_days,omitempty"`
}

// tally sums the book over today and the last days.
func (b tokenBook) tally(now time.Time) tokenTallies {
	t := tokenTallies{Projects: map[string]tokenUse{}, Kinds: map[string]tokenUse{}, Models: map[string]tokenUse{}}
	for i := 0; i < flowDays; i++ {
		for project, u := range b.Days[now.AddDate(0, 0, -i).Format("2006-01-02")] {
			if i == 0 {
				t.Today = t.Today.add(u)
			}
			t.Days = t.Days.add(u)
			t.Projects[project] = t.Projects[project].add(u)
		}
		for kind, u := range b.Kinds[now.AddDate(0, 0, -i).Format("2006-01-02")] {
			t.Kinds[kind] = t.Kinds[kind].add(u)
		}
		for model, u := range b.Models[now.AddDate(0, 0, -i).Format("2006-01-02")] {
			t.Models[model] = t.Models[model].add(u)
		}
	}
	return t
}

var tokened memo[tokenBook]

// tokensOf is the book as last saved, read at most every half minute.
func tokensOf(statePath string) tokenBook {
	return tokened.get(statePath, 30*time.Second, func() tokenBook { return loadTokens(statePath) })
}

// tokenText is a count of tokens in a few characters: 950, 12k, 3.4M.
func tokenText(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1000000:
		return fmt.Sprintf("%dk", n/1000)
	case n < 100000000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	return fmt.Sprintf("%dM", n/1000000)
}

// tokenLine is a use in a line: what Claude wrote, and what it was sent
// (most of it from the cache, which costs a tenth).
func tokenLine(u tokenUse) string {
	if u.zero() {
		return ""
	}
	return fmt.Sprintf("%s written · %s sent fresh · %s from cache", tokenText(u.Out), tokenText(u.In+u.Write), tokenText(u.Read))
}

// handoverAsk is what a session whose conversation is nearly full is told.
func handoverAsk(ctx int64, r row) string {
	// Its turn ends with where it stands, as every turn must: the very
	// status it has now, given to it word for word.
	again := "ws status " + r.Declared
	if r.Line != "" {
		again += " " + shellQuote(r.Line)
	}
	if r.On != "" {
		again += " --on " + r.On
	}
	if _, ok := prKey(r.SaidPR); ok {
		again += " --pr " + r.SaidPR
	}
	return fmt.Sprintf("[ws] Your conversation is long (about %s tokens) and will be summarised before long. Bring HANDOVER.md at the top of your workspace up to date now: the task, what is done, what is left, what was decided and why, and whatever you would need to carry on from that file alone. Do nothing else. Then say where you stand exactly as before, with this command and no other: %s", tokenText(ctx), again)
}

// handoverFor picks the sessions to ask for their hand-over: running in a
// sandbox of their own, at their prompt with nothing staged or asked of
// the user, their conversation at or over limit, and not asked at this
// fill before. A session whose conversation has shrunk again (summarised)
// may be asked anew when it fills.
func (b tokenBook) handoverFor(rs []row, st state, limit int64) []row {
	// How full the fullest conversation of each workspace is: the mark
	// of having asked goes only when that one has shrunk, not for a small
	// second session beside it.
	fullest := map[string]int64{}
	for _, r := range rs {
		if s := b.Sessions[r.SessionID]; s != nil && r.Workspace != "" {
			if s.Behind {
				fullest[r.Workspace] = max(fullest[r.Workspace], limit) // not known yet: the mark stays
			}
			fullest[r.Workspace] = max(fullest[r.Workspace], s.Ctx)
		}
	}
	for ws := range b.Asked {
		if ctx, running := fullest[ws]; running && ctx < limit/2 {
			delete(b.Asked, ws)
		}
	}
	var out []row
	for _, r := range rs {
		s := b.Sessions[r.SessionID]
		if s == nil || limit <= 0 {
			continue
		}
		if s.Behind {
			continue
		}
		if s.Ctx < limit || b.Asked[r.Workspace] || r.Sandbox == "" || r.Workspace == "" || hostHolder(r.Sandbox) || st.NoWake[r.Workspace] {
			continue
		}
		// Not one woken for its pull requests that has yet to answer, and
		// only one whose status still stands as it said it.
		if r.Woken != "" || r.State != "idle" || r.Eff != r.Declared || !slices.Contains([]string{"waiting", "done"}, r.Eff) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// watchTokens is one look at the transcripts of the sessions that run:
// what each gained is counted, and one session whose conversation is
// nearly full is asked for its hand-over (one a look: each is a turn).
// tell types into a session; nil for never.
func watchTokens(w world, rs []row, started map[string]time.Time, st state, cfg stallConfig, now time.Time, tell func(sandbox, text string) error) (log []string) {
	b := loadTokens(w.statePath)
	changed := false
	for _, r := range rs {
		if r.SessionID == "" || r.Kind == "github" {
			continue
		}
		path := transcriptPath(w.projectsDir, r.SessionID)
		if path == "" {
			continue
		}
		project := r.TaskOf
		if project == "" {
			project = r.Project
		}
		if b.scan(path, r.SessionID, project, sessionKind(r, st), started[r.SessionID], now) {
			changed = true
		}
	}
	if tell != nil {
		if ask := b.handoverFor(rs, st, cfg.context()); len(ask) > 0 {
			r := ask[0]
			s := b.Sessions[r.SessionID]
			if err := tell(r.Sandbox, handoverAsk(s.Ctx, r)); err != nil {
				log = append(log, fmt.Sprintf("%s: not asked for its hand-over: %s", r.Sandbox, err))
			} else {
				b.Asked[r.Workspace], changed = true, true
				log = append(log, fmt.Sprintf("%s: asked for its hand-over at %s tokens", r.Sandbox, tokenText(s.Ctx)))
			}
		}
	}
	if changed {
		if err := b.save(w.statePath, now); err != nil {
			log = append(log, "tokens: "+err.Error())
		}
		tokened.forget(w.statePath)
	}
	return log
}

// contextPill is what a row shows when its session's conversation is
// nearly full; "" otherwise.
func contextPill(ctx, limit int64) string {
	if limit <= 0 || ctx < limit {
		return ""
	}
	return "context " + tokenText(ctx)
}

// sessionKind is what a session is for, to count its tokens under: a
// project's manager, a task of one, a verifier, a review of someone's
// pull request, the control session, or other.
func sessionKind(r row, st state) string {
	switch {
	case r.Sandbox == "control":
		return "control"
	case st.Verifies[r.Workspace].Task != "" || strings.HasSuffix(r.Workspace, verifySuffix):
		return "verifier"
	case r.Project != "" && r.Workspace == r.Project:
		return "manager"
	case r.ReviewOf != "":
		return "review"
	case r.TaskOf != "" || r.Project != "":
		return "task"
	}
	return "other"
}

// modelName is a model's family, from the name a transcript gives it
// (claude-opus-..., claude-sonnet-...): what the limits are counted by.
func modelName(id string) string {
	id = strings.ToLower(id)
	for _, f := range []string{"opus", "sonnet", "haiku", "fable", "mythos"} {
		if strings.Contains(id, f) {
			return f
		}
	}
	if id == "" || strings.HasPrefix(id, "<") {
		return "unknown"
	}
	return id
}

// weight is a rough measure of what a use of tokens costs against a
// limit, for comparing shares: text written counts most, text sent fresh
// next, and what is read from the cache least. The proportions are those
// of the public price list (5 : 1.25 : 1 : 0.1 for written, cached anew,
// sent, read from cache); what a subscription's limits count is not
// published, so it is a guide, not a bill.
func (u tokenUse) weight() float64 {
	return 5*float64(u.Out) + 1.25*float64(u.Write) + float64(u.In) + 0.1*float64(u.Read)
}

// shares is each name's share of the whole by weight, largest first, as
// "task 61% · manager 22% · ...".
func shares(by map[string]tokenUse) string {
	var total float64
	names := make([]string, 0, len(by))
	for n, u := range by {
		if u.weight() > 0 {
			total += u.weight()
			names = append(names, n)
		}
	}
	if total == 0 {
		return ""
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := by[names[i]].weight(), by[names[j]].weight(); a != b {
			return a > b
		}
		return names[i] < names[j]
	})
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s %.0f%%", n, 100*by[n].weight()/total))
	}
	return strings.Join(parts, " · ")
}
