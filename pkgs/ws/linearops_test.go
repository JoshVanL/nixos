package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A draft that changes what is on Linear: read from its lines, refused
// when it reaches outside the workspace's links, shown with what Linear
// holds now, and made with the write key alone.
func TestLinearOps(t *testing.T) {
	const proj, other = "https://linear.app/acme/project/pq-0a1b2c3d4e5f", "https://linear.app/acme/project/rel-111122223333"
	notes := parseLinearNotes("linear-x.md", strings.Join([]string{
		"Notes for the user.",
		proj, "create issue: Hybrid key wrap", "state: done", "team: eng", "", "Landed in the SDK.", "",
		proj, "create issue: No text", "",
		proj, "set description", "", "The long text.", "",
		proj, "set summary", "One line.", "",
		"https://linear.app/acme/issue/ENG-12/fix", "move to: " + proj, "",
		"https://linear.app/acme/issue/ENG-12/fix", "set state: In Review", "",
		proj, "health: at risk", "An update.", "",
		"https://linear.app/acme/issue/ENG-12/fix", "create issue: not on an issue", "",
	}, "\n"))
	if len(notes) != 8 {
		t.Fatalf("%d drafts: %+v", len(notes), notes)
	}
	create, bare, content, summary, move, state, update, comment := notes[0], notes[1], notes[2], notes[3], notes[4], notes[5], notes[6], notes[7]
	if create.Op != "create" || create.Title != "Hybrid key wrap" || create.State != "done" || create.Team != "ENG" || create.Body != "Landed in the SDK." {
		t.Errorf("create: %+v", create)
	}
	if bare.Op != "create" || bare.Body != "" || content.Op != "content" || content.Body != "The long text." || summary.Op != "summary" ||
		move.Op != "move" || move.MoveTo.ID != "0a1b2c3d4e5f" || state.Op != "state" || state.State != "In Review" {
		t.Errorf("read wrongly: %+v", notes)
	}
	if update.Op != "" || update.Health != "atRisk" || comment.Op != "" || !strings.HasPrefix(comment.Body, "create issue:") {
		t.Errorf("an update or a comment read as a change: %+v %+v", update, comment)
	}
	keys := map[string]bool{}
	for _, n := range notes {
		keys[n.key()] = true
	}
	if len(keys) != len(notes) {
		t.Error("two drafts share a key")
	}

	pt, _ := linearRef(proj)
	it, _ := linearRef("https://linear.app/acme/issue/ENG-12")
	both := []tie{pt, it}
	if why := move.refusal("wf", []tie{it}, true); !strings.Contains(why, "not linked") {
		t.Errorf("a move to a project that is not linked: %q", why)
	}
	if why := state.refusal("wf", both, false); !strings.Contains(why, "turned off") {
		t.Errorf("a state while that is off: %q", why)
	}
	long := summary
	long.Body = "two\nlines"
	if state.refusal("wf", both, true) != "" || move.refusal("wf", both, false) != "" || bare.refusal("wf", both, false) != "" || long.refusal("wf", both, false) == "" {
		t.Error("refused or let through wrongly")
	}
	if create.refusal("wf", []tie{it}, false) == "" {
		t.Error("an issue is created in a project that is not linked")
	}

	type call struct {
		key   string
		query string
		vars  map[string]any
	}
	var calls []call
	teams := `{"id":"t1t1t1t1-1111-2222-3333-444455556666","key":"ENG","name":"Eng"}`
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query     string
			Variables map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		calls = append(calls, call{r.Header.Get("Authorization"), q.Query, q.Variables})
		switch {
		case strings.Contains(q.Query, "issueCreate"):
			fmt.Fprint(w, `{"data":{"issueCreate":{"success":true,"issue":{"id":"n","identifier":"ENG-40","title":"x","url":"https://linear.app/acme/issue/ENG-40/hybrid-key-wrap"}}}}`)
		case strings.Contains(q.Query, "issueUpdate"):
			fmt.Fprint(w, `{"data":{"issueUpdate":{"success":true,"issue":{"url":"https://linear.app/acme/issue/ENG-12/fix"}}}}`)
		case strings.Contains(q.Query, "projectUpdate("):
			fmt.Fprint(w, `{"data":{"projectUpdate":{"success":false}}}`)
		case strings.Contains(q.Query, "viewer"):
			fmt.Fprint(w, `{"data":{"viewer":{"id":"meme0000-1111-2222-3333-444455556666"}}}`)
		case strings.Contains(q.Query, "states"):
			fmt.Fprint(w, `{"data":{"team":{"states":{"nodes":[{"id":"s1s1s1s1-1111-2222-3333-444455556666","name":"Todo","type":"unstarted"},{"id":"s2s2s2s2-1111-2222-3333-444455556666","name":"Done","type":"completed"},{"id":"s3s3s3s3-1111-2222-3333-444455556666","name":"In Review","type":"started"}]}}}}`)
		case strings.Contains(q.Query, "issue(id"):
			fmt.Fprint(w, `{"data":{"issue":{"id":"0f0e0d0c-1111-2222-3333-444455556666","identifier":"ENG-12","title":"Fix it","url":"https://linear.app/acme/issue/ENG-12/fix-it","state":{"id":"s1s1s1s1-1111-2222-3333-444455556666","name":"Todo","type":"unstarted"},"team":`+teams+`,"project":{"id":"bbbbbbbb-1111-2222-3333-444455556666","name":"Release"}}}}`)
		case q.Variables["id"] == "111122223333":
			fmt.Fprint(w, `{"data":{"project":{"id":"bbbbbbbb-1111-2222-3333-444455556666","name":"Release","url":"`+other+`","teams":{"nodes":[`+teams+`,{"id":"t2t2t2t2-1111-2222-3333-444455556666","key":"OPS","name":"Ops"}]}}}}`)
		default:
			fmt.Fprint(w, `{"data":{"project":{"id":"aaaaaaaa-1111-2222-3333-444455556666","name":"PQ \u001b[31mready","url":"`+proj+`","description":"old line","content":"old long text","teams":{"nodes":[`+teams+`]}}}}`)
		}
	}))
	defer api.Close()
	ctx := context.Background()
	wrote := func() (n int) {
		for _, c := range calls {
			if strings.HasPrefix(strings.TrimSpace(c.query), "mutation") {
				n++
			}
		}
		return n
	}

	// An issue: its project's one team, the state by its name, assigned to
	// whoever holds the key, and linked afterwards.
	p, err := planLinear(ctx, api.URL, "readkey", create, false)
	if err != nil || strings.Contains(p.head, "\x1b[31m") || !strings.Contains(p.head, "team ENG, state Done, assigned to you") || !strings.Contains(p.head, "Hybrid key wrap") {
		t.Fatalf("create: %q %v", p.head, err)
	}
	if wrote() != 0 {
		t.Fatal("working out what a draft would do changed something")
	}
	made, added, err := p.do(ctx, "writekey", create.Body)
	last := calls[len(calls)-1]
	in, _ := last.vars["input"].(map[string]any)
	if err != nil || added == nil || added.ID != "ENG-40" || added.Title != "Hybrid key wrap" || !strings.Contains(made, "ENG-40") || last.key != "writekey" ||
		in["teamId"] != "t1t1t1t1-1111-2222-3333-444455556666" || in["projectId"] != "aaaaaaaa-1111-2222-3333-444455556666" ||
		in["stateId"] != "s2s2s2s2-1111-2222-3333-444455556666" || in["assigneeId"] != "meme0000-1111-2222-3333-444455556666" || in["description"] != "Landed in the SDK." {
		t.Fatalf("created: %q %+v %v %+v", made, added, err, in)
	}
	for _, c := range calls[:len(calls)-1] {
		if c.key != "readkey" {
			t.Fatalf("the write key was used to read: %+v", c)
		}
	}
	// A state the team does not have is named with those it has.
	odd := create
	odd.State = "Shipped"
	if _, err := planLinear(ctx, api.URL, "readkey", odd, false); err == nil || !strings.Contains(err.Error(), "Todo, Done, In Review") {
		t.Errorf("an unknown state: %v", err)
	}
	// A project of several teams needs the team said.
	many := bare
	many.To, _ = linearRef(other)
	if _, err := planLinear(ctx, api.URL, "readkey", many, false); err == nil || !strings.Contains(err.Error(), "ENG, OPS") {
		t.Errorf("several teams and none named: %v", err)
	}
	many.Team = "OPS"
	if _, err := planLinear(ctx, api.URL, "readkey", many, false); err != nil {
		t.Errorf("several teams and one named: %v", err)
	}

	// A description shows what is lost, and one Linear did not make is an error.
	p, err = planLinear(ctx, api.URL, "readkey", content, false)
	if err != nil || !strings.Contains(p.head, "old long text") || strings.Contains(p.head, "old line") {
		t.Fatalf("content: %q %v", p.head, err)
	}
	if _, _, err := p.do(ctx, "writekey", content.Body); err == nil {
		t.Error("a change Linear did not make counts as made")
	}
	if in, _ := calls[len(calls)-1].vars["input"].(map[string]any); in["content"] != "The long text." || calls[len(calls)-1].vars["id"] != "aaaaaaaa-1111-2222-3333-444455556666" {
		t.Errorf("content sent: %+v", calls[len(calls)-1].vars)
	}
	if p, err = planLinear(ctx, api.URL, "readkey", summary, false); err != nil || !strings.Contains(p.head, "old line") {
		t.Fatalf("summary: %q %v", p.head, err)
	}

	// A move says from where, and goes to Linear's ids.
	p, err = planLinear(ctx, api.URL, "readkey", move, false)
	if err != nil || !strings.Contains(p.head, `from project "Release" to project "PQ`) {
		t.Fatalf("move: %q %v", p.head, err)
	}
	if _, _, err := p.do(ctx, "writekey", ""); err != nil {
		t.Fatal(err)
	}
	if in, _ := calls[len(calls)-1].vars["input"].(map[string]any); in["projectId"] != "aaaaaaaa-1111-2222-3333-444455556666" || calls[len(calls)-1].vars["id"] != "0f0e0d0c-1111-2222-3333-444455556666" {
		t.Errorf("move sent: %+v", calls[len(calls)-1].vars)
	}
	back := move
	back.MoveTo, _ = linearRef(other)
	if _, err := planLinear(ctx, api.URL, "readkey", back, false); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a move to where it is: %v", err)
	}

	// A state: only when that is on, from what it is to what was asked.
	if _, err := planLinear(ctx, api.URL, "readkey", state, false); err == nil {
		t.Error("a state was set while that is off")
	}
	p, err = planLinear(ctx, api.URL, "readkey", state, true)
	if err != nil || !strings.Contains(p.head, "from Todo to In Review") {
		t.Fatalf("state: %q %v", p.head, err)
	}
	if _, _, err := p.do(ctx, "writekey", ""); err != nil {
		t.Fatal(err)
	}
	if in, _ := calls[len(calls)-1].vars["input"].(map[string]any); in["stateId"] != "s3s3s3s3-1111-2222-3333-444455556666" {
		t.Errorf("state sent: %+v", calls[len(calls)-1].vars)
	}
}

