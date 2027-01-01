package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A staged review is what a session's draft-pr-review skill writes for a
// pull request: a directory at the top of the workspace named for the pull
// request (pr4723-review), holding body.md, the summary, and a file per
// inline comment whose first line is path:LINE on the new side of the diff.
// The session cannot create it on GitHub; `ws post` does, as a draft only
// the user sees, for them to read in the browser and submit there.
type stagedReview struct {
	Dir      string
	Body     string
	Comments []stagedComment
}

type stagedComment struct {
	Path string `json:"path"`
	Line int    `json:"line"` // the last line of a range
	Side string `json:"side"`
	Body string `json:"body"`
	// A comment on a range of lines, which a multi-line suggestion needs.
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
}

// createdMark is the file left in a staged review once it is on GitHub, so
// it is not offered again.
const createdMark = ".created-on-github"

// path:LINE, or path:START-END.
var stagedTarget = regexp.MustCompile(`^(\S.*):(\d+)(?:-(\d+))?$`)

// findStagedReview reads the review staged for pull request num in a
// workspace, if there is one that has not been created yet.
func findStagedReview(workspace, num string) (stagedReview, bool) {
	for _, dir := range reviewDirs(workspace, num) {
		// A folder of the workspace itself: a link would have what it
		// points to read, and marked, in its place.
		if reviewSettled(dir) || !realDir(dir) {
			continue
		}
		rv := stagedReview{Dir: dir}
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		slices.Sort(files)
		for _, f := range files {
			b, err := readOwn(f, draftMax)
			if err != nil {
				continue
			}
			if filepath.Base(f) == "body.md" {
				rv.Body = strings.TrimSpace(string(b))
				continue
			}
			first, rest, _ := strings.Cut(string(b), "\n")
			m := stagedTarget.FindStringSubmatch(strings.TrimSpace(first))
			if m == nil || strings.TrimSpace(rest) == "" {
				continue // not a comment: notes the session left beside them
			}
			c := stagedComment{Path: m[1], Side: "RIGHT", Body: strings.TrimSpace(rest)}
			c.Line, _ = strconv.Atoi(m[2])
			if m[3] != "" {
				end, _ := strconv.Atoi(m[3])
				if end <= c.Line {
					continue // not a range GitHub takes
				}
				c.StartLine, c.StartSide, c.Line = c.Line, "RIGHT", end
			}
			rv.Comments = append(rv.Comments, c)
		}
		if len(rv.Comments) > 0 || rv.Body != "" {
			return rv, true
		}
	}
	return stagedReview{}, false
}

// create makes the review on GitHub without an event, which leaves it
// pending: a draft only its author sees until they submit it.
func (rv stagedReview) create(repo, num string) error {
	// Nothing of it names Claude as an author or links to a session.
	if err := attributionIn("the review's summary", rv.Body); err != nil {
		return err
	}
	for _, c := range rv.Comments {
		if err := attributionIn(fmt.Sprintf("the review's comment on %s:%d", c.Path, c.Line), c.Body); err != nil {
			return err
		}
	}
	var pr struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := ghJSON(&pr, "repos/"+repo+"/pulls/"+num); err != nil {
		return err
	}
	// A review may be its summary alone; GitHub refuses a null list.
	req := map[string]any{"commit_id": pr.Head.SHA}
	if len(rv.Comments) > 0 {
		req["comments"] = rv.Comments
	}
	if rv.Body != "" {
		req["body"] = rv.Body
	}
	b, _ := json.Marshal(req)
	cmd := exec.Command("gh", "api", "-X", "POST", "repos/"+repo+"/pulls/"+num+"/reviews", "--input", "-")
	cmd.Stdin = bytes.NewReader(b)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(rv.Comments) > 0 && (strings.Contains(msg, "422") || strings.Contains(msg, "Unprocessable")) {
			msg = "GitHub refused the review: an inline comment points at a line the pull request does not change (HTTP 422)."
			if bad := misplaced(rv.Comments, repo, num); len(bad) > 0 {
				msg += fmt.Sprintf("\nOf its %d comments, these cannot be placed at the pull request's newest commit:\n  %s", len(rv.Comments), strings.Join(bad, "\n  "))
			}
			msg += "\nGitHub takes inline comments only on lines the pull request changes, or shows around them. Tell the session which (o opens it): it can move each to a changed line, or put it in the summary."
		}
		return fmt.Errorf("%s", msg)
	}
	var made struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(out, &made)
	return writeMark(filepath.Join(rv.Dir, createdMark), fmt.Sprintf("review %d\n", made.ID))
}

