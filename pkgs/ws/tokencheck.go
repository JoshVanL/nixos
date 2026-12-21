package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// Every sandbox is given tokens for GitHub, each read from a file when
// the sandbox starts (config, tokens). They are rotated now and then, and
// they expire. Two things follow, both handled here and in reload.go:
//
//   - A session that is running holds the token it started with. So a
//     changed token file counts as changed instructions (instructions):
//     idle sessions are restarted onto it, one at a time, as for a new
//     CLAUDE.md, and stopped ones get it when they next start.
//   - A token GitHub rejects, one about to expire, or a file that cannot
//     be read is said in the list, with the file to replace: until now a
//     session tripped on it first.

// tokenState is what is known of one token.
type tokenState struct {
	name, file string
	digest     string // of the token it was asked about
	unreadable bool   // its file is missing, cannot be read, or is empty
	rejected   bool
	expires    time.Time // zero for none known
}

// tokenSoon is how long before a token expires the list says so.
const tokenSoon = 7 * 24 * time.Hour

// How often GitHub is asked about the tokens, and how soon again when it
// could not be asked about one of them.
const (
	tokenAskEvery = time.Hour
	tokenAskRetry = 5 * time.Minute
)

// readToken is a token as its file holds it; "" when it cannot be read.
func readToken(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func tokenDigest(tok string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(tok)))[:16] }

// tokenNames is the configured tokens' names, in order.
func tokenNames(cfg config) []string {
	names := make([]string, 0, len(cfg.Tokens))
	for n := range cfg.Tokens {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// tokensReadable reports whether every token a sandbox is given can be
// read now, and names the first that cannot. A sandbox does not start
// without them, so nothing is restarted while one is missing: its file
// is likely being replaced at this moment.
func tokensReadable(cfg config) (bool, string) {
	for _, n := range tokenNames(cfg) {
		if readToken(cfg.Tokens[n]) == "" {
			return false, n
		}
	}
	return true, ""
}

// tokenDigests is the tokens as they are in their files now, as one word:
// when it differs from what was last asked about, GitHub is asked again.
func tokenDigests(cfg config) string {
	var b strings.Builder
	for _, n := range tokenNames(cfg) {
		b.WriteString(n + "=" + tokenDigest(readToken(cfg.Tokens[n])) + " ")
	}
	return b.String()
}

// forGitHub reports whether a configured token is one of GitHub's: the
// setting takes any variable, and another service's secret is not to be
// sent to GitHub.
func forGitHub(name, tok string) bool {
	if strings.HasPrefix(name, "GH_") || strings.HasPrefix(name, "GITHUB_") {
		return true
	}
	for _, p := range []string{"ghp_", "github_pat_", "gho_", "ghs_", "ghu_"} {
		if strings.HasPrefix(tok, p) {
			return true
		}
	}
	return false
}

// askToken asks GitHub about a token: a request that costs nothing of its
// allowance. A variable, for tests. ok is false when GitHub could not be
// asked, which says nothing of the token.
var askToken = func(ctx context.Context, tok string) (status int, expires string, ok bool) {
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/rate_limit", nil)
	if err != nil {
		return 0, "", false
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", "ws")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", false
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode, res.Header.Get("github-authentication-token-expiration"), true
}

// checkTokens asks GitHub about each of its tokens that the sandboxes
// are given. Only two answers say something of a token: 200, it works,
// and 401, it is rejected. With any other answer, or none, what was known
// of that same token (prev) stands, and unsure is true: it is to be asked
// again soon.
func checkTokens(cfg config, prev []tokenState) (states []tokenState, unsure bool) {
	for _, n := range tokenNames(cfg) {
		file := cfg.Tokens[n]
		tok := readToken(file)
		if tok == "" {
			states = append(states, tokenState{name: n, file: file, unreadable: true})
			continue
		}
		if !forGitHub(n, tok) {
			continue
		}
		st := tokenState{name: n, file: file, digest: tokenDigest(tok)}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		status, expires, ok := askToken(ctx, tok)
		cancel()
		if !ok || (status != http.StatusOK && status != http.StatusUnauthorized) {
			unsure = true
			if i := slices.IndexFunc(prev, func(p tokenState) bool { return p.name == n && p.digest == st.digest }); i >= 0 {
				states = append(states, prev[i])
			}
			continue
		}
		st.rejected = status == http.StatusUnauthorized
		// As GitHub writes it: "2026-12-31 10:00:00 UTC", or with an offset.
		for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
			if at, err := time.Parse(layout, expires); err == nil {
				st.expires = at
				break
			}
		}
		states = append(states, st)
	}
	return states, unsure
}

// tokenWarnings is what the list says of the tokens: one line for each
// that cannot be read, is rejected, has expired or is about to.
func tokenWarnings(states []tokenState, now time.Time) (warn []string) {
	for _, st := range states {
		on := st.expires.Local().Format("02/01/2006")
		switch left := st.expires.Sub(now); {
		case st.unreadable:
			warn = append(warn, fmt.Sprintf("! The token %s that sandboxes are given cannot be read, or is empty: no sandbox can start. Its file is %s", st.name, st.file))
		case st.rejected:
			warn = append(warn, fmt.Sprintf("! GitHub rejects the token %s that sandboxes are given: their sessions cannot read GitHub. Put a new one in %s", st.name, st.file))
		case !st.expires.IsZero() && left <= 0:
			warn = append(warn, fmt.Sprintf("! The GitHub token %s that sandboxes are given expired on %s: put a new one in %s", st.name, on, st.file))
		case !st.expires.IsZero() && left < tokenSoon:
			warn = append(warn, fmt.Sprintf("! The GitHub token %s that sandboxes are given expires on %s: put a new one in %s", st.name, on, st.file))
		}
	}
	return warn
}

// tokenNote is the notification for tokens newly rejected or unreadable,
// which names them; "" for none. told remembers which were said, until
// that token is known to work again.
func tokenNote(states []tokenState, told map[string]bool) string {
	var names []string
	for _, st := range states {
		switch bad := st.rejected || st.unreadable; {
		case bad && !told[st.name]:
			told[st.name] = true
			names = append(names, st.name)
		case !bad:
			delete(told, st.name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	// What happened, then what to do: the notification is cut at the "; ".
	return "GitHub token rejected: " + strings.Join(names, ", ") + "; sessions cannot read GitHub, and ws shows which file to replace"
}