// An issue still open well after a pull request about it merged is named,
// once it was read again since: the one issue of a workspace of its own,
// or one the pull request's title or branch names. Not one that is closed,
// and not the other issues of a project.
func TestUnclosed(t *testing.T) {
	now := time.Now()
	ref := func(u string) tie { l, _ := linearRef(u); return l }
	a, b, c := ref("https://linear.app/acme/issue/ENG-1"), ref("https://linear.app/acme/issue/ENG-2"), ref("https://linear.app/acme/issue/ENG-3")
	d, p := ref("https://linear.app/acme/issue/ENG-12"), ref("https://linear.app/acme/project/pq-0a1b2c3d4e5f")
	old := now.Add(-8 * time.Hour).UnixMilli()
	open := refNote{State: "In Progress", Type: "started", At: now.UnixMilli(), Title: "One"}
	refs := map[string]refNote{
		a.key(): open, c.key(): open, d.key(): open,
		b.key(): {State: "Done", Type: "completed", At: now.UnixMilli()},
		p.key(): {State: "Started", At: now.UnixMilli()},
	}
	own := map[string][]tie{"solo": {a, p}, "closed": {b}, "fresh": {a}, "mgr": {a, c, d}, "many": {a, c}}
	project := map[string][]tie{"task": {a, c, d}}
	alone := map[string]bool{"solo": true, "closed": true, "fresh": true, "many": true}
	merged := map[string]merge{
		"solo":   {At: old},
		"closed": {At: old},
		"fresh":  {At: now.Add(-time.Hour).UnixMilli()},
		"mgr":    {At: old, Said: " fix the thing josh/eng-12-fix"},
		"task":   {At: old, Said: " [ENG-3] wave two feature/x"},
		"many":   {At: old, Said: " a fix eng-120"},
	}
	var got []string
	for _, o := range unclosed(own, project, alone, refs, merged, now) {
		got = append(got, o.Key[:strings.LastIndex(o.Key, ":")])
	}
	want := []string{"unclosed:mgr:" + d.key(), "unclosed:solo:" + a.key(), "unclosed:task:" + c.key()}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	// Not read since the merge: said at a later round.
	refs[a.key()] = refNote{State: "Todo", Type: "unstarted", At: old}
	if left := unclosed(own, project, alone, refs, map[string]merge{"solo": {At: old}}, now); len(left) != 0 {
		t.Fatalf("named before Linear was asked again: %+v", left)
	}
	var l intakeList
	if l.add("x is open", "ws", a.URL, "unclosed:k", now) == 0 || l.add("x is open", "ws", a.URL, "unclosed:k", now) != 0 {
		t.Error("said twice, or not at all")
	}
}

