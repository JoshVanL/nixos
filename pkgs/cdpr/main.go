// cdpr checks out a GitHub pull request in a cdgo workspace, to review it
// locally.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

func main() {
	var (
		sandbox bool
		cwdFile string
	)
	root := &cobra.Command{
		Use:   "cdpr <pr>",
		Short: "Check out a GitHub pull request in a cdgo workspace, to review it locally",
		Long: `cdpr clones the repo of a pull request into the cdgo workspace
~/sandbox/workspace/<repo>-pr-<number>, checks out the pull request, and prints
a summary with the command that diffs it against its base branch.

The clone keeps the full history, so that diff works. Running cdpr again on the
same pull request reuses the clone and pulls in new commits.`,
		Example: `  cdpr https://github.com/dapr/kit/pull/173
  cdpr dapr/kit#173
  cdpr --sandbox dapr/kit#173`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, args []string) error {
			owner, repo, n, err := parsePR(args[0])
			if err != nil {
				return err
			}

			var sandboxPath string
			if sandbox {
				if sandboxPath, err = exec.LookPath("ws"); err != nil {
					return errors.New("ws, which runs the sandboxes, is not installed")
				}
			}

			dir, ws, err := checkout(owner, repo, n)
			if err != nil {
				return err
			}

			if sandbox {
				// ws keeps one sandbox per workspace and shows the one running.
				return syscall.Exec(sandboxPath, []string{"ws", "sandbox", ws}, os.Environ())
			}
			if cwdFile != "" {
				return os.WriteFile(cwdFile, []byte(dir), 0o600)
			}
			return nil
		},
	}
	// Nothing completes but flags, and zsh completion would call the cdpr
	// shell function rather than this binary.
	root.CompletionOptions.DisableDefaultCmd = true
	root.Flags().BoolVarP(&sandbox, "sandbox", "s", false, "enter cdgo-sandbox for the workspace after checkout")
	root.Flags().StringVar(&cwdFile, "cwd-file", "", "write the repo directory to this file, for the cdpr shell function to cd into")
	_ = root.Flags().MarkHidden("cwd-file")

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

var (
	urlRE   = regexp.MustCompile(`^https://github\.com/([\w.-]+)/([\w.-]+)/pull/(\d+)(?:[/?#].*)?$`)
	shortRE = regexp.MustCompile(`^([\w.-]+)/([\w.-]+)#(\d+)$`)
)

// parsePR reads a pull request URL, or owner/repo#number.
func parsePR(arg string) (owner, repo string, n int, err error) {
	m := urlRE.FindStringSubmatch(arg)
	if m == nil {
		m = shortRE.FindStringSubmatch(arg)
	}
	if m == nil {
		return "", "", 0, fmt.Errorf("%q is not a pull request URL or owner/repo#number", arg)
	}
	for _, name := range m[1:3] {
		if name == "." || name == ".." {
			return "", "", 0, fmt.Errorf("%q is not an owner or repo name", name)
		}
	}
	if n, err = strconv.Atoi(m[3]); err != nil {
		return "", "", 0, fmt.Errorf("%q is not a pull request number", m[3])
	}
	return m[1], m[2], n, nil
}

// httpsConfig is git config that keeps a review clone on HTTPS with a token.
// The user's own config may send an owner's private repos over SSH, which
// with a hardware key asks for its PIN and a touch on every connection, and
// a blobless clone connects again for each batch of files it needs. The
// identity rewrite wins over the user's rule by being one character longer.
// The token is the owner's sandbox token when one is configured, else the
// sandbox's general one, else on the host gh's own.
func httpsConfig(owner string) []string {
	url := "https://github.com/" + owner + "/"
	token := `${GH_TOKEN:-$(gh auth token 2>/dev/null)}`
	if v := ownerToken(owner); v != "" {
		token = "${" + v + ":-" + token + "}"
	}
	return []string{
		"url." + url + ".insteadOf=" + url,
		`credential.https://github.com.helper=!f() { echo username=x-access-token; echo "password=` + token + `"; }; f`,
	}
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ownerToken is the environment variable holding the token for an owner's
// private repos, from the settings ws shares (modules/shell/cdgo), or "".
func ownerToken(owner string) string {
	path := os.Getenv("WS_CONFIG")
	if path == "" {
		path = "/etc/ws/config.json"
	}
	var cfg struct {
		OwnerTokens map[string]string `json:"ownerTokens"`
	}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	// It goes into a shell snippet.
	if v := cfg.OwnerTokens[owner]; envName.MatchString(v) {
		return v
	}
	return ""
}

// checkout clones the repo into its cdgo workspace if needed, checks out the
// pull request, and prints its summary. It returns the repo and workspace
// directories.
func checkout(owner, repo string, n int) (dir, ws string, err error) {
	nwo, num := owner+"/"+repo, strconv.Itoa(n)

	// ws sets up the workspace, with its CLAUDE.md and Claude settings, and
	// prints its directory.
	out, err := output("", "ws", "workspace", repo+"-pr-"+num)
	if err != nil {
		return "", "", err
	}
	ws = strings.TrimSpace(string(out))
	dir = filepath.Join(ws, repo)

	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		// Blobless rather than shallow, so the pull request can be diffed
		// against its base.
		args := []string{"clone", "--filter=blob:none"}
		for _, c := range httpsConfig(owner) {
			args = append(args, "-c", c) // clone also saves these in the new repo
		}
		if err := run("", "git", append(args, "https://github.com/"+nwo, dir)...); err != nil {
			return "", "", err
		}
	} else if err != nil {
		return "", "", err
	} else {
		// Clones from before these settings existed.
		for _, c := range httpsConfig(owner) {
			k, v, _ := strings.Cut(c, "=")
			if err := run(dir, "git", "config", k, v); err != nil {
				return "", "", err
			}
		}
	}

	if err := run(dir, "gh", "pr", "checkout", num, "-R", nwo); err != nil {
		return "", "", err
	}

	out, err = output(dir, "gh", "pr", "view", num, "-R", nwo, "--json",
		"title,author,baseRefName,headRefName,changedFiles,additions,deletions")
	if err != nil {
		return "", "", err
	}
	var pr struct {
		Title  string
		Author struct {
			Login string
		}
		BaseRefName, HeadRefName           string
		ChangedFiles, Additions, Deletions int
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return "", "", fmt.Errorf("gh pr view: %w", err)
	}

	// Keeps origin/<base> current for the diff when cdpr runs again later.
	if err := run(dir, "git", "fetch", "origin", pr.BaseRefName); err != nil {
		return "", "", err
	}

	files := "files"
	if pr.ChangedFiles == 1 {
		files = "file"
	}
	fmt.Printf("%s#%d  %s\n", nwo, n, pr.Title)
	fmt.Printf("by %s  %s -> %s  %d %s, +%d -%d\n",
		pr.Author.Login, pr.HeadRefName, pr.BaseRefName, pr.ChangedFiles, files, pr.Additions, pr.Deletions)
	fmt.Printf("review: git diff origin/%s...HEAD\n", pr.BaseRefName)
	return dir, ws, nil
}

// run runs a command in dir with its output on stderr, keeping stdout for the
// summary.
func run(dir, name string, args ...string) error {
	fmt.Fprintf(os.Stderr, ">> %s %s\n", name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// output runs a command in dir and returns its stdout.
func output(dir, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}