// rightLines is the lines of the new side of a file that its patch shows:
// those GitHub takes an inline comment on.
func rightLines(patch string) map[int]bool {
	out := map[int]bool{}
	at := 0
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			// @@ -a,b +c,d @@
			if _, rest, ok := strings.Cut(l, "+"); ok {
				n, _, _ := strings.Cut(rest, " ")
				n, _, _ = strings.Cut(n, ",")
				at, _ = strconv.Atoi(n)
			}
		case at == 0 || strings.HasPrefix(l, "-") || strings.HasPrefix(l, `\`):
		default: // added, or shown around what changed
			out[at] = true
			at++
		}
	}
	return out
}

// misplaced says, for each comment GitHub would refuse, where it points
// and why: by the pull request's files as they are now. Empty when all
// can be placed, or when GitHub could not be asked.
func misplaced(comments []stagedComment, repo, num string) []string {
	var pages [][]struct {
		Filename string `json:"filename"`
		Patch    string `json:"patch"`
	}
	if err := ghJSON(&pages, "--paginate", "--slurp", "repos/"+repo+"/pulls/"+num+"/files?per_page=100"); err != nil {
		return nil
	}
	lines, shown := map[string]map[int]bool{}, map[string]bool{}
	for _, p := range pages {
		for _, f := range p {
			lines[f.Filename], shown[f.Filename] = rightLines(f.Patch), f.Patch != ""
		}
	}
	var out []string
	for _, c := range comments {
		at := fmt.Sprintf("%s:%d", plain(c.Path), c.Line)
		ok, changed := lines[c.Path]
		switch {
		case !changed:
			out = append(out, at+": the pull request does not change this file")
		case !shown[c.Path]: // too large for GitHub to give its changes: not told apart here
		case !ok[c.Line]:
			out = append(out, at+": that line is not among the lines it changes or shows around them")
		case c.StartLine > 0 && !ok[c.StartLine]:
			out = append(out, fmt.Sprintf("%s: the range starts at line %d, which is outside what it changes", at, c.StartLine))
		}
	}
	return out
}

// reviewDirs are the folders of a workspace that hold the review staged
// for a pull request: the one named for it, pr<number>-review, and no
// other. A folder with more to its name (pr12-review-round1, a copy put
// aside) is an archive of what was posted, and is never posted again.
func reviewDirs(workspace, num string) []string {
	var out []string
	es, _ := os.ReadDir(workspace)
	for _, e := range es {
		if m := reviewDirName.FindStringSubmatch(e.Name()); m != nil && m[1] == num {
			out = append(out, filepath.Join(workspace, e.Name()))
		}
	}
	slices.Sort(out)
	return out
}

var reviewDirName = regexp.MustCompile(`^(?i:pr)[-_]?(\d+)[-_](?i:review)$`)

// restagedUnder reports a review folder that was created on GitHub and
// has had a comment written into it since: a next round written into the
// folder of the last, which its mark keeps from being offered. "" for none.
func restagedUnder(workspace, num string) string {
	for _, dir := range reviewDirs(workspace, num) {
		mark, err := os.Lstat(filepath.Join(dir, createdMark))
		if err != nil {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		for _, f := range files {
			if fi, err := os.Lstat(f); err == nil && fi.ModTime().After(mark.ModTime().Add(time.Minute)) {
				return dir
			}
		}
	}
	return ""
}

// reviewDirsAny is reviewDirs for every pull request of a workspace.
func reviewDirsAny(workspace string) []string {
	var out []string
	es, _ := os.ReadDir(workspace)
	for _, e := range es {
		if reviewDirName.MatchString(e.Name()) {
			out = append(out, filepath.Join(workspace, e.Name()))
		}
	}
	slices.Sort(out)
	return out
}
