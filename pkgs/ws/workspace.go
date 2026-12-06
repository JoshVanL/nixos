package main

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// The Claude Code settings a new workspace gets. Pushing and anything that
// publishes are denied: sessions draft, the user posts.
const workspaceSettings = `{
  "askUserQuestionTimeout": "never",
  "permissions": {
    "allow": [
      "Bash(git *)",
      "Bash(gh *)",
      "Bash(nix *)",
      "Bash(make *)",
      "Bash(go *)",
      "Bash(cargo *)",
      "Bash(rustc *)",
      "Bash(python *)",
      "Bash(python3 *)",
      "Bash(node *)",
      "Bash(npm *)",
      "Bash(npx *)",
      "Bash(grep *)",
      "Bash(rg *)",
      "Bash(ls *)",
      "Bash(ls)",
      "Bash(find *)",
      "Bash(find)",
      "Bash(head *)",
      "Bash(head)",
      "Bash(tail *)",
      "Bash(tail)",
      "Bash(protoc-gen-go)",
      "Bash(protoc-gen-go *)",
      "Edit",
      "Write",
      "WebSearch",
      "WebFetch"
    ],
    "deny": [
      "Bash(git push *)",
      "Bash(git push)",
      "Bash(gh pr create *)",
      "Bash(gh pr merge *)",
      "Bash(gh release *)",
      "Bash(gh repo create *)",
      "Bash(gh issue create *)"
    ]
  }
}
`

// forkOwner is whose forks get a "fork" remote on each clone.
const forkOwner = "joshvanl"

// workspace creates or reuses the workspace with this name under root (a
// random name when empty), clones the given repos and repo groups that are
// not there yet, and returns its directory. Progress goes to stderr.
func workspace(cfg config, root, name string, repos []string) (string, error) {
	if name == "" {
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		name = strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	}
	if strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("unknown option: %s", name)
	}
	if name == controlName || strings.ContainsAny(name, "/") {
		return "", fmt.Errorf("a workspace cannot be named %q", name)
	}
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	var all []string
	for _, r := range repos {
		if g, ok := cfg.Groups[r]; ok {
			all = append(all, g...)
		} else {
			all = append(all, r)
		}
	}
	// All of them before any clone starts: a typo must not leave clones
	// running behind an error.
	for _, repo := range all {
		if owner, reponame, ok := strings.Cut(repo, "/"); !ok || owner == "" || reponame == "" || strings.Contains(reponame, "/") {
			return "", fmt.Errorf("%q is neither a repo group nor owner/repo", repo)
		}
	}
	var wg sync.WaitGroup
	failed := make(chan string, len(all))
	for _, repo := range all {
		owner, reponame, _ := strings.Cut(repo, "/")
		repodir := filepath.Join(dir, reponame)
		if _, err := os.Stat(repodir); err == nil {
			fmt.Fprintf(os.Stderr, ">> Skipping %s: %s already exists\n", repo, repodir)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			steps := [][]string{{"clone", "--no-single-branch", "--depth", "1", "https://github.com/" + repo, repodir}}
			if owner != forkOwner {
				steps = append(steps, []string{"-C", repodir, "remote", "add", "fork", "git@github.com:" + forkOwner + "/" + reponame + ".git"})
			}
			for _, s := range steps {
				fmt.Fprintf(os.Stderr, ">> git %s\n", strings.Join(s, " "))
				c := exec.Command("git", s...)
				c.Stdout, c.Stderr = os.Stderr, os.Stderr
				if err := c.Run(); err != nil {
					failed <- repo
					return
				}
			}
		}()
	}
	wg.Wait()
	close(failed)
	var bad []string
	for r := range failed {
		bad = append(bad, r)
	}
	if len(bad) > 0 {
		return "", fmt.Errorf("failed to clone %s", strings.Join(bad, ", "))
	}

	// Never overwritten: the user and the sessions edit both.
	settings := filepath.Join(dir, ".claude", "settings.json")
	if _, err := os.Stat(settings); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(settings, []byte(workspaceSettings), 0o644); err != nil {
			return "", err
		}
	}
	if md := filepath.Join(dir, "CLAUDE.md"); cfg.ClaudeMD != "" {
		if _, err := os.Stat(md); os.IsNotExist(err) {
			b, err := os.ReadFile(cfg.ClaudeMD)
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(md, b, 0o644); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}
