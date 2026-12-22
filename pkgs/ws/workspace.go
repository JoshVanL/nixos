package main

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	if hostHolder(name) || name == "." || name == ".." || strings.ContainsAny(name, "/") {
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
	// A repo named twice (directly and through a group, or by two groups)
	// is cloned once.
	byDir := map[string]string{}
	var once []string
	for _, repo := range all {
		owner, reponame, ok := strings.Cut(repo, "/")
		if !ok || owner == "" || reponame == "" || strings.Contains(reponame, "/") {
			return "", fmt.Errorf("%q is neither a repo group nor owner/repo", repo)
		}
		switch other, seen := byDir[reponame]; {
		case seen && other != repo:
			return "", fmt.Errorf("%s and %s would both be cloned into %s", other, repo, reponame)
		case !seen:
			byDir[reponame] = repo
			once = append(once, repo)
		}
	}
	all = once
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
			// An owner with a token clones over HTTPS with it from the
			// start: left to the user's git config it would go over SSH,
			// and ask for the hardware key.
			clone := []string{"clone"}
			for _, kv := range httpsConfig(cfg, owner) {
				clone = append(clone, "-c", kv[0]+"="+kv[1])
			}
			steps := [][]string{append(clone, "--no-single-branch", "--depth", "1", "https://github.com/"+repo, repodir)}
			if fork := forkOf(cfg, repo); fork != "" {
				steps = append(steps, []string{"-C", repodir, "remote", "add", "fork", fork})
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
		refreshTemplate(cfg, dir) // records that the copy is ws's own
	}
	return dir, nil
}

// privateOverHTTPS keeps the clones of owners with a token (private repos)
// on HTTPS with that token, in every clone of the workspace at dir. The
// user's own git config sends such owners over SSH, which a sandbox cannot
// use (it has no key) and which on the host asks for the hardware key on
// every connection. The "fork" remote is left alone: pushing is the user's.
//
// The rewrite of the owner's URL to itself wins over the user's rule by
// being one character longer. The token is the owner's in a sandbox, and
// gh's own on the host. cdpr sets the same on its review clones.
func privateOverHTTPS(cfg config, dir string) {
	configs, _ := filepath.Glob(filepath.Join(dir, "*", ".git", "config"))
	for _, f := range configs {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for owner, env := range cfg.OwnerTokens {
			url := "https://github.com/" + owner + "/"
			if !strings.Contains(string(b), "github.com/"+owner+"/") && !strings.Contains(string(b), "github.com:"+owner+"/") {
				continue
			}
			if strings.Contains(string(b), `[url "`+url+`"]`) || !envName.MatchString(env) {
				continue
			}
			clone := filepath.Dir(filepath.Dir(f))
			for _, kv := range httpsConfig(cfg, owner) {
				k, v := kv[0], kv[1]
				if out, err := exec.Command("git", "-C", clone, "config", k, v).CombinedOutput(); err != nil {
					fmt.Fprintf(os.Stderr, "ws: %s: git config %s: %s\n", clone, k, strings.TrimSpace(string(out)))
				}
			}
		}
	}
}

// httpsConfig is the git config that keeps an owner's repos on HTTPS with
// its token, or nothing for an owner that has none.
func httpsConfig(cfg config, owner string) [][2]string {
	for o, env := range cfg.OwnerTokens {
		if !strings.EqualFold(o, owner) || !envName.MatchString(env) {
			continue
		}
		url := "https://github.com/" + o + "/"
		return [][2]string{
			{"url." + url + ".insteadOf", url},
			{"credential.https://github.com.helper", `!f() { echo username=x-access-token; echo "password=${` + env + `:-${GH_TOKEN:-$(gh auth token 2>/dev/null)}}"; }; f`},
		}
	}
	return nil
}

// envName is a name that is safe to put in a shell snippet.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// forkOf is the address of the user's fork of a repository (owner/name),
// for its "fork" remote: "" with no forks configured, or for a repository
// that is the user's own. A fork has its upstream's name unless the
// configuration says what it is called (forkNames).
func forkOf(cfg config, repo string) string {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || cfg.ForkOwner == "" || strings.EqualFold(owner, cfg.ForkOwner) {
		return ""
	}
	for up, called := range cfg.ForkNames {
		if strings.EqualFold(up, repo) && called != "" {
			name = called
		}
	}
	return "git@github.com:" + cfg.ForkOwner + "/" + name + ".git"
}

// onGitHub reads the owner and name out of a repository's address.
var onGitHub = regexp.MustCompile(`^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([\w.-]+)/([\w.-]+?)(?:\.git)?/?$`)

// forkFixed is the address to push to for a clone's remote at url, whose
// origin is at origin. It is url, but for a clone made before its fork's
// own name was configured: its remote still says the fork is called as
// the upstream is, and that is put right here, since the remote in the
// clone is not ws's to rewrite.
func forkFixed(cfg config, origin, url string) string {
	o, u := onGitHub.FindStringSubmatch(origin), onGitHub.FindStringSubmatch(url)
	if o == nil || u == nil {
		return url
	}
	fork := forkOf(cfg, o[1]+"/"+o[2])
	if fork == "" || !strings.EqualFold(u[1], cfg.ForkOwner) || !strings.EqualFold(u[2], o[2]) {
		return url
	}
	return fork
}
