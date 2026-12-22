package main

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The ci step, carried out: a session that says the user must act on CI
// (--do ci) means one of two things, and ws does either from what GitHub
// says of the pull request's newest commit, never from a command the
// session wrote. Failed runs are run again on the user's Enter, which is
// the yes for it: it changes nothing but CI. Runs that wait for approval
// (a first contribution from a fork) run someone else's code, so those are
// shown with their author and asked for.

var regexpSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// ciAPI is gh api, decoded. A variable so that tests reach no GitHub.
var ciAPI = ghJSON

type ciRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Attempt    int    `json:"run_attempt"`
	Event      string `json:"event"`
	Workflow   int64  `json:"workflow_id"`
	URL        string `json:"html_url"`
}

// ciState is what the workflow runs at a pull request's newest commit
// need: those that failed, those that wait for approval, and the rest by
// how they stand.
type ciState struct {
	SHA, Author string
	Closed      bool
	Again       []ciRun
	Approve     []ciRun
	Running     int
	Passed      int
}

// ciMost is how many runs one step runs again or approves.
const ciMost = 30

func ciRead(pr string) (ciState, error) {
	var s ciState
	m := prRE.FindStringSubmatch(pr)
	if m == nil {
		return s, fmt.Errorf("%q is not a pull request", pr)
	}
	repo := m[1] + "/" + m[2]
	var pull struct {
		State string `json:"state"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := ciAPI(&pull, "repos/"+repo+"/pulls/"+m[3]); err != nil {
		return s, err
	}
	s.SHA, s.Author, s.Closed = pull.Head.SHA, pull.User.Login, pull.State != "open"
	if !regexpSHA.MatchString(s.SHA) {
		return s, fmt.Errorf("%s: GitHub named no newest commit", pr)
	}
	var runs struct {
		Runs []ciRun `json:"workflow_runs"`
	}
	if err := ciAPI(&runs, "repos/"+repo+"/actions/runs?head_sha="+s.SHA+"&per_page=100"); err != nil {
		return s, err
	}
	// Only the pull request's own runs: a push, a tag or a release at the
	// same commit is not its CI. And of each workflow the newest run: one
	// that failed and has since passed, or runs again, needs nothing.
	newest := map[int64]ciRun{}
	for _, r := range runs.Runs {
		if r.Event != "pull_request" && r.Event != "pull_request_target" {
			continue
		}
		if o, ok := newest[r.Workflow]; !ok || r.ID > o.ID {
			newest[r.Workflow] = r
		}
	}
	latest := make([]ciRun, 0, len(newest))
	for _, r := range newest {
		latest = append(latest, r)
	}
	slices.SortFunc(latest, func(a, b ciRun) int { return cmp.Compare(a.ID, b.ID) })
	for _, r := range latest {
		switch {
		case r.ID <= 0:
		case r.Conclusion == "action_required":
			s.Approve = append(s.Approve, r)
		case r.Status != "completed":
			s.Running++
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "cancelled" || r.Conclusion == "startup_failure":
			s.Again = append(s.Again, r)
		case r.Conclusion == "success":
			s.Passed++
		}
	}
	return s, nil
}

// ciStep carries out the ci step for a pull request. It gives what to
// tell its session ("" for nothing), and whether the step is left undone.
func ciStep(out io.Writer, ask func(prompt string) string, pr string) (note string, left bool, err error) {
	m := prRE.FindStringSubmatch(pr)
	s, err := ciRead(pr)
	if err != nil {
		return "", true, err
	}
	repo := m[1] + "/" + m[2]
	fmt.Fprintf(out, "CI of %s at %s: %d failed, %d waiting for approval, %d running, %d passed.\n", pr, s.SHA[:min(len(s.SHA), 9)], len(s.Again), len(s.Approve), s.Running, s.Passed)
	if s.Closed {
		fmt.Fprintln(out, "It is merged or closed: nothing is run again.")
		return "the pull request " + pr + " is merged or closed, so nothing of its CI was run again", false, nil
	}
	if len(s.Again)+len(s.Approve) > ciMost {
		fmt.Fprintf(out, "%sMore than %d runs need something: that is not done in one step. Look at it on GitHub.%s\n", red, ciMost, reset)
		return "", true, nil
	}
	var did []string
	failed := 0
	for _, r := range s.Again {
		what := plain(r.Name)
		if r.Attempt > 1 {
			what += fmt.Sprintf(" (it failed on attempt %d)", r.Attempt)
		}
		if e := ciAPI(nil, "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/rerun-failed-jobs", repo, r.ID)); e != nil {
			failed++
			fmt.Fprintf(out, "%sNot run again: %s: %s%s\n  %s\n", red, what, one(plain(e.Error()), 200), reset, link(r.URL))
			continue
		}
		fmt.Fprintf(out, "%sRunning its failed jobs again:%s %s\n", green, reset, what)
		did = append(did, "the failed jobs of "+plain(r.Name)+" run again")
	}
	if len(s.Approve) > 0 {
		fmt.Fprintf(out, "\n%s%d runs wait for approval%s: they run the code of %s on this repository's CI.\n", bold, len(s.Approve), reset, plain(s.Author))
		for _, r := range s.Approve {
			fmt.Fprintf(out, "  %s\n", plain(r.Name))
		}
		a := ask("Approve them, in your name? [y]es  [n]o: ")
		if a != "y" && a != "yes" {
			fmt.Fprintln(out, "Not approved.")
			left = true
		} else {
			for _, r := range s.Approve {
				if e := ciAPI(nil, "-X", "POST", fmt.Sprintf("repos/%s/actions/runs/%d/approve", repo, r.ID)); e != nil {
					failed++
					fmt.Fprintf(out, "%sNot approved: %s: %s%s\n  %s\n", red, plain(r.Name), one(plain(e.Error()), 200), reset, link(r.URL))
					continue
				}
				fmt.Fprintf(out, "%sApproved:%s %s\n", green, reset, plain(r.Name))
				did = append(did, "the run "+plain(r.Name)+" approved")
			}
		}
	}
	switch {
	case len(did) > 0:
		note = "on " + pr + ", " + strings.Join(did, "; ") + ". CI runs now: say that you wait on it (ws status waiting ... --on ci --pr " + pr + ")"
	case len(s.Again)+len(s.Approve) == 0 && s.Running > 0:
		fmt.Fprintln(out, "Nothing failed and nothing waits for approval: it is still running.")
		note = "nothing of the CI of " + pr + " needs the user now: no run at its newest commit failed or waits for approval, and " + fmt.Sprint(s.Running) + " are running. Say where it stands with ws status"
	case len(s.Again)+len(s.Approve) == 0:
		fmt.Fprintln(out, "Nothing failed and nothing waits for approval at its newest commit.")
		note = "nothing of the CI of " + pr + " needs the user now: no workflow run at its newest commit failed or waits for approval. If it is something else (a check that is not a workflow run, a run on another commit), say exactly what and where with ws status; otherwise say where it stands"
	}
	return note, left || failed > 0, nil
}

// ci is ws ci: the ci step of a pull request, at the terminal.
func ci(w world, name string) error {
	pr, ok := prKey(name)
	if !ok {
		return fmt.Errorf("%q is not a pull request (owner/repo#number, or its URL)", name)
	}
	if !term(os.Stdin) || !term(os.Stdout) {
		return fmt.Errorf("ws ci acts on GitHub in your name, so it runs only on a terminal")
	}
	if err := loggedIn(); err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	note, left, err := ciStep(os.Stdout, func(prompt string) string {
		fmt.Print(prompt)
		s, _ := in.ReadString('\n')
		return strings.ToLower(strings.TrimSpace(s))
	}, pr)
	if err != nil {
		stepLeft("its CI could not be read")
		return err
	}
	if left {
		stepLeft("not all of its CI was dealt with")
	}
	// Its session is told, so that its status moves on: the one whose row
	// this was asked from, else the pull request's own.
	ws := ""
	if n := os.Getenv(postFromEnv); plainWorkspace(n) && dirID(filepath.Join(w.root, n)) != "" {
		ws = n
	} else if dir, err := pathOf(w, pr); err == nil {
		ws = workspaceOf(w.root, dir)
	}
	if note == "" || ws == "" {
		return nil
	}
	// Not one open in a window: what is sent would be typed into the
	// user's own line.
	if h, err := findHolder(w.root, ws); err == nil && h.Attached {
		fmt.Printf("Its session (%s) is open in a window, so it is not told: nothing is typed into a session you have open.\n", ws)
		return nil
	}
	home, _ := os.UserHomeDir()
	if e := send(w.root, w.sessionsDir, home, ws, "[ws] The user acted on CI: "+note+"."); e != nil {
		fmt.Printf("%sIts session was not told (%s).%s\n", dim, e, reset)
	} else {
		fmt.Printf("Its session (%s) is told.\n", ws)
	}
	return nil
}
