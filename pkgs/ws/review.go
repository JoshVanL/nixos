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
	dirs, _ := filepath.Glob(filepath.Join(workspace, "pr*"+num+"*review*"))
	slices.Sort(dirs)
	for _, dir := range dirs {
		// A folder of the workspace itself: a link would have what it
		// points to read, and marked, in its place.
		if _, err := os.Lstat(filepath.Join(dir, createdMark)); err == nil || !realDir(dir) {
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
			msg += "\nGitHub takes inline comments only on lines the pull request changes, at its newest commit. Have the session check the lines again (new commits may have moved them)."
		}
		return fmt.Errorf("%s", msg)
	}
	var made struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(out, &made)
	return os.WriteFile(filepath.Join(rv.Dir, createdMark), []byte(fmt.Sprintf("review %d\n", made.ID)), 0o644)
}
