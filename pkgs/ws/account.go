package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Claude accounts. Each is a profile under ~/.claude/accounts/<name>/ (the
// layout of the former `cdgo account`): credentials.json, oauth-account.json
// for its email, and usage.json, the last usage reading. The live login is
// ~/.claude/.credentials.json, shared by every sandbox, and .current names
// the profile it belongs to.
//
// ws never refreshes a login itself: Claude Code refreshes the live one, and
// reusing an old refresh token can get a login revoked. An inactive account's
// usage is read while its access token is still valid, about eight hours
// after leaving it, and shown from its last reading after that.
//
// ~/.claude is a directory bind in the sandboxes, so replacing files in it by
// rename is safe; ~/.claude.json is a file bind and is never written.

var accountNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type accounts struct {
	home string
	// whois returns the email of the account an access token belongs to;
	// nil in tests.
	whois func(token string) (string, error)
}

// tokenOwner asks Anthropic which account an access token belongs to. The
// answer is remembered per token, since tokens last hours and ws runs often.
func tokenOwner(tok string) (string, error) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(tok)))[:16]
	path := filepath.Join(runDir(), "owner.json")
	var cache map[string]string
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &cache)
	}
	if email := cache[key]; email != "" {
		return email, nil
	}
	status, _, raw, err := anthropicGet("/api/oauth/profile", tok)
	if err != nil {
		return "", err
	}
	var body struct {
		Account struct {
			Email string `json:"email"`
		} `json:"account"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &body) != nil || body.Account.Email == "" {
		return "", fmt.Errorf("profile: %d %s", status, http.StatusText(status))
	}
	b, _ := json.Marshal(map[string]string{key: body.Account.Email}) // only the latest
	_ = os.MkdirAll(runDir(), 0o700)
	_ = os.WriteFile(path, b, 0o600)
	return body.Account.Email, nil
}

func (a accounts) dir() string           { return filepath.Join(a.home, ".claude", "accounts") }
func (a accounts) live() string          { return filepath.Join(a.home, ".claude", ".credentials.json") }
func (a accounts) creds(n string) string { return filepath.Join(a.dir(), n, "credentials.json") }

type limit struct {
	Label   string    `json:"label"` // session, week, or "<model> week"
	Percent float64   `json:"percent"`
	Resets  time.Time `json:"resets_at"`
}

type usage struct {
	Fetched time.Time `json:"fetched"`
	Limits  []limit   `json:"limits"`
}

type account struct {
	Name   string `json:"name"`
	Email  string `json:"email,omitempty"`
	Live   bool   `json:"live"`
	Usage  *usage `json:"usage,omitempty"`
	Unsure string `json:"note,omitempty"` // why the usage may be out of date
}

// highest is the limit with the most used, which decides when to switch.
func (u *usage) highest() (limit, bool) {
	if u == nil || len(u.Limits) == 0 {
		return limit{}, false
	}
	best := u.Limits[0]
	for _, l := range u.Limits[1:] {
		if l.Percent > best.Percent {
			best = l
		}
	}
	return best, true
}

func (u *usage) get(label string) (limit, bool) {
	if u != nil {
		for _, l := range u.Limits {
			if l.Label == label {
				return l, true
			}
		}
	}
	return limit{}, false
}

func (a accounts) names() []string {
	entries, _ := os.ReadDir(a.dir())
	var ns []string
	for _, e := range entries {
		if e.IsDir() && accountNameRE.MatchString(e.Name()) {
			ns = append(ns, e.Name())
		}
	}
	sort.Strings(ns)
	return ns
}

func (a accounts) email(name string) string {
	var oa struct {
		EmailAddress string `json:"emailAddress"`
	}
	b, _ := os.ReadFile(filepath.Join(a.dir(), name, "oauth-account.json"))
	_ = json.Unmarshal(b, &oa)
	return oa.EmailAddress
}

// confirmed reports whether Anthropic says who the live login belongs to.
// With no way to ask, the cached email is all there is and is taken as is.
func (a accounts) confirmed() bool {
	if a.whois == nil {
		return true
	}
	tok, _ := token(a.live())
	if tok == "" {
		return false
	}
	_, err := a.whois(tok)
	return err == nil
}

// liveEmail is the email of the live login: what Anthropic says its token
// belongs to. The account cache Claude Code keeps in ~/.claude.json is only
// the fallback, because it still names the previous account after a switch.
func (a accounts) liveEmail() string {
	if a.whois != nil {
		if tok, _ := token(a.live()); tok != "" {
			if email, err := a.whois(tok); err == nil {
				return email
			}
		}
	}
	var doc struct {
		OauthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	b, _ := os.ReadFile(filepath.Join(a.home, ".claude.json"))
	_ = json.Unmarshal(b, &doc)
	return doc.OauthAccount.EmailAddress
}

// liveName is the profile of the live login, or "" when it is not saved.
// .current is trusted only while its email matches, since a /login in any
// session changes the live login behind ws's back.
func (a accounts) liveName() string {
	b, _ := os.ReadFile(filepath.Join(a.dir(), ".current"))
	cur, live := strings.TrimSpace(string(b)), a.liveEmail()
	// When Anthropic cannot be asked (no network, an expired token), the
	// email is Claude Code's cached one, which still names the previous
	// account right after a switch: .current is the better record then.
	if cur != "" && (live == "" || !a.confirmed() || strings.EqualFold(a.email(cur), live)) {
		if _, err := os.Stat(a.creds(cur)); err == nil {
			return cur
		}
	}
	if live == "" {
		return ""
	}
	for _, n := range a.names() {
		if live != "" && strings.EqualFold(a.email(n), live) {
			return n
		}
	}
	return ""
}

func token(credsPath string) (string, time.Time) {
	var c struct {
		ClaudeAiOauth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	b, _ := os.ReadFile(credsPath)
	_ = json.Unmarshal(b, &c)
	return c.ClaudeAiOauth.AccessToken, time.UnixMilli(c.ClaudeAiOauth.ExpiresAt)
}

// tooSoon is Anthropic refusing a usage read until a given time.
type tooSoon struct{ until time.Time }

func (e tooSoon) Error() string {
	return "Anthropic limits how often usage can be read; next try at " + e.until.Local().Format("15:04")
}

// anthropicGet fetches one of Anthropic's account endpoints (path, such as
// /api/oauth/usage) with a login's access token.
func anthropicGet(path, tok string) (status int, header http.Header, body []byte, err error) {
	req, _ := http.NewRequest("GET", "https://api.anthropic.com"+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, resp.Header, b, err
}

// fetchUsage asks Anthropic for an account's usage, as /usage shows it.
func fetchUsage(tok string) (*usage, error) {
	status, header, raw, err := anthropicGet("/api/oauth/usage", tok)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		// Asked too often, Anthropic says how long to stay away, and
		// asking again before then starts that wait over.
		if secs, err := strconv.Atoi(header.Get("Retry-After")); err == nil && secs > 0 {
			return nil, tooSoon{time.Now().Add(time.Duration(secs) * time.Second)}
		}
		return nil, fmt.Errorf("usage: %d %s", status, http.StatusText(status))
	}
	var body struct {
		Limits []struct {
			Kind     string    `json:"kind"`
			Percent  float64   `json:"percent"`
			ResetsAt time.Time `json:"resets_at"`
			Scope    *struct {
				Model *struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	u := &usage{Fetched: time.Now()}
	for _, l := range body.Limits {
		label := map[string]string{"session": "session", "weekly_all": "week"}[l.Kind]
		if l.Scope != nil && l.Scope.Model != nil && l.Scope.Model.DisplayName != "" {
			label = l.Scope.Model.DisplayName + " week"
		}
		if label != "" {
			u.Limits = append(u.Limits, limit{Label: label, Percent: l.Percent, Resets: l.ResetsAt})
		}
	}
	return u, nil
}

func (a accounts) usagePath(name string) string {
	if name == "" { // the live login before it is saved
		return filepath.Join(runDir(), "usage-live.json")
	}
	return filepath.Join(a.dir(), name, "usage.json")
}

func (a accounts) cached(name string) *usage {
	var u usage
	b, err := os.ReadFile(a.usagePath(name))
	if err != nil || json.Unmarshal(b, &u) != nil {
		return nil
	}
	return &u
}

func (a accounts) store(name string, u *usage) {
	b, _ := json.Marshal(u)
	_ = os.MkdirAll(filepath.Dir(a.usagePath(name)), 0o700)
	_ = os.WriteFile(a.usagePath(name), b, 0o600)
}

// usageBackoff is how long nothing asks for an account's usage again after
// asking failed.
const usageBackoff = 5 * time.Minute

// failure is why the last read of an account's usage failed, when, and
// until when Anthropic asked not to be asked again (zero if it did not);
// why is "" when the last read worked.
func (a accounts) failure(name string) (why string, at, until time.Time) {
	path := a.usagePath(name) + ".failed"
	fi, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, time.Time{}
	}
	b, _ := os.ReadFile(path)
	why, rest, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if secs, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil {
		until = time.Unix(secs, 0)
	}
	return why, fi.ModTime(), until
}

// usageEvery is how often an account's usage is asked for when nobody asks
// by hand. Anthropic allows few reads an hour for one login, and every
// Claude session on the machine draws on the same allowance with its own;
// asking more often gets all of them refused for an hour.
const usageEvery = 30 * time.Minute

// stale reports whether a reading of the live account is too old to show as
// what it uses now: the live account is being used, so a figure from hours
// ago says nothing. A younger one is shown with its age (aged).
func (acc account) stale(now time.Time) bool {
	return acc.Live && acc.Usage != nil && !acc.Usage.Fetched.IsZero() && now.Sub(acc.Usage.Fetched) > 6*time.Hour
}

// aged is " (as of 1h ago)" for a reading old enough that it matters, and
// "" for a current one.
func (acc account) aged(now time.Time) string {
	if acc.Usage == nil || acc.Usage.Fetched.IsZero() || now.Sub(acc.Usage.Fetched) < usageEvery+10*time.Minute {
		return ""
	}
	return " (as of " + agoText(now.Sub(acc.Usage.Fetched)) + ")"
}

// list returns every account with its usage, fetched when the cached reading
// is older than maxAge and the account's access token is still valid.
func (a accounts) list(maxAge time.Duration) []account {
	accountMu.Lock()
	defer accountMu.Unlock()
	liveName := a.liveName()
	var out []account
	add := func(name, email, creds string, live bool) {
		acc := account{Name: name, Email: email, Live: live, Usage: a.cached(name)}
		if acc.Usage == nil || time.Since(acc.Usage.Fetched) > maxAge {
			tok, exp := token(creds)
			failed, at, until := a.failure(name)
			switch {
			case tok == "":
				acc.Unsure = "no login saved"
			case !live && time.Now().After(exp):
				acc.Unsure = "login not used for a while; reading from when it was last live"
			// Anthropic limits how often usage may be asked for, and every
			// list, watcher and refresh asks: after a failure all of them
			// wait, or the asking itself keeps the limit hit.
			case failed != "" && (time.Now().Before(until) || time.Since(at) < min(maxAge, usageBackoff)):
				acc.Unsure = failed
			default:
				if u, err := fetchUsage(tok); err == nil {
					acc.Usage = u
					a.store(name, u)
					_ = os.Remove(a.usagePath(name) + ".failed")
				} else {
					acc.Unsure = "could not read the usage (" + err.Error() + ")"
					rec := acc.Unsure
					if ts, ok := err.(tooSoon); ok { // second line: not before
						rec += "\n" + strconv.FormatInt(ts.until.Unix(), 10)
					}
					_ = os.MkdirAll(filepath.Dir(a.usagePath(name)), 0o700)
					_ = os.WriteFile(a.usagePath(name)+".failed", []byte(rec), 0o600)
				}
			}
		}
		out = append(out, acc)
	}
	if liveName == "" {
		add("", a.liveEmail(), a.live(), true)
	}
	for _, n := range a.names() {
		creds := a.creds(n)
		if n == liveName {
			creds = a.live() // the saved copy drifts as Claude refreshes the live one
		}
		add(n, a.email(n), creds, n == liveName)
	}
	return out
}

// install copies src over dst, mode 0600, by rename in dst's directory.
func install(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// save stores the live login as the named profile.
func (a accounts) save(name string) error {
	if !accountNameRE.MatchString(name) {
		return fmt.Errorf("account names are lower case letters, digits, - and _: %q", name)
	}
	if email := a.email(name); email != "" && a.liveEmail() != "" && !strings.EqualFold(email, a.liveEmail()) {
		return fmt.Errorf("%s is %s, but the live login is %s; pick another name", name, email, a.liveEmail())
	}
	if err := install(a.live(), a.creds(name)); err != nil {
		return err
	}
	if email := a.liveEmail(); email != "" {
		b, _ := json.Marshal(map[string]string{"emailAddress": email})
		if err := os.WriteFile(filepath.Join(a.dir(), name, "oauth-account.json"), b, 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(a.dir(), ".current"), []byte(name+"\n"), 0o600)
}

// use makes a profile the live login, first folding the live login's latest
// tokens back into its own profile, since tokens rotate on every refresh.
func (a accounts) use(name string) error {
	accountMu.Lock()
	defer accountMu.Unlock()
	// One switch at a time on this machine, whoever asks (a shell, the
	// watcher, the phone's page): two at once would each save the live
	// login as the account they thought was live.
	if lock, err := os.OpenFile(filepath.Join(a.dir(), ".switch.lock"), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		defer func() { _ = lock.Close() }()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			return fmt.Errorf("another switch of the account is under way: %w", err)
		}
	}
	if _, err := os.Stat(a.creds(name)); err != nil {
		return fmt.Errorf("no account %q (see `ws account`)", name)
	}
	cur := a.liveName()
	if cur == name {
		return nil
	}
	// The live login is about to be saved over cur's: be sure it is cur's.
	if !a.confirmed() {
		return fmt.Errorf("cannot confirm which account the live login belongs to (no network, or its token has expired): open any Claude session once, then try again")
	}
	if cur == "" {
		return fmt.Errorf("the live login (%s) is not saved; save it first with `ws account save <name>`", a.liveEmail())
	}
	if err := install(a.live(), a.creds(cur)); err != nil {
		return err
	}
	if err := install(a.creds(name), a.live()); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(a.dir(), ".current"), []byte(name+"\n"), 0o600)
}

// add logs a new account in without touching the live login: Claude Code
// runs with its own config directory, then the login is saved as a profile.
func (a accounts) add(name string) error {
	if !accountNameRE.MatchString(name) {
		return fmt.Errorf("account names are lower case letters, digits, - and _: %q", name)
	}
	if _, err := os.Stat(a.creds(name)); err == nil {
		return fmt.Errorf("account %q already exists", name)
	}
	tmp, err := os.MkdirTemp(a.dir(), ".login-")
	if err != nil {
		if err = os.MkdirAll(a.dir(), 0o700); err == nil {
			tmp, err = os.MkdirTemp(a.dir(), ".login-")
		}
		if err != nil {
			return err
		}
	}
	defer os.RemoveAll(tmp)
	env := append(cleanEnv(), "CLAUDE_CONFIG_DIR="+tmp)
	login := exec.Command("claude", "auth", "login")
	login.Env, login.Stdin, login.Stdout, login.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := login.Run(); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	creds := filepath.Join(tmp, ".credentials.json")
	if tok, _ := token(creds); tok == "" {
		return fmt.Errorf("the login did not finish; nothing was saved")
	}
	status := exec.Command("claude", "auth", "status", "--json")
	status.Env = env
	out, _ := status.Output()
	var st struct {
		Email string `json:"email"`
	}
	_ = json.Unmarshal(out, &st)
	for _, n := range a.names() {
		if st.Email != "" && strings.EqualFold(a.email(n), st.Email) {
			return fmt.Errorf("%s is already saved as %q", st.Email, n)
		}
	}
	if err := install(creds, a.creds(name)); err != nil {
		return err
	}
	b, _ := json.Marshal(map[string]string{"emailAddress": st.Email})
	return os.WriteFile(filepath.Join(a.dir(), name, "oauth-account.json"), b, 0o600)
}

// alternative is the other account with the most room on a limit, among
// those whose usage is known.
func alternative(accs []account, label string) (account, limit, bool) {
	var best account
	var bestL limit
	found := false
	for _, acc := range accs {
		if acc.Live || acc.Name == "" {
			continue
		}
		if l, ok := acc.Usage.get(label); ok {
			// A reading from before the limit reset says nothing about now.
			if time.Now().After(l.Resets) {
				l.Percent = 0
			}
			if !found || l.Percent < bestL.Percent {
				best, bestL, found = acc, l, true
			}
		}
	}
	return best, bestL, found
}

// accountLine is the live account's usage for the top of the screen, and a
// hint of where to switch when it is close to a limit.
func accountLine(accs []account, s screen) string {
	for _, acc := range accs {
		if !acc.Live || acc.Usage == nil {
			continue
		}
		var parts []string
		for _, l := range acc.Usage.Limits {
			parts = append(parts, s.paint(usageColour(l.Percent), fmt.Sprintf("%s %.0f%%", l.Label, l.Percent)))
		}
		name := acc.Name
		if name == "" {
			name = acc.Email + " (unsaved)"
		}
		if acc.stale(time.Now()) {
			return s.paint(yellow, fmt.Sprintf("Account %s: usage not read since %s: %s", name, agoText(time.Since(acc.Usage.Fetched)), acc.Unsure))
		}
		line := "Account " + name + ": " + strings.Join(parts, " · ") + s.paint(dim, acc.aged(time.Now()))
		if top, ok := acc.Usage.highest(); ok && top.Percent >= 75 {
			if alt, l, ok := alternative(accs, top.Label); ok {
				line += fmt.Sprintf("    switch: ws account use %s (%s %.0f%%)", alt.Name, l.Label, l.Percent)
			}
		}
		return line
	}
	return ""
}

func usageColour(p float64) string {
	switch {
	case p >= 90:
		return red
	case p >= 75:
		return yellow
	}
	return ""
}

// printAccounts writes one row per account: its usage on each limit, and
// when that limit resets.
func printAccounts(out io.Writer, accs []account, s screen, now time.Time) {
	if len(accs) == 0 {
		fmt.Fprintln(out, "No Claude login found.")
		return
	}
	var labels []string
	for _, acc := range accs {
		if acc.Usage == nil {
			continue
		}
		for _, l := range acc.Usage.Limits {
			if !slices.Contains(labels, l.Label) {
				labels = append(labels, l.Label)
			}
		}
	}
	header := append([]string{"", "ACCOUNT", "EMAIL"}, labels...)
	table := [][]string{header}
	for _, acc := range accs {
		live := ""
		if acc.Live {
			live = "*"
		}
		name := acc.Name
		if name == "" {
			name = "(unsaved)"
		}
		r := []string{live, name, acc.Email}
		for _, label := range labels {
			// Anthropic lists a limit only while it applies to the account.
			cell := "no limit now"
			if acc.Usage == nil {
				cell = "unknown"
			}
			if l, ok := acc.Usage.get(label); ok {
				if acc.stale(now) {
					cell = "unknown"
				} else if now.After(l.Resets) {
					// A saved reading whose window has since ended.
					cell = "0% (has reset)"
				} else {
					cell = fmt.Sprintf("%.0f%% until %s", l.Percent, resetTime(l.Resets, now))
				}
			}
			r = append(r, cell)
		}
		table = append(table, r)
	}
	widths := make([]int, len(header))
	for _, r := range table {
		for i, c := range r {
			widths[i] = max(widths[i], len([]rune(c)))
		}
	}
	for i, r := range table {
		line := s.line(r, widths)
		if i == 0 {
			line = s.paint(dim, line)
		} else if accs[i-1].Live {
			line = s.paint(bold, line)
		}
		fmt.Fprintln(out, line)
	}
	for _, acc := range accs {
		if acc.Unsure != "" {
			name := acc.Name
			if name == "" {
				name = "live login"
			}
			read := ""
			if acc.Usage != nil {
				read = ", last read " + agoText(now.Sub(acc.Usage.Fetched))
			}
			fmt.Fprintln(out, s.paint(dim, fmt.Sprintf("%s: %s%s", name, acc.Unsure, read)))
		}
	}
	if len(accs) == 1 && accs[0].Name == "" {
		fmt.Fprintln(out, s.paint(dim, "Save this login with `ws account save <name>`; add others with `ws account add <name>`."))
	}
}

func resetTime(t, now time.Time) string {
	t = t.Local()
	if t.Sub(now) < 24*time.Hour {
		return t.Format("15:04")
	}
	return t.Format("Mon 02/01")
}

// changed is when the live login last changed hands: the later of the
// live login's file and the note of which profile it is. Claude Code
// rewrites the first when it refreshes a token, which is rare and costs
// one reading.
func (a accounts) changed() time.Time {
	var at time.Time
	for _, p := range []string{a.live(), filepath.Join(a.dir(), ".current")} {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(at) {
			at = st.ModTime()
		}
	}
	return at
}

// barUsage is the live account's usage for the bar: its fullest limit,
// from 75%, with the reading's age when it is not a current one. "" below
// that, and for a reading too old to say anything.
func barUsage(acc account, now time.Time) string {
	top, ok := acc.Usage.highest()
	if !ok || top.Percent < 75 || acc.stale(now) {
		return ""
	}
	return fmt.Sprintf("%s %.0f%%", top.Label, top.Percent) + acc.aged(now)
}

// Switching by itself. The user names the accounts in the order they are
// to be used (`ws account order`): the first that has room is the one to
// be on. ws leaves the live account for a later one only when the live
// one is at a limit, and comes back to an earlier one as soon as that has
// room again, which for a session limit is the moment it resets.

// switchAt is the share of a limit at which an account counts as full.
const switchAt = 95.0

func (a accounts) orderPath() string { return filepath.Join(a.dir(), ".order") }

// order is the accounts in the order they are to be used; none for not
// switching by itself.
func (a accounts) order() []string {
	b, err := os.ReadFile(a.orderPath())
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

func (a accounts) setOrder(names []string) error {
	if len(names) == 0 {
		err := os.Remove(a.orderPath())
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	have := a.names()
	for i, n := range names {
		if !slices.Contains(have, n) {
			return fmt.Errorf("no account %q (see `ws account`)", n)
		}
		if slices.Contains(names[:i], n) {
			return fmt.Errorf("%s is named twice", n)
		}
	}
	return os.WriteFile(a.orderPath(), []byte(strings.Join(names, "\n")+"\n"), 0o600)
}

// The user's own switch (`ws account use`) holds: held is the account
// they chose, which ws does not leave for an earlier one, only when it is
// full. A switch ws makes ends the hold.
func (a accounts) heldPath() string { return filepath.Join(a.dir(), ".held") }

func (a accounts) held() string {
	b, _ := os.ReadFile(a.heldPath())
	return strings.TrimSpace(string(b))
}

func (a accounts) hold(name string) {
	if name == "" {
		_ = os.Remove(a.heldPath())
		return
	}
	_ = os.WriteFile(a.heldPath(), []byte(name+"\n"), 0o600)
}

// accountMu keeps a switch and a reading of usage apart in one process:
// a reading taken across a switch would be filed under the wrong account.
var accountMu sync.Mutex

// room says whether an account has room at every limit Anthropic lists
// for it (session, week, and a week for a model), as far as its last
// reading tells: a limit whose reset has passed is empty again, and a
// reading that lists none is one with nothing used. full is the limit in
// the way, and known is false when there is no reading to go by (for the
// live account, none that is recent: it is being used, so an old one
// says nothing).
func (acc account) room(now time.Time) (ok, known bool, full limit) {
	if acc.Usage == nil || acc.Usage.Fetched.IsZero() || (acc.Live && now.Sub(acc.Usage.Fetched) > 2*usageEvery) {
		return false, false, limit{}
	}
	for _, l := range acc.Usage.Limits {
		if now.Before(l.Resets) && l.Percent >= switchAt && (full.Label == "" || l.Resets.After(full.Resets)) {
			full = l
		}
	}
	return full.Label == "", true, full
}

// pickAccount says which account to make live, and why, or "" to stay.
// full reports that the live account is known to be at a limit, which is
// when a switch is not to be put off. note is something to tell the user
// without switching. held is the account the user switched to by hand.
func pickAccount(accs []account, order []string, held string, now time.Time) (to, why, note string, full bool) {
	at := func(name string) int { return slices.Index(order, name) }
	var live *account
	for i := range accs {
		if accs[i].Live {
			live = &accs[i]
		}
	}
	// A login that is not saved, or an account the user left out of the
	// order, is theirs to leave.
	if live == nil || live.Name == "" || len(order) == 0 || at(live.Name) < 0 {
		return "", "", "", false
	}
	liveOK, liveKnown, liveFull := live.room(now)
	full = liveKnown && !liveOK
	for _, name := range order {
		i := slices.IndexFunc(accs, func(a account) bool { return a.Name == name })
		if i < 0 || name == live.Name {
			if name == live.Name && (liveOK || !liveKnown) {
				return "", "", "", full
			}
			continue
		}
		if ok, known, _ := accs[i].room(now); !ok || !known {
			continue
		}
		switch {
		case full:
			return name, fmt.Sprintf("%s is at %.0f%% of its %s limit until %s", live.Name, liveFull.Percent, liveFull.Label, resetTime(liveFull.Resets, now)), "", true
		// One that comes first has room again: back to it, unless the
		// user chose the live one themselves.
		case at(name) < at(live.Name) && held != live.Name:
			return name, name + " has room again, and comes before " + live.Name, "", false
		}
	}
	if full {
		note = fmt.Sprintf("Claude %s is at its %s limit until %s, and no other account is known to have room", live.Name, liveFull.Label, resetTime(liveFull.Resets, now))
	}
	return "", "", note, full
}