// From the phone, what Linear answered is asked once and kept a while,
// and never an error.
func TestSeen(t *testing.T) {
	linearSeenFile = filepath.Join(t.TempDir(), "seen.json")
	defer func() { linearSeenFile = "" }()
	asked := 0
	get := func() (linearProject, error) {
		asked++
		if asked == 1 {
			return linearProject{}, fmt.Errorf("no answer")
		}
		return linearProject{ID: "p", Name: "PQ", Content: "long"}, nil
	}
	if _, err := seen("project x", get); err == nil {
		t.Fatal("an error was taken as an answer")
	}
	for range 3 {
		if p, err := seen("project x", get); err != nil || p.Name != "PQ" || p.Content != "long" {
			t.Fatalf("%+v %v", p, err)
		}
	}
	if asked != 2 {
		t.Fatalf("asked %d times", asked)
	}
	if st, err := os.Stat(linearSeenFile); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("kept as %v %v", st, err)
	}
	forgetSeen()
	if _, _ = seen("project x", get); asked != 3 {
		t.Fatalf("after a change it was not asked again: %d", asked)
	}
	// With nowhere to keep it, every time is asked.
	linearSeenFile = ""
	_, _ = seen("project x", get)
	if _, _ = seen("project x", get); asked != 5 {
		t.Fatalf("kept with nowhere to keep it: %d", asked)
	}
}

