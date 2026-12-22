package main

import "testing"

// A fork is called as its upstream is, unless the configuration names it:
// for a new clone's remote, and for a push from a clone made before.
func TestForkNames(t *testing.T) {
	cfg := config{ForkOwner: "me", ForkNames: map[string]string{"Acme/docs": "acme-docs"}}
	for repo, want := range map[string]string{
		"acme/docs":  "git@github.com:me/acme-docs.git",
		"acme/cli":   "git@github.com:me/cli.git",
		"other/docs": "git@github.com:me/docs.git",
		"me/docs":    "",
	} {
		if got := forkOf(cfg, repo); got != want {
			t.Errorf("%s: %q, want %q", repo, got, want)
		}
	}
	if got := forkOf(config{}, "acme/docs"); got != "" {
		t.Errorf("no forks configured: %q", got)
	}
	for _, c := range []struct{ name, origin, url, want string }{
		{"an old clone's remote", "https://github.com/acme/docs", "git@github.com:me/docs.git", "git@github.com:me/acme-docs.git"},
		{"already right", "https://github.com/acme/docs.git", "git@github.com:me/acme-docs.git", "git@github.com:me/acme-docs.git"},
		{"another upstream of that name", "https://github.com/other/docs", "git@github.com:me/docs.git", "git@github.com:me/docs.git"},
		{"a remote that is not the fork", "https://github.com/acme/docs", "git@github.com:acme/docs.git", "git@github.com:acme/docs.git"},
		{"a fork under another name by hand", "https://github.com/acme/docs", "git@github.com:me/mine.git", "git@github.com:me/mine.git"},
		{"not on GitHub", "https://example.com/acme/docs", "git@github.com:me/docs.git", "git@github.com:me/docs.git"},
	} {
		if got := forkFixed(cfg, c.origin, c.url); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