// What was posted before drafts could change things keeps its key; a long
// text keeps the links inside it; and a description changed on Linear
// since it was shown is not replaced.
func TestLinearOpsKept(t *testing.T) {
	const proj = "https://linear.app/acme/project/pq-0a1b2c3d4e5f"
	pt, _ := linearRef(proj)
	plainNote := linearNote{To: pt, Health: "onTrack", Body: "All good."}
	sum := sha256.Sum256([]byte(pt.key() + "\x00onTrack\x00All good."))
	if plainNote.key() != "linear:"+hex.EncodeToString(sum[:8]) {
		t.Error("an update posted before would be offered again")
	}
	notes := parseLinearNotes("linear-x.md", strings.Join([]string{
		proj, "set description", "", "Overview.", "## Issues", "- https://linear.app/acme/issue/ENG-12", "", "* https://linear.app/acme/issue/ENG-13", "## Risks", "None.",
		proj, "create issue: B",
		"- " + proj, "create issue: C", "text",
		"https://linear.app/acme/issue/ENG-12", "create issue: only words here", "- https://linear.app/acme/issue/ENG-14", "split here",
	}, "\n"))
	if len(notes) != 5 || notes[0].Op != "content" || !strings.Contains(notes[0].Body, "ENG-13") || !strings.HasSuffix(notes[0].Body, "None.") ||
		notes[1].Title != "B" || notes[2].Title != "C" || notes[2].Body != "text" ||
		notes[3].Op != "" || notes[3].Body != "create issue: only words here" || notes[4].To.ID != "ENG-14" {
		t.Fatalf("%d drafts: %+v", len(notes), notes)
	}

	content, writes := "old long text", 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&q)
		if strings.Contains(q.Query, "projectUpdate(") {
			writes++
			fmt.Fprint(w, `{"data":{"projectUpdate":{"success":true,"project":{"url":"`+proj+`"}}}}`)
			return
		}
		b, _ := json.Marshal(content)
		fmt.Fprint(w, `{"data":{"project":{"id":"aaaaaaaa-1111-2222-3333-444455556666","name":"PQ","url":"`+proj+`","description":"","content":`+string(b)+`,"teams":{"nodes":[]}}}}`)
	}))
	defer api.Close()
	ctx := context.Background()
	p, err := planLinear(ctx, api.URL, "readkey", notes[0], false)
	if err != nil || p.seen != "old long text" {
		t.Fatalf("%+v %v", p, err)
	}
	content = "a colleague's new text"
	if _, _, err := p.do(ctx, "writekey", "mine"); err == nil || !strings.Contains(err.Error(), "changed on Linear") || writes != 0 {
		t.Fatalf("a text never shown was replaced: %v, %d writes", err, writes)
	}
	later, _ := planLinear(ctx, api.URL, "readkey", notes[0], false)
	if askID(notes[0].key(), later.seen) == askID(notes[0].key(), p.seen) {
		t.Error("a yes to the old text holds for the new one")
	}
	if _, _, err := later.do(ctx, "writekey", "mine"); err != nil || writes != 1 {
		t.Fatalf("%v, %d writes", err, writes)
	}
}

// What a git index holds is printed without what git notes of the files'
// times, and differs once a file is added.
func TestIndexPrint(t *testing.T) {
	entry := func(ctime byte, sha byte, name string) []byte {
		e := make([]byte, 62)
		e[0], e[27], e[40] = ctime, 0o44, sha
		e[61] = byte(len(name))
		e = append(e, name...)
		return append(e, make([]byte, 8-len(e)%8)...)
	}
	index := func(es ...[]byte) []byte {
		b := []byte{'D', 'I', 'R', 'C', 0, 0, 0, 2, 0, 0, 0, byte(len(es))}
		for _, e := range es {
			b = append(b, e...)
		}
		return append(b, make([]byte, 20)...)
	}
	base := indexPrint(index(entry(1, 7, "a.go"), entry(1, 8, "dir/b.go")))
	if base != indexPrint(index(entry(9, 7, "a.go"), entry(5, 8, "dir/b.go"))) {
		t.Error("a look at the files changed the print")
	}
	if base == indexPrint(index(entry(1, 7, "a.go"), entry(1, 8, "dir/b.go"), entry(1, 9, "new.sh"))) || base == indexPrint(index(entry(1, 7, "a.go"), entry(1, 6, "dir/b.go"))) {
		t.Error("a file added or changed in the index is not seen")
	}
	if indexPrint([]byte("junk")) != sha256.Sum256([]byte("junk")) {
		t.Error("what is not read as an index is not printed whole")
	}
}
