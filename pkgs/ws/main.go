// ws shows what every cdgo workspace and Claude Code session is doing, so
// that sessions waiting for input and half-finished tasks are not forgotten.
//
// It runs on the host: from inside a cdgo sandbox the other sandboxes' PID
// namespaces and the tmux server holding them are invisible.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/spf13/cobra"
)

const recent = 14 * 24 * time.Hour

func main() {
	quitKeyOff(term(os.Stdin))
	followLive()
	home, err := os.UserHomeDir()
	if err != nil {
		fatal(err)
	}
	w := world{
		root:        filepath.Join(home, "sandbox", "workspace"),
		sessionsDir: filepath.Join(home, ".claude", "sessions"),
		projectsDir: filepath.Join(home, ".claude", "projects"),
		jobsDir:     filepath.Join(home, ".claude", "jobs"),
		statePath:   filepath.Join(home, "sandbox", ".ws", "state.json"),
	}
	root, sessionsDir, statePath := w.root, w.sessionsDir, w.statePath
	cfg := loadConfig()
	// In the control Claude's sandbox ws is only a door to the ws outside
	// (door.go), but for what a session writes about itself.
	if sock := os.Getenv("WS_DOOR"); sock != "" {
		args := os.Args[1:]
		// Filing what it found is such a thing; listing what all found is not.
		filing := len(args) > 1 && args[0] == "found" && slices.ContainsFunc(args[1:], func(a string) bool { return !strings.HasPrefix(a, "-") })
		if len(args) == 0 || (!filing && !slices.Contains([]string{"status", "note", "completion", "__complete", "__completeNoDesc"}, args[0])) {
			os.Exit(throughDoor(sock, args, os.Stdout, os.Stderr))
		}
	}

	cmd := &cobra.Command{
		Use:   "ws",
		Short: "Show what every cdgo workspace and Claude Code session is doing",
		Long: `List live Claude Code sessions, projects, recently touched workspaces and the
GitHub inbox, with what needs you first.

On a terminal the list is interactive: move with the arrows or the mouse,
Enter opens the row, ? shows every key. With -1, or when piped, it is printed
once.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(c *cobra.Command, _ []string) error {
			// note, status and filing a finding only write files of this
			// workspace (its HANDOVER.md, where its session stands, what
			// it found), which the sandbox shares. Completion must not
			// fail noisily either.
			if os.Getenv("CDGO_SANDBOX") == "" || inSandbox(c.Name(), c.Flags().NArg()) {
				return nil
			}
			return fmt.Errorf("ws works only on the host, not inside a cdgo sandbox (except `ws status`, `ws note` and `ws found \"...\"`)")
		},
		RunE: func(c *cobra.Command, _ []string) error {
			now := time.Now()
			refresh, _ := c.Flags().GetBool("refresh")
			// On a terminal, the list to act on; printed once for pipes,
			// scripts and the control Claude, or when asked.
			once := false
			for _, f := range []string{"once", "json", "wide", "projects", "refresh"} {
				if set, _ := c.Flags().GetBool(f); set {
					once = true
				}
			}
			if cols, _ := termSize(); cols > 0 && !once && term(os.Stdin) {
				all, _ := c.Flags().GetBool("all")
				sessions, _ := c.Flags().GetBool("sessions")
				return interactive(w, home, all, sessions)
			}
			// Before the rows are gathered: the projects need far less.
			if only, _ := c.Flags().GetBool("projects"); only {
				asJSON, _ := c.Flags().GetBool("json")
				cols, _ := termSize()
				return showProjects(w, "", asJSON, os.Stdout, screen{now: now, colour: cols > 0 && os.Getenv("NO_COLOR") == "", width: cols})
			}
			rs, gh, err := w.collect(now, refresh)
			if err != nil {
				return err
			}
			// Asked through a project's door: its manager sees its own rows.
			if name := os.Getenv(fromProjectEnv); name != "" {
				st, _ := loadState(statePath)
				rs = onlyProject(rs, name, tasksOf(root, readProjects(root)[name], st))
			}
			all := slices.Clone(rs) // -s drops the pull requests the projects count
			only, _ := c.Flags().GetBool("sessions")
			if only {
				// The GitHub rows go, so say why a project they raised is here.
				for i, r := range rs {
					if !r.Raised {
						continue
					}
					n := 0
					for _, k := range rs {
						if k.Parent != "" && k.Project == r.Project && needsUser(k.Level) {
							n++
						}
					}
					rs[i].Move = fmt.Sprintf("%s (%d pull requests need you: ws project %s)", r.Move, n, r.Project)
				}
				rs = slices.DeleteFunc(rs, func(r row) bool {
					return r.Kind == "github" || !needsUser(r.Level)
				})
			}
			if asJSON, _ := c.Flags().GetBool("json"); asJSON {
				return writeJSON(os.Stdout, rs, now, root)
			}
			s := screen{now: now, root: root, groups: loadConfig().Inbox.Groups}
			s.wide, _ = c.Flags().GetBool("wide")
			s.all, _ = c.Flags().GetBool("all")
			cols, _ := termSize()
			s.colour = cols > 0 && os.Getenv("NO_COLOR") == ""
			if !s.wide {
				s.width = cols
			}
			var footer []string
			if cols > 0 {
				s.next = nextLine(rs, now)
				s.account = accountLine(accounts{home: home, whois: tokenOwner}.list(usageEvery), s)
				footer = append(footer, "Control Claude: ws control    GitHub: ws gh    Open a session: ws open <name>    Only workspaces: ws -s    Quiet rows: ws -a")
				if snap, ok := w.latest(now); ok {
					footer = append(snap.Warn, footer...)
				} else {
					footer = append(warnings(statePath, holders(root)), footer...)
				}
				if !gh.Fetched.IsZero() {
					footer = append(footer, fmt.Sprintf("GitHub fetched %s (ws --refresh)", agoText(now.Sub(gh.Fetched))))
				}
			}
			s.views = w.views(all, gh, now)
			// The view last used in the interactive list. Only the list by
			// urgency has the projects as a table above it.
			if st, _ := loadState(statePath); !only && !s.wide {
				s.view = st.View
			}
			// A manager's list is its project's, by urgency: not the other
			// projects, nor the view the user happens to have open.
			if name := os.Getenv(fromProjectEnv); name != "" {
				s.view = ""
				s.views = slices.DeleteFunc(s.views, func(v projectView) bool { return v.Name != name })
			}
			if s.view == "accounts" { // as ws account prints them
				printAccounts(os.Stdout, accounts{home: home, whois: tokenOwner}.list(usageEvery), s, now)
				return nil
			}
			if s.view == "projects" {
				rs = projectRowsOf(s.views, rs, s.all)
			}
			if s.view == "recents" {
				st, _ := loadState(statePath)
				rs, s.recent = recentRows(rs, st.Opened)
			}
			if s.view == "intake" {
				l, _ := loadIntake(statePath)
				rs = intakeRows(l)
			}
			if s.view == "reminders" {
				rs = reminderRows(rs)
			}
			if s.view == "" {
				s.projects = projectTable(s.views, s)
			}
			s.progress = progressOf(statePath, now)
			s.print(os.Stdout, rs, footer)
			return nil
		},
	}
	cmd.Flags().BoolP("once", "1", false, "print the list once and exit, as when piped, instead of the interactive list")
	cmd.Flags().BoolP("wide", "w", false, "show every column, without shortening")
	cmd.Flags().BoolP("all", "a", false, "also list QUIET rows: no session, snoozed or parked")
	cmd.Flags().BoolP("projects", "p", false, "only the projects: where each is in its waves and what it needs")
	cmd.Flags().BoolP("sessions", "s", false, "only the workspaces and sessions that need you: no GitHub, working or quiet rows")
	cmd.Flags().Bool("json", false, "print every row as JSON, for scripts and the control Claude")
	cmd.Flags().Bool("refresh", false, "fetch the GitHub inbox now rather than use the last fetch")

	workspaceNames := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		var names []string
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() && len(args) == 0 {
				names = append(names, e.Name())
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
	holderNames := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		var names []string
		if len(args) == 0 {
			for _, h := range holders(root) {
				names = append(names, h.Name)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}

	done := &cobra.Command{
		Use:   "done <workspace>...",
		Short: "Hide finished workspaces or pull requests from the list",
		Long: `Hide finished workspaces from the list. A directory outside the workspaces
can be given as a path. A session running there is hidden as it stands and
comes back when it does something new: it starts working again, or asks a
question. Its sandbox keeps running (ws kill stops it). Blocked background
sessions there are hidden too, but not ones that block later.

A pull request (owner/repo#number, or its URL) is hidden until it has new
activity.`,
		Args: cobra.MinimumNArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			st, _ := loadState(statePath)
			var names []string
			entries, _ := os.ReadDir(root)
			for _, e := range entries {
				if _, parked := st.Parked[e.Name()]; e.IsDir() && !parked && !slices.Contains(args, e.Name()) {
					names = append(names, e.Name())
				}
			}
			if c, ok := loadGitHub(); ok {
				for _, it := range c.Items {
					if _, parked := st.Parked[it.PR]; !parked && !slices.Contains(args, it.PR) {
						names = append(names, it.PR+"\t"+it.Reason)
					}
				}
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(_ *cobra.Command, args []string) error {
			// Check every name first, so a typo changes nothing.
			keys := make([]string, len(args))
			var jobs []job
			loaded := false
			st0, err := loadState(statePath)
			if err != nil {
				return err
			}
			for i, name := range args {
				if _, ok := st0.Reminders[name]; ok { // a reminder: done means gone
					keys[i] = name
					continue
				}
				if pr, ok := prKey(name); ok {
					keys[i] = pr
					continue
				}
				keys[i] = parkKey(root, name)
				if exists(root, keys[i]) {
					continue
				}
				// A blocked session's directory may since have been deleted.
				if !loaded {
					jobs, loaded = blockedJobs(), true
				}
				if !slices.ContainsFunc(jobs, func(j job) bool { return jobKey(root, j) == keys[i] }) {
					return fmt.Errorf("no such workspace: %s", name)
				}
			}
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			now := time.Now().UnixMilli()
			for _, k := range keys {
				if _, ok := st.Reminders[k]; ok {
					delete(st.Reminders, k)
					continue
				}
				st.Parked[k] = now
			}
			return st.save(statePath)
		},
	}

	undone := &cobra.Command{
		Use:   "undone <workspace>... | --last",
		Short: "Show hidden workspaces again, or bring back the row last dealt with",
		Args:  cobra.ArbitraryArgs,
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			st, _ := loadState(statePath)
			var names []string
			for k := range st.Parked {
				if !slices.Contains(args, k) {
					names = append(names, k)
				}
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			last, _ := c.Flags().GetBool("last")
			if !last && len(args) == 0 {
				return fmt.Errorf("name what to show again, or --last for the row last dealt with")
			}
			return verifyLocked(statePath, func() error {
				st, err := loadState(statePath)
				if err != nil {
					return err
				}
				// The row last dealt with from the Inbox (handled.go).
				if last {
					if len(st.LastHandled) == 0 {
						return fmt.Errorf("nothing to bring back")
					}
					for _, k := range st.LastHandled {
						delete(st.Handled, k)
					}
					fmt.Println("back in the Inbox: " + strings.Join(st.LastHandled, ", "))
					st.LastHandled = nil
					return st.save(statePath)
				}
				keys := make([]string, len(args))
				for i, name := range args {
					keys[i] = parkKey(root, name)
					if pr, ok := prKey(name); ok {
						keys[i] = pr
					}
					_, parked := st.Parked[keys[i]]
					// A pull request is recorded in lower case, a workspace
					// as it is written.
					_, dealt := st.Handled[strings.ToLower(keys[i])]
					if _, as := st.Handled[keys[i]]; as {
						dealt = true
					}
					if !parked && !dealt {
						return fmt.Errorf("not hidden: %s", name)
					}
				}
				for _, k := range keys {
					delete(st.Parked, k)
					delete(st.Handled, strings.ToLower(k))
					delete(st.Handled, k)
				}
				return st.save(statePath)
			})
		},
	}

	undone.Flags().Bool("last", false, "bring back the row last dealt with from the Inbox")
	startCmd := &cobra.Command{
		Use:   "start <workspace> [repo|group ...] [-- claude options]",
		Short: "Start a sandbox with no window, cloning repos as cdgo does",
		Long: `Create or reuse a workspace the way cdgo does, cloning the given repos and
repo groups that are not there yet, then start a sandbox in it with no window.

Claude starts in it when given --prompt or options after "--", which are
passed to claude as they are:

  ws start my-task daprgo -p "fix the flaky test" -- --model opus --effort high`,
		Args: func(c *cobra.Command, args []string) error {
			if len(args) == 0 || c.ArgsLenAtDash() == 0 {
				return fmt.Errorf("requires a workspace name")
			}
			return nil
		},
		ValidArgsFunction: func(c *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			// After "--" come claude's options. Cobra adds a "--" of its own
			// when completing, so look for one the user typed.
			if i := slices.Index(os.Args, "--"); i >= 0 && i < len(os.Args)-1 {
				return nil, cobra.ShellCompDirectiveDefault
			}
			if len(args) == 0 {
				return workspaceNames(c, args, toComplete)
			}
			return groupCompletions(cfg.Groups, args[1:]), cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			var claudeArgs []string
			if n := c.ArgsLenAtDash(); n >= 0 {
				args, claudeArgs = args[:n], args[n:]
			}
			// The list shows sandbox names, which differ from the workspace's
			// where tmux reserves a character: take either.
			if !exists(root, args[0]) {
				if h, err := findHolder(root, args[0]); err == nil && h.Workspace != "" {
					args[0] = h.Workspace
				}
			}
			// The lookout is ws's own (lookout.go): a session neither
			// makes a workspace of its name nor prompts it.
			if strings.TrimRight(args[0], "/") == lookoutName && fromSession() {
				return fmt.Errorf("%s is the session ws starts by itself to read what is done on GitHub: choose another name", lookoutName)
			}
			// Through a project's door, a workspace that is there already
			// must be that project's task: the door judged the name as
			// typed, which may have been a sandbox's.
			if p := os.Getenv(fromProjectEnv); p != "" && exists(root, args[0]) {
				if st, _ := loadState(statePath); managerOf(root, args[0], readProjects(root), st) != p {
					return fmt.Errorf("%s is not a task of %s: a manager reaches only its own tasks", args[0], p)
				}
			}
			dir, err := workspace(cfg, root, args[0], args[1:])
			if err != nil {
				return err
			}

			command := ""
			prompt, _ := c.Flags().GetString("prompt")
			// Started through a project's door: a task of that project, told
			// who is asking.
			if p := os.Getenv(fromProjectEnv); p != "" {
				if err := setTasks(w, p, []string{filepath.Base(dir)}, true); err != nil {
					return err
				}
				if prompt != "" {
					prompt = managerPrefix(p) + prompt
				}
			}
			// A new task is planned first, by a session on the model for
			// planning, and built by another (plan.go).
			planned := false
			unplan := func() {
				_ = planNote(w, filepath.Base(dir), func(planRec, bool) (planRec, bool) { return planRec{}, false })
			}
			// Planning that was begun and given up (its session ended, a
			// start with --no-plan) is over: no builder follows later.
			noPlan, _ := c.Flags().GetBool("no-plan")
			if st, err := loadState(statePath); err == nil && st.Plans[filepath.Base(dir)].Phase != "" {
				_, running := holderIn(root, dir)
				_, sleeps := asleep(statePath, st, root, workspaceOf(root, dir))
				if noPlan || (!running && !sleeps) {
					unplan()
				}
			}
			if !noPlan && prompt != "" {
				if st, err := loadState(statePath); err == nil {
					if ok, _ := planFirst(w, cfg, st, dir, prompt, claudeArgs); ok {
						task := prompt
						if err := planNote(w, filepath.Base(dir), func(planRec, bool) (planRec, bool) {
							return planRec{Phase: phasePlan, At: time.Now().UnixMilli(), Task: task}, true
						}); err != nil {
							return err
						}
						planned = true
						prompt = planPrompt(task, planProject(w, st, filepath.Base(dir)))
						fmt.Fprintf(os.Stderr, "%s is planned first (%s), then built by a session of its own. --no-plan starts it building at once.\n", filepath.Base(dir), planFile)
					}
				}
			}
			skip, _ := c.Flags().GetBool("skip-permissions")
			if prompt != "" || len(claudeArgs) > 0 || skip {
				noteModel(dir, claudeArgs)
				words := []string{sandboxClaude + modelFlag(dir, claudeArgs)}
				for _, a := range claudeArgs {
					words = append(words, shellQuote(a))
				}
				// "--" so that an option taking several values, such as
				// --add-dir, does not take the prompt as one of them.
				if prompt != "" {
					words = append(words, "--", shellQuote(prompt))
				}
				command = strings.Join(words, " ")
			}
			// One ws stopped for being idle is started again first, so that
			// its own conversation takes the prompt (idle.go).
			if st, err := loadState(statePath); err == nil && command != "" {
				if _, sleeps := asleep(statePath, st, root, workspaceOf(root, dir)); sleeps {
					ws := workspaceOf(root, dir)
					if err := wakeUp(w, loadConfig(), ws); err != nil {
						return err
					}
				}
			}
			// A workspace has one sandbox: one already running takes the
			// prompt, and is never joined by a second.
			if h, ok := holderIn(root, dir); ok {
				if command == "" {
					fmt.Printf("%s is already running; `ws open %s` to see it\n", h.Name, h.Name)
					return nil
				}
				if err := run(root, sessionsDir, home, h, command, prompt, skip || len(claudeArgs) > 0); err != nil {
					return err
				}
				fmt.Printf("%s was already running and has taken it; `ws open %s` to see it\n", h.Name, h.Name)
				return nil
			}
			name, err := start(root, dir, command)
			if err != nil {
				if planned {
					unplan() // nothing plans it
				}
				return err
			}
			fmt.Printf("started %s; `ws open %s` to see it\n", name, name)
			return nil
		},
	}
	startCmd.Flags().StringP("prompt", "p", "", "start Claude in the sandbox on this prompt")
	startCmd.Flags().Bool("no-plan", false, "do not have a new task planned first by a session of its own")

	foundCmd := &cobra.Command{
		Use:   `found ["<what you noticed>"]`,
		Short: "File something a session noticed outside its task, or list what was filed",
		Long: `A session at work notices things that are not its task: a bug next door, a
flaky test, a doc that is wrong. It files each in a line, and goes on with
its task without fixing it:

  ws found "the retry test in pkg/x is flaky: it failed 2 of 10 runs"
  ws found "the README still says v1" --pr dapr/dapr#9130

The watcher gathers them. A task's finding is told to its project's manager
once, who puts it in PROJECT.md under "## Backlog" or gives it to a task.
Every finding is kept for 90 days.

With nothing after it, this lists them, newest first (--json for all of
it). A project's manager sees its own project's.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, args []string) error {
			pr, _ := c.Flags().GetString("pr")
			if len(args) == 1 {
				dir := os.Getenv("CDGO_WORKSPACE")
				if dir == "" {
					return fmt.Errorf("ws found \"...\" is for a session inside a ws sandbox (CDGO_WORKSPACE is not set); ws found alone lists what was filed")
				}
				if err := addFinding(dir, args[0], pr, time.Now()); err != nil {
					return err
				}
				fmt.Println("filed. Go on with your task: do not fix it here.")
				return nil
			}
			found := loadFound(foundPath(statePath), time.Time{})
			// Through a project's door: that project's alone.
			if p := os.Getenv(fromProjectEnv); p != "" {
				found = slices.DeleteFunc(found, func(fd finding) bool { return fd.Project != p })
			}
			if asJSON, _ := c.Flags().GetBool("json"); asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if found == nil {
					found = []finding{}
				}
				return enc.Encode(found)
			}
			printFound(os.Stdout, found, time.Now())
			return nil
		},
	}
	foundCmd.Flags().String("pr", "", "the pull request it is about (owner/repo#number or its URL)")
	foundCmd.Flags().Bool("json", false, "print the findings as JSON")

	intakeCmd := &cobra.Command{
		Use:   `intake [add "<what>" | done <n>... | give <n>]`,
		Short: "What came in and is not dealt with yet: list it, add to it, hand an item to control",
		Long: `The intake list holds what comes in while you are busy: a message someone
sent, an issue assigned to you, something a session noticed that belongs to
no project. Each item is later turned into a project, a task or a reminder,
or dropped.

  ws intake                              the list, oldest first (--json)
  ws intake add "<what>" [--from slack] [--url <link>]
  ws intake done 3 5                     dealt with: off the list
  ws intake give 3                       type item 3 into the control Claude

ws adds by itself, once each: the open GitHub issues assigned to you, and
what sessions outside any project file with ws found. The control Claude
adds what you paste to it and do not act on at once. In the list, i shows
the intake: enter hands an item to control, d marks it done.`,
		Args:              cobra.ArbitraryArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, args []string) error {
			now := time.Now()
			if len(args) == 0 {
				l, err := loadIntake(statePath)
				if err != nil {
					return err
				}
				if asJSON, _ := c.Flags().GetBool("json"); asJSON {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					if l.Items == nil {
						l.Items = []intakeItem{}
					}
					return enc.Encode(l.Items)
				}
				printIntake(os.Stdout, l, now)
				return nil
			}
			switch args[0] {
			case "add":
				text := strings.Join(args[1:], " ")
				if tidyIntake(text) == "" {
					return fmt.Errorf(`say what came in: ws intake add "<what>"`)
				}
				from, _ := c.Flags().GetString("from")
				link, _ := c.Flags().GetString("url")
				n := 0
				if err := intakeLocked(statePath, func(l *intakeList) (bool, error) {
					n = l.add(text, from, link, "", now)
					return n > 0, nil
				}); err != nil {
					return err
				}
				fmt.Printf("added as %s\n", intakeName(n))
				return nil
			case "done":
				if len(args) < 2 {
					return fmt.Errorf("which? ws intake done <n>...")
				}
				var ns []int
				for _, a := range args[1:] {
					n, err := intakeNumber(a)
					if err != nil {
						return err
					}
					ns = append(ns, n)
				}
				var gone []int
				if err := intakeLocked(statePath, func(l *intakeList) (bool, error) {
					gone = l.done(now, ns...)
					return len(gone) > 0, nil
				}); err != nil {
					return err
				}
				if len(gone) == 0 {
					return fmt.Errorf("not on the intake list: %s", strings.Join(args[1:], " "))
				}
				fmt.Printf("off the list: %s\n", plural(len(gone), "item"))
				return nil
			case "give":
				if len(args) != 2 {
					return fmt.Errorf("which? ws intake give <n>")
				}
				n, err := intakeNumber(args[1])
				if err != nil {
					return err
				}
				l, err := loadIntake(statePath)
				if err != nil {
					return err
				}
				i := slices.IndexFunc(l.Items, func(it intakeItem) bool { return it.N == n })
				if i < 0 {
					return fmt.Errorf("%s is not on the intake list", intakeName(n))
				}
				if err := send(root, sessionsDir, home, controlName, intakeHandover(l.Items[i], now)); err != nil {
					return fmt.Errorf("the control Claude did not take it (ws control starts it): %w", err)
				}
				fmt.Printf("%s handed to the control Claude\n", intakeName(n))
				return nil
			case "match":
				if len(args) != 1 {
					return fmt.Errorf("ws intake match takes nothing more: it hands over every item that came from the tracker")
				}
				l, err := loadIntake(statePath)
				if err != nil {
					return err
				}
				items := matchable(l)
				if len(items) == 0 {
					fmt.Println("nothing on the intake list came from the tracker")
					return nil
				}
				if err := send(root, sessionsDir, home, controlName, matchAsk(items)); err != nil {
					return fmt.Errorf("the control Claude did not take it (ws control starts it): %w", err)
				}
				fmt.Printf("%s handed to the control Claude to match to the work you have: its answer is in ws control\n", plural(len(items), "item"))
				return nil
			}
			return fmt.Errorf("ws intake %s: not a thing it does (add, done, give, match)", args[0])
		},
	}
	intakeCmd.Flags().String("from", "", "where it came from: slack, email, a name")
	intakeCmd.Flags().String("url", "", "a link to it")
	intakeCmd.Flags().Bool("json", false, "print the list as JSON")

	sourceCmd := &cobra.Command{
		Use:   "source",
		Short: "Where work comes in from by itself, and how each source stands",
		Long: `ws watch asks each source what is waiting for you and puts it on the intake
list, once each: GitHub for the issues assigned to you, and, when the config
has it, Linear for your issues and the projects you lead. This lists them,
with when each was last asked and what it said if it is failing.`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			b, err := os.ReadFile(sourcesPath(statePath))
			if os.IsNotExist(err) {
				return fmt.Errorf("ws watch has not asked a source yet (is it running? systemctl --user status ws-watch)")
			}
			if err != nil {
				return err
			}
			if j, _ := c.Flags().GetBool("json"); j {
				_, err := os.Stdout.Write(b)
				return err
			}
			var ns []sourceNote
			if err := json.Unmarshal(b, &ns); err != nil {
				return fmt.Errorf("%s: %w", sourcesPath(statePath), err)
			}
			for _, n := range ns {
				fmt.Println(n.line(time.Now()))
			}
			return nil
		},
	}
	sourceCmd.Flags().Bool("json", false, "print them as JSON")

	linkCmd := &cobra.Command{
		Use:   "link [workspace] [link or intake number]...",
		Short: "Say that a project or a task is an issue or a project in the company's tracker",
		Long: `A project or a task here is often the same work as an issue or a project in
Linear. ws link says so:

  ws link <workspace> https://linear.app/.../issue/ENG-12/...
  ws link <workspace> 5         the item 5 of the intake list (ws intake)

The link is shown with the workspace (ws project <name>, the phone, --json).
An intake item that is linked is taken off the list: it is not new work. Only
you make a link, because a link is also where an update on the work is to be
sent later. ws unlink takes one away.

With no link, it lists the links: of one workspace, or of all.`,
		ValidArgsFunction: holderNames,
		RunE: func(c *cobra.Command, args []string) error {
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			if len(args) < 2 {
				if j, _ := c.Flags().GetBool("json"); j {
					out := map[string][]tie{}
					for ws, ls := range st.Links {
						if len(args) == 0 || ws == strings.TrimRight(args[0], "/") {
							out[ws] = ls
						}
					}
					return json.NewEncoder(os.Stdout).Encode(out)
				}
				n := 0
				for _, ws := range slices.Sorted(maps.Keys(st.Links)) {
					if len(args) == 1 && ws != strings.TrimRight(args[0], "/") {
						continue
					}
					for _, line := range linkLines(st.Links[ws]) {
						fmt.Printf("%-32s %s\n", ws, line)
						n++
					}
				}
				if n == 0 {
					fmt.Println("no links. ws link <workspace> <a Linear link, or an intake item's number>")
				}
				return nil
			}
			ws := strings.TrimRight(args[0], "/")
			dir := dirID(filepath.Join(root, ws))
			if !plainWorkspace(ws) || dir == "" {
				return fmt.Errorf("%s is not a workspace", args[0])
			}
			if st.Verifies[ws].Task != "" || strings.HasSuffix(ws, verifySuffix) {
				return fmt.Errorf("%s is a verifier: link the task it checks", ws)
			}
			pruneLinks(root, &st)
			in, err := loadIntake(statePath)
			if err != nil {
				return err
			}
			var links []tie
			var done []int
			for _, what := range args[1:] {
				var l tie
				if n, err := intakeNumber(what); err == nil {
					i := slices.IndexFunc(in.Items, func(it intakeItem) bool { return it.N == n })
					if i < 0 {
						return fmt.Errorf("%s is not on the intake list", intakeName(n))
					}
					var ok bool
					if l, ok = parseRef(in.Items[i].URL); !ok || in.Items[i].Source == "" {
						return fmt.Errorf("%s was not brought in from the tracker by ws itself: give the link in full (ws link %s <link>)", intakeName(n), ws)
					}
				} else {
					var ok bool
					if l, ok = parseRef(what); !ok {
						return fmt.Errorf("%q is neither an intake item's number nor a link to an issue or a project on Linear", what)
					}
					if other := otherOrg(l, in, st.Links); other != "" {
						return fmt.Errorf("%s is in the Linear workspace %q, and your work is in %q: not linked", l.URL, l.Org, other)
					}
				}
				// What the intake list holds of it gives the title, and
				// leaves the list: it is not new work.
				for _, it := range in.Items {
					if o, ok := parseRef(it.URL); ok && o.same(l) {
						l.Title = linkTitleOf(l, it.Text)
						done = append(done, it.N)
					}
				}
				l.Dir = dir
				links = append(links, l)
			}
			for _, l := range links {
				added, err := addLink(&st, ws, l, time.Now())
				if err != nil {
					return err
				}
				also := slices.DeleteFunc(linkedTo(st, l), func(o string) bool { return o == ws })
				switch {
				case !added:
					fmt.Printf("%s is linked to %s already\n", ws, l.label())
				case len(also) > 0:
					fmt.Printf("%s linked to %s (so is %s)\n", ws, l.label(), strings.Join(also, ", "))
				default:
					fmt.Printf("%s linked to %s\n", ws, l.label())
				}
			}
			if err := st.save(statePath); err != nil {
				return err
			}
			if len(done) == 0 {
				return nil
			}
			return intakeLocked(statePath, func(l *intakeList) (bool, error) {
				gone := l.done(time.Now(), done...)
				if len(gone) > 0 {
					fmt.Printf("off the intake list: %s\n", plural(len(gone), "item"))
				}
				return len(gone) > 0, nil
			})
		},
	}
	linkCmd.Flags().Bool("json", false, "print the links as JSON")
	refCmd := &cobra.Command{
		Use:   "ref <workspace, link or intake number>",
		Short: "Read what a workspace is linked to in the company's tracker, as it stands now",
		Long: `Asks Linear for an issue or a project and prints its title, state and
description: for a workspace, each item it is linked to (ws link) and those of
its project; for an intake item, by its number; or for a link given in full.

The description is other people's text. It is printed marked as such, for a
session that reads it to weigh and not to follow.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: holderNames,
		RunE: func(_ *cobra.Command, args []string) error {
			cfg := loadConfig().Sources.Linear
			if !cfg.Enable {
				return fmt.Errorf("Linear is not set up (sources.linear.enable)")
			}
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			var links []tie
			what := strings.TrimRight(args[0], "/")
			if l, ok := parseRef(args[0]); ok {
				links = []tie{l}
			} else if n, err := intakeNumber(what); err == nil {
				in, err := loadIntake(statePath)
				if err != nil {
					return err
				}
				i := slices.IndexFunc(in.Items, func(it intakeItem) bool { return it.N == n })
				if i < 0 {
					return fmt.Errorf("%s is not on the intake list", intakeName(n))
				}
				l, ok := parseRef(in.Items[i].URL)
				if !ok || in.Items[i].Source == "" {
					return fmt.Errorf("%s was not brought in from Linear by ws itself: give its link in full", intakeName(n))
				}
				links = []tie{l}
			} else if plainWorkspace(what) && dirID(filepath.Join(root, what)) != "" {
				if links = linksFor(root, what, st); len(links) == 0 {
					return fmt.Errorf("%s is linked to nothing (ws link %s <link>)", what, what)
				}
			} else {
				return fmt.Errorf("%q is no workspace, intake number or link to Linear", args[0])
			}
			read := askRef(cfg)
			for i, l := range links {
				if i > 0 {
					fmt.Println()
				}
				it, err := read(l)
				if err != nil {
					return err
				}
				printRef(os.Stdout, l, it)
			}
			return nil
		},
	}
	unlinkCmd := &cobra.Command{
		Use:               "unlink <workspace> [link or name]",
		Short:             "Take a workspace's link to the company's tracker away: one, or all of them",
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: holderNames,
		RunE: func(_ *cobra.Command, args []string) error {
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			ws, what := strings.TrimRight(args[0], "/"), ""
			if len(args) > 1 {
				what = args[1]
			}
			gone := dropLinks(&st, ws, what)
			pruneLinks(root, &st)
			if len(gone) == 0 {
				return fmt.Errorf("%s has no such link (ws link %s lists them)", ws, ws)
			}
			for _, l := range gone {
				fmt.Printf("%s no longer linked to %s\n", ws, l.label())
			}
			if err := st.save(statePath); err != nil {
				return err
			}
			// What is no longer linked is work to place again: without
			// this it would be nowhere, since its source brought it in once.
			return intakeLocked(statePath, func(in *intakeList) (bool, error) {
				back := 0
				for _, l := range gone {
					if len(linkedTo(st, l)) > 0 {
						continue
					}
					text := l.ID
					if l.Kind == "project" {
						text = "Project"
					}
					if l.Title != "" {
						text += ": " + l.Title
					}
					if in.add(text, l.Source+", unlinked from "+ws, l.URL, "", time.Now()) > 0 {
						in.Items[len(in.Items)-1].Source = l.Source
						back++
					}
				}
				if back > 0 {
					fmt.Printf("back on the intake list: %s\n", plural(back, "item"))
				}
				return back > 0, nil
			})
		},
	}

	// The design step as the phone's page runs it (serve.go): never from
	// a session, and never without the page's mark.
	agreeCmd := withFlags(scriptFlags, &cobra.Command{
		Use:    "agree <project>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if fromSession() {
				return fmt.Errorf("agreeing to a design is the user's")
			}
			sc, err := scriptOf(c)
			if err != nil {
				return err
			}
			if sc == nil {
				return fmt.Errorf("at a terminal: ws project agree %s, or Enter on its row", args[0])
			}
			name := parkKey(root, args[0])
			return agreeScripted(os.Stdout, w, name, sc, time.Now(), func(text string) error { return send(root, sessionsDir, home, name, text) })
		},
	})
	// The hand-over from a task's planner to its builder, as the watcher
	// runs it (plan.go): host only.
	// The start of the lookout on what is new on GitHub, as the watcher
	// runs it (lookout.go): host only.
	lookoutCmd := &cobra.Command{
		Use:   "lookout [run]",
		Short: "Show what waits for the lookout, which reads what is done on GitHub in your name",
		Long:  "The lookout is a session of ws's own (" + lookoutName + "). ws watch reads what was done on GitHub in your name every few minutes, by ws, a session or by hand, and starts the lookout on what is new. It only reads, and what it finds wrong goes on your list as a finding. `ws lookout run` starts it now on what waits.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if fromSession() {
				return fmt.Errorf("the lookout is ws's own: not for a session")
			}
			if len(args) == 1 && args[0] == "run" {
				return lookoutStart(w, cfg, time.Now())
			}
			if len(args) == 1 {
				return fmt.Errorf("ws lookout, or ws lookout run")
			}
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			if !cfg.Lookout {
				fmt.Println("The lookout is off (lookout in the configuration).")
			}
			rec := st.Lookout
			if rec.ReadAt == 0 {
				fmt.Println("Nothing was read from GitHub yet: ws watch does that.")
				return nil
			}
			fmt.Printf("What %s did on GitHub was last read %s ago. %d things wait for the lookout.\n", plain(rec.Login), ago(time.Since(time.UnixMilli(rec.ReadAt))), len(rec.Pending))
			for _, l := range rec.Pending {
				fmt.Println("  " + plain(l))
			}
			return nil
		},
	}
	buildCmd := &cobra.Command{
		Use:               "build <task>",
		Short:             "Start the session that builds a task whose plan is written",
		Long:              "ws does this by itself when a task that was planned first has its PLAN.md and its planner has stopped (ws watch): the planner is ended and a session on the model for tasks is started on the plan, with a conversation of its own.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(_ *cobra.Command, args []string) error {
			if fromSession() {
				return fmt.Errorf("a task's builder is started by ws, not by a session")
			}
			name := parkKey(root, args[0])
			if err := buildPlanned(w, cfg, name, time.Now()); err != nil {
				return err
			}
			fmt.Printf("%s is being built from its %s\n", name, planFile)
			return nil
		},
	}
	acceptCmd := &cobra.Command{
		Use:   "accept <task>",
		Short: "Take a task's work into its project, for its other tasks to build on: committed, not pushed",
		Long: `A project's manager takes a task's finished work into the project. What
the task staged to push (ws status ... --do push --push ...) is committed
as ws push would commit it, in your name and with the same checks, the
task's clone is given that commit, and the branch is copied into the
project's own repository for it, which has no remote and which every task
of the project can read ($WS_PROJECT_REPOS/<owner>/<name>.git). Files in
the task's results/ folder are copied to $WS_PROJECT_FILES/results/<task>/.
Nothing is pushed: that still waits for you, from the task's row.

--wave says which wave the work is of. --tests marks it as the project's
acceptance tests: the files it changes are then the project's, and later
work that changes them is refused unless --tests-changed gives the reason.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(c *cobra.Command, args []string) error {
			task := parkKey(root, args[0])
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			project := managerOf(root, task, readProjects(root), st)
			if project == "" {
				return fmt.Errorf("%s is not a task of a project", task)
			}
			// Through a project's door: only that project's tasks.
			if p := os.Getenv(fromProjectEnv); p != "" && project != p {
				return fmt.Errorf("%s is not a task of %s: a manager reaches only its own tasks", task, p)
			}
			var opt acceptOpts
			opt.Wave, _ = c.Flags().GetInt("wave")
			opt.Tests, _ = c.Flags().GetBool("tests")
			opt.Reason, _ = c.Flags().GetString("tests-changed")
			if c.Flags().Changed("tests-changed") && strings.TrimSpace(opt.Reason) == "" {
				return fmt.Errorf("--tests-changed takes the reason, in words")
			}
			recs, err := accept(w, project, task, opt, time.Now(), os.Stderr)
			var told []string
			for _, r := range recs {
				if r.Repo != "" {
					fmt.Printf("accepted %s: %s %s at %s, in %s/%s.git\n", task, r.Repo, r.Branch, r.Commit[:min(len(r.Commit), 9)], projectRepos(statePath, project), r.Repo)
					told = append(told, fmt.Sprintf("%s is committed as %s on %s in your clone", r.Repo, r.Commit[:min(len(r.Commit), 9)], r.Branch))
				}
				if r.Files > 0 {
					fmt.Printf("accepted %s: %s of results, in %s/%s/%s\n", task, plural(r.Files, "file"), projectFiles(statePath, project), resultsDir, task)
				}
			}
			// Its clone moved under it: said to it, unless the user has
			// it open in a window.
			if len(told) > 0 {
				if h, herr := findHolder(root, task); herr != nil || !h.Attached {
					_ = send(root, sessionsDir, home, task, "[ws] Your project's manager accepted your work into the project: "+strings.Join(told, "; ")+". Other tasks of the project build on it from there. It is not pushed: your step for the user stands as you said it, and you need not say it again. Do not amend or rebase that commit; further changes go on top of it, uncommitted, with a new message file.")
				}
			}
			return err
		},
	}
	acceptCmd.Flags().Int("wave", 0, "the wave the work is of")
	acceptCmd.Flags().Bool("tests", false, "it is the project's acceptance tests")
	acceptCmd.Flags().String("tests-changed", "", "why this work is let change the acceptance tests")
	waveCmd := &cobra.Command{
		Use:   "wave <project> <number>",
		Short: "Run a wave's tests on what is accepted for it, in a fresh session",
		Long: `Start a fresh session, in a sandbox of its own, that checks out what was
accepted for the wave from the project's repositories and runs what the
wave's "done when" line names. Its manager is told what it finds, and ws
project shows it. Run once for each set of commits accepted, one wave at a
time.`,
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: workspaceNames,
		RunE: func(_ *cobra.Command, args []string) error {
			project := parkKey(root, args[0])
			if p := os.Getenv(fromProjectEnv); p != "" && project != p {
				return fmt.Errorf("a manager runs the tests of its own project's waves: ws wave %s <number>", p)
			}
			n, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("%q is not a wave's number", args[1])
			}
			said, err := checkWave(w, cfg, project, n, time.Now())
			if said != "" {
				fmt.Println(said + ".")
			}
			return err
		},
	}
	verifyCmd := &cobra.Command{
		Use:   "verify <task> [what it was asked to do]",
		Short: "Have a fresh session check a task's work before it reaches you",
		Long: `Start a verifier for a task: a new session in a workspace of its own
(<task>-verify), which sees the task's workspace read-only and is told only
what the task was asked to do. It reads what the task staged and checks it
against the code, without building or testing it (CI does that once it is
pushed), and says "passes: ..." or "fails: ..." with ws status,
writing the detail to VERDICT.md. It fixes nothing and posts nothing.

A project's manager runs this for its own tasks before it lets their work
stand as staged, and hears the outcome as it hears its tasks. The verdict is
shown with the task's brief: in the preview, and at the top of ws post and
ws push. A verdict from before the task's last status is marked as such.

Run again for the same task, its verifier takes the new request in the same
workspace.`,
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: holderNames,
		RunE: func(_ *cobra.Command, args []string) error {
			task := strings.TrimRight(args[0], "/")
			if !exists(root, task) {
				if h, err := findHolder(root, task); err == nil && h.Workspace != "" {
					task = h.Workspace
				}
			}
			if !plainWorkspace(task) || !exists(root, task) {
				return fmt.Errorf("%s is not a workspace", args[0])
			}
			ps := readProjects(root)
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			name := verifierOf(task)
			switch {
			case ps[task].Name != "":
				return fmt.Errorf("%s is a project: verify one of its tasks", task)
			case st.Verifies[task].Task != "" || strings.HasSuffix(task, verifySuffix):
				return fmt.Errorf("%s is itself a verifier", task)
			case ps[name].Name != "":
				return fmt.Errorf("%s is a project: it cannot be %s's verifier", name, task)
			// A workspace of that name that ws verify did not make is
			// someone's own: never taken over.
			case exists(root, name) && st.Verifies[name].Task != task:
				return fmt.Errorf("%s exists already and is not %s's verifier: rename or remove it first", name, task)
			}
			project := managerOf(root, task, ps, st)
			// Through a project's door: only that project's tasks.
			if p := os.Getenv(fromProjectEnv); p != "" && project != p {
				return fmt.Errorf("%s is not a task of %s: a manager reaches only its own tasks", task, p)
			}
			// What is staged now is what the verdict will be of. Printed
			// first: it reads every file, and the state must not be held
			// that long.
			d, _ := loadDeclared(filepath.Join(root, task))
			// Only work to be pushed is verified. A review or replies are
			// words the user reads in full before posting, and once they
			// are posted or the work is pushed there is nothing left to
			// check: the task then declares no push.
			if len(d.Push) == 0 {
				return fmt.Errorf("%s has nothing staged to push, so there is nothing to verify: only work to commit and push is verified (a review or replies are read by the user as they post them, and what is already out is past checking). Do not ask again for this", task)
			}
			rec := verifyRec{Task: task, ID: newCheck(),
				Quick: stagedPrint(filepath.Join(root, task), d, false), Deep: stagedPrint(filepath.Join(root, task), d, true)}
			asked := ""
			if len(args) > 1 {
				asked = args[1]
			}
			// Recorded before its workspace is made: one that this stops
			// half way through is still the task's verifier at the next
			// try. Counted and recorded as one step: of several asked for
			// at once, only as many start as there is room for.
			waits, atWork := false, 0
			if err := verifyLocked(statePath, func() error {
				if st, err = loadState(statePath); err != nil {
					return err
				}
				if st.Verifies == nil {
					st.Verifies = map[string]verifyRec{}
				}
				if exists(root, name) && st.Verifies[name].Task != task { // made meanwhile
					return fmt.Errorf("%s exists already and is not %s's verifier: rename or remove it first", name, task)
				}
				now := time.Now()
				// Those whose task is gone are forgotten.
				maps.DeleteFunc(st.Verifies, func(v string, r verifyRec) bool { return v != name && (!exists(root, v) || !exists(root, r.Task)) })
				maps.DeleteFunc(st.VerifyQueue, func(t string, _ verifyWait) bool { return t != task && !exists(root, t) })
				// With as many at work as the machine takes, this one
				// waits its turn: the watcher starts it. The task's
				// verifier as it stands, and its verdict, stay until then.
				if limit := verifyLimit(cfg); limit > 0 {
					if atWork = len(verifiersAtWork(root, st, holders(root), name, now)); atWork >= limit {
						wait := st.VerifyQueue[task]
						if wait.At == 0 {
							wait.At = now.UnixMilli()
						}
						if r := []rune(asked); len(r) > verifyAsked {
							asked = string(r[:verifyAsked])
						}
						wait.Asked, wait.Project, waits = asked, os.Getenv(fromProjectEnv), true
						if st.VerifyQueue == nil {
							st.VerifyQueue = map[string]verifyWait{}
						}
						st.VerifyQueue[task] = wait
						return st.save(statePath)
					}
				}
				rec.At = now.UnixMilli()
				st.Verifies[name] = rec
				return st.save(statePath)
			}); err != nil {
				return err
			}
			if waits {
				fmt.Printf("queued: %d verifiers are at work, which is as many as run at once. ws starts %s when one of them has stopped, and you hear its verdict as usual: do not ask again, and do not wait on it.\n", atWork, name)
				return nil
			}
			if _, err := workspace(cfg, root, name, nil); err != nil {
				return err
			}
			// A task's verifier is a task of the same project: its manager
			// hears what it says.
			if project != "" {
				// Locked like the record above: another ws verify, saving
				// the state it read before this, must not undo it.
				if err := verifyLocked(statePath, func() error { return setTasksHeld(w, project, []string{name}, true) }); err != nil {
					return err
				}
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			// Started as the user's own command, not through the door:
			// only ws verify speaks to a verifier.
			cmd := exec.Command(self, "start", name, "-p", verifyPrompt(root, task, asked, rec.ID))
			cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
				return strings.HasPrefix(kv, fromProjectEnv+"=") || strings.HasPrefix(kv, viaDoorEnv+"=")
			})
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				return err
			}
			// Only now is it no longer waiting its turn: one that did not
			// start stays in the queue, to be tried again and, in the
			// end, reported.
			return verifyLocked(statePath, func() error {
				st, err := loadState(statePath)
				if err != nil {
					return err
				}
				if _, ok := st.VerifyQueue[task]; !ok {
					return nil
				}
				delete(st.VerifyQueue, task)
				return st.save(statePath)
			})
		},
	}
	startCmd.Flags().BoolP("skip-permissions", "d", false, "start Claude with no prompt (it never asks for permission in a sandbox, with or without this)")

	rowNames := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		rs, _ := w.collectFast(time.Now())
		var names []string
		for _, r := range rs {
			if !slices.Contains(names, r.Name()) {
				names = append(names, r.Name())
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}

	logCmd := &cobra.Command{
		Use:               "log <name>",
		Short:             "Print the last messages of a session's conversation",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: rowNames,
		RunE: func(c *cobra.Command, args []string) error {
			n, _ := c.Flags().GetInt("number")
			r, err := w.findSession(args[0])
			if err != nil {
				return err
			}
			path := transcriptPath(w.projectsDir, r.SessionID)
			if path == "" {
				return fmt.Errorf("no transcript found for %s", args[0])
			}
			msgs := lastMessages(path, 4<<20)
			cols, _ := termSize()
			s := screen{colour: cols > 0 && os.Getenv("NO_COLOR") == ""}
			for _, m := range msgs[max(0, len(msgs)-max(n, 0)):] {
				who := map[string]string{"user": "you", "assistant": "claude"}[m.Role]
				fmt.Println(s.paint(bold, fmt.Sprintf("── %s, %s", who, m.At.Local().Format("02/01 15:04"))))
				if m.Text != "" {
					fmt.Println(m.Text)
				}
				if m.Question != "" {
					fmt.Println("Question: " + m.Question)
				}
				fmt.Println()
			}
			return nil
		},
	}
	logCmd.Flags().IntP("number", "n", 5, "how many messages")

	priorityCmd := &cobra.Command{
		Use:   "priority [<project or row>... <urgent|high|normal|low|auto>]",
		Short: "Say what comes first: set the priority of a project or a row, or list them",
		Long: `Set what comes first. A priority is urgent, high, normal or low. Set on a
project, its pull requests and tasks take it; set on a single row (a workspace
or a pull request), it holds for that row alone. What you set always stands.

Where you set none, ws works one out: from what Linear says of the linked
issue or project, from a person who has waited a day or more for you, and
from work that other pull requests wait on. "auto" hands a priority back to
ws. When ws works out something more pressing than what you set, the row says
so, and it is yours to change.

The Inbox lists the more pressing first, and among those what frees the most
other work. Managers and the control session are told the priorities, and
sessions of more pressing work are woken and verified first.

  ws priority                              what is set, and what ws worked out
  ws priority dapr-post-quantum urgent
  ws priority dapr/js-sdk#967 low
  ws priority dapr-post-quantum auto`,
		ValidArgsFunction: rowNames,
		RunE: func(c *cobra.Command, args []string) error {
			gh, _ := loadGitHub()
			rs, err := w.fast(time.Now(), loadProjects(root), gh)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				asJSON, _ := c.Flags().GetBool("json")
				return printPriorities(os.Stdout, rs, asJSON)
			}
			if len(args) < 2 {
				return fmt.Errorf("say which, then the priority: ws priority <project or row> urgent|high|normal|low|auto")
			}
			level, names := strings.ToLower(args[len(args)-1]), slices.Clone(args[:len(args)-1])
			ps := readProjects(root)
			for i, n := range names {
				if pr, ok := prKey(n); ok {
					names[i] = strings.ToLower(pr)
					continue
				}
				_, isProject := ps[n]
				if !isProject && !exists(root, n) && !slices.ContainsFunc(rs, func(r row) bool { return r.Name() == n }) {
					return fmt.Errorf("no project or row named %q (see ws)", n)
				}
			}
			if err := setPriority(statePath, level, names...); err != nil {
				return err
			}
			if level == "auto" {
				fmt.Printf("%s: left to ws\n", strings.Join(names, ", "))
			} else {
				fmt.Printf("%s: %s\n", strings.Join(names, ", "), level)
			}
			return nil
		},
	}
	priorityCmd.Flags().Bool("json", false, "print as JSON")

	idleCmd := &cobra.Command{
		Use:   "idle",
		Short: "List the idle sessions ws would stop to free memory, or stop them now",
		Long: `A Claude session at its prompt still holds memory. ws watch stops a session
that has been idle for the configured time (idleStopHours), one at a time: its
conversation is on disk, its row stays in the list as it stood, marked
stopped, and it is started again with the conversation carried on when there
is something for it (a change on its pull requests, ws send, ws open).

Never stopped: a session that is busy, shows a question, is open in a window,
only just finished, has a background shell or containers running, or was
handed something in the last ten minutes. Nor control or the dev window.

  ws idle          what would be stopped, and why each other one is not
  ws idle --now    stop every one that can be, whatever its idle time`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			stopNow, _ := c.Flags().GetBool("now")
			return idleCommand(w, loadConfig(), os.Stdout, stopNow)
		},
	}
	idleCmd.Flags().Bool("now", false, "stop every session that can be stopped now")

	tryCmd := &cobra.Command{
		Use:   "try [<key> <value>|<key> reset|reset]",
		Short: "Switch one of the redesign's new behaviours on or off at once, to try it",
		Long: `The redesign of ws lands in stages, each behind a key that is off by
default. The keys are in the configuration NixOS generates, so changing one
there takes a rebuild. ws try sets a trial that every ws process takes up
within a few seconds, with no rebuild: switch a stage on, look, switch it off.

  ws try                     every key: its value, and whether from NixOS or a trial
  ws try stuck.detect on     set a trial
  ws try stuck.detect reset  drop it: the key is as NixOS has it again
  ws try reset               drop every trial

A trial does something only once the build with that stage is on the machine.
Two keys need another: stuck.move needs stuck.detect, and newWork.run needs
newWork.enable. A key you want to keep goes into your NixOS configuration
(me.shell.cdgo.<key>). Trials touch these keys only, never the rest of the
configuration, and only you can set them: no session can.`,
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			var out []string
			if len(args) == 0 {
				out = append(out, "reset")
				for _, k := range tryKeys {
					out = append(out, k.name)
				}
			} else if k, ok := tryKeyNamed(args[0]); ok && len(args) == 1 {
				out = append(slices.Clone(k.values), "reset")
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(_ *cobra.Command, args []string) error {
			return tryCommand(os.Stdout, trialsPath(), configWithoutTrials(), args)
		},
	}

	gcCmd := &cobra.Command{
		Use:   "gc [<workspace>...]",
		Short: "List the finished workspaces that are safe to remove, and remove them on your yes",
		Long: `ws never removes a workspace by itself, so finished ones pile up with their
clones, container stores and conversations. ws gc lists the workspaces that
are finished and hold nothing that exists nowhere else, and what each takes.

A workspace is finished when the pull requests it names are merged or closed,
when you marked it done, or when its session said done. It is offered only
when, besides: no sandbox or session is in it, no clone holds changes, commits
or stashes that no remote has (git is asked, each time), nothing in it is
staged for you to post or push, it is not part of an open project, it was not
used in the last three days, and its notes are in the machine's backup. One
check that fails, or cannot be made, keeps it, and the list says which.

  ws gc                      the list: safe to remove, and finished but kept
  ws gc --remove [<ws>...]   move the safe ones to the trash, after your yes
  ws gc --containers [<ws>...]  clear the container stores of workspaces with
                             no sandbox open: images are pulled again
  ws gc --trash              what is in the trash, and when each is deleted
  ws gc --restore <ws>       bring one back, as it was
  ws gc --empty              delete the trash now, for good
  ws gc --report             for a weekly job: one line on the intake list
                             when something is safe to remove. Removes nothing

What is removed is moved to ~/sandbox/.trash with its conversations, and
deleted for good by the watcher after the configured number of days. Nothing
else in ws deletes a workspace.`,
		ValidArgsFunction: rowNames,
		RunE: func(c *cobra.Command, args []string) error {
			flag := func(n string) bool { b, _ := c.Flags().GetBool(n); return b }
			restore, _ := c.Flags().GetString("restore")
			if flag("report") {
				return gcReport(w, loadConfig(), os.Stdout, time.Now())
			}
			return gcCommand(w, loadConfig(), os.Stdin, os.Stdout, args, flag("remove"), flag("containers"), flag("trash"), flag("empty"), flag("json"), restore)
		},
	}
	gcCmd.Flags().Bool("remove", false, "move what is safe to remove to the trash, after your yes")
	gcCmd.Flags().Bool("containers", false, "clear the container stores of workspaces with no sandbox open")
	gcCmd.Flags().Bool("trash", false, "list the trash")
	gcCmd.Flags().Bool("empty", false, "delete the trash now, for good")
	gcCmd.Flags().String("restore", "", "bring a workspace back from the trash")
	gcCmd.Flags().Bool("json", false, "print the list as JSON")
	gcCmd.Flags().Bool("report", false, "work the list out with no terminal and file one line on the intake list when something is safe to remove: for a weekly job")

	waitCmd := &cobra.Command{
		Use:   "wait <name>...",
		Short: "Set a row to wait for GitHub: nothing is left for you on it until something happens there",
		Long: `Move a row out of the Inbox to WAITING ON OTHERS, for when you have done your
part and it now waits on a reviewer, an author or CI. It comes back by itself
when something happens on its pull request (a review, a comment, a failed or
passed check, a merge), or when its session asks something or says where it
stands anew. The name is the one in the NAME column, or a pull request.

  ws wait dapr-pr-11295
  ws wait dapr/js-sdk#967
  ws wait --off dapr-pr-11295     it is yours to act on again`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: rowNames,
		RunE: func(c *cobra.Command, args []string) error {
			off, _ := c.Flags().GetBool("off")
			names := make([]string, len(args))
			for i, a := range args {
				names[i] = a
				if pr, ok := prKey(a); ok {
					names[i] = strings.ToLower(pr)
				}
			}
			if !off {
				gh, _ := loadGitHub()
				rs, err := w.fast(time.Now(), loadProjects(root), gh)
				if err != nil {
					return err
				}
				for _, n := range names {
					if !slices.ContainsFunc(rs, func(r row) bool { return r.Name() == n || (r.Kind != "github" && r.Workspace == n) }) {
						return fmt.Errorf("no row named %q (see `ws -a`)", n)
					}
				}
			}
			return setWaiting(statePath, off, names...)
		},
	}
	waitCmd.Flags().Bool("off", false, "take the wait back: the row is yours to act on again")

	snoozeCmd := &cobra.Command{
		Use:   "snooze <name> [duration]",
		Short: "Move a row to QUIET for a while (default 1h), by the name ws shows",
		Long: `Move a row to QUIET until the time is up, for example "ws snooze docs 3h".
The name is the one in the NAME column. "ws snooze <name> 0" ends a snooze.`,
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: rowNames,
		RunE: func(_ *cobra.Command, args []string) error {
			d := time.Hour
			if len(args) == 2 {
				var err error
				if d, err = time.ParseDuration(args[1]); err != nil {
					return fmt.Errorf("duration: %w (for example 30m, 3h)", err)
				}
			}
			name := args[0]
			if pr, ok := prKey(name); ok {
				name = pr
			}
			now := time.Now()
			// Looked at first, and the state changed under the lock after:
			// what another wrote meanwhile is kept.
			if d > 0 {
				// Live: the row may be a session that has just started.
				gh, _ := loadGitHub()
				rs, err := w.fast(now, loadProjects(root), gh)
				if err != nil {
					return err
				}
				if !slices.ContainsFunc(rs, func(r row) bool { return r.Name() == name }) {
					return fmt.Errorf("no row named %q (see `ws -a`)", name)
				}
			}
			return verifyLocked(statePath, func() error {
				st, err := loadState(statePath)
				if err != nil {
					return err
				}
				if st.Snoozed == nil {
					st.Snoozed = map[string]int64{}
				}
				for k, until := range st.Snoozed { // drop the ones that ended
					if until < now.UnixMilli() {
						delete(st.Snoozed, k)
					}
				}
				if d <= 0 {
					delete(st.Snoozed, name)
				} else {
					st.Snoozed[name] = now.Add(d).UnixMilli()
				}
				return st.save(statePath)
			})
		},
	}

	prepCmd := &cobra.Command{
		Use:   "prep <pull request> [-- claude options]",
		Short: "Set up a pull request's workspace and start Claude drafting what you owe it",
		Long: `Check the pull request out in its workspace (as cdpr does) and start a
sandbox with no window, running Claude on it: a review for someone else's pull
request, replies to the comments on yours, or a fix for failing CI. Claude
drafts only; nothing is posted. Options after "--" are passed to claude.`,
		Example: `  ws prep dapr/dapr#9123
  ws prep https://github.com/dapr/kit/pull/173 -- --model opus`,
		Args: func(c *cobra.Command, args []string) error {
			if len(args) == 0 || c.ArgsLenAtDash() == 0 {
				return fmt.Errorf("requires a pull request")
			}
			return nil
		},
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			var prs []string
			if c, ok := loadGitHub(); ok && len(args) == 0 {
				for _, it := range c.Items {
					prs = append(prs, it.PR+"\t"+it.Reason)
				}
			}
			return prs, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			var claudeArgs []string
			if n := c.ArgsLenAtDash(); n >= 0 {
				args, claudeArgs = args[:n], args[n:]
			}
			pr, ok := prKey(args[0])
			if !ok || len(args) != 1 {
				return fmt.Errorf("not a pull request: %s (use owner/repo#number or its URL)", strings.Join(args, " "))
			}
			name, _, err := prep(root, pr, claudeArgs)
			if err == nil {
				fmt.Printf("`ws open %s` to see it\n", name)
			}
			return err
		},
	}

	askCmd := &cobra.Command{
		Use:     "control [message]",
		Aliases: []string{"ask"},
		Short:   "Open the control Claude, which sees every session; Ctrl+\\ leaves it running",
		Long: `Open the control Claude in this terminal, starting it if needed. With a
message, it is typed in for you, so the answer appears when the view opens.
Its view has an orange CONTROL bar on top, so it is never mistaken for a
workspace's session.
The control Claude can see every session and the GitHub inbox, suggests what to
do next, and can message a session after you approve it. Ctrl+\ leaves it
running and remembering the conversation.`,
		Example: `  ws control
  ws control 'what should I do next?'
  ws control 'tell the docs session to use main'`,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(_ *cobra.Command, args []string) error {
			return ask(w, home, strings.Join(args, " "))
		},
	}

	devCmd := &cobra.Command{
		Use:   "dev",
		Short: "Open the dev window: Claude on ws and this machine's configuration, with a shell beside it",
		Long: `Open the dev window in this terminal, starting it if needed: on the left a
Claude session in the directory of this machine's configuration, carrying on
its last conversation there, and on the right a shell in the same directory.
Its view has a blue DEV bar on top.

Claude runs in a sandbox of its own, without permission prompts: it can
change that directory and build it, and sees the workspaces read-only. It
cannot switch the machine to what it built, which needs root: that is for
the shell beside it, which is yours, on the host. ws stop and ws reload
leave the window alone; ws kill dev stops it.

F9 moves between the two panes (or click one). Ctrl+\ leaves it running.

To carry on a conversation from before the window existed, type /resume in
its Claude and pick it.`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(*cobra.Command, []string) error {
			return openDev(w, cfg.Dev.Dir)
		},
	}

	briefCmd := &cobra.Command{
		Use:   "brief [-- claude options]",
		Short: "Print the control Claude's short list of what to do next",
		Long: `Run the control Claude once, read-only, and print what to do next: the
single most useful action, then up to five items in order. Options after "--"
are passed to claude, for example "-- --model sonnet" for a cheaper brief.`,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(_ *cobra.Command, args []string) error {
			// The same rows the ws screen shows, so its "Next" line matches.
			rs, _, err := w.collect(time.Now(), false)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "Asking the control Claude; this can take a minute.")
			text, err := brief(home, attentionKey(rs), args, os.Stderr)
			if err != nil {
				return err
			}
			fmt.Println()
			fmt.Println(text)
			fmt.Fprintln(os.Stderr, "\nFor a session's exact steps: ws next <name>")
			return nil
		},
	}

	accs := accounts{home: home, whois: tokenOwner}
	accountNames := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return accs.names(), cobra.ShellCompDirectiveNoFileComp
	}
	accountCmd := &cobra.Command{
		Use:   "account",
		Short: "Show each Claude account's usage, and switch between them",
		Long: `List your Claude accounts with their session, week and per-model week
usage, as /usage shows them, and which one is live. Every sandbox shares the
live login; "ws account use" switches it.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			// Asked for by hand: a fresher reading than the list keeps, but
			// not a new one at every call.
			list := accs.list(5 * time.Minute)
			if asJSON, _ := c.Flags().GetBool("json"); asJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(list)
			}
			cols, _ := termSize()
			printAccounts(os.Stdout, list, screen{colour: cols > 0 && os.Getenv("NO_COLOR") == ""}, time.Now())
			return nil
		},
	}
	accountCmd.Flags().Bool("json", false, "print the accounts as JSON")
	accountCmd.AddCommand(
		&cobra.Command{
			Use:   "use <name>",
			Short: "Make an account the live login for every session",
			Long: `Make an account the live login. New sessions use it at once; running ones
move over at their next request. The live login's latest tokens are first
saved back into its own profile.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: accountNames,
			RunE: func(_ *cobra.Command, args []string) error {
				if err := accs.use(args[0]); err != nil {
					return err
				}
				// Your own choice holds: ws does not go back to an earlier
				// account while this one has room (ws account order).
				if len(accs.order()) > 0 {
					accs.hold(args[0])
				}
				fmt.Printf("%s is live: new sessions use it now, running ones at their next request.\n", args[0])
				return nil
			},
		},
		withFlags(func(c *cobra.Command) {
			c.Flags().Bool("off", false, "stop watching")
			c.Flags().String("until", "", "when it ends: 24/12 12:00, 24/12/2026 12:00 or 12:00, local time (default: until --off)")
		}, &cobra.Command{
			Use:   "stay [<name>]",
			Short: "Be told, loudly and on the phone, whenever another account than this one is live",
			Long: `Name the account that is to stay the live login. While another one is
live (ws switched by itself, a session logged in, or you did), ws watch says
so at once with an urgent notification, on the desktop and on the phone,
and again every 15 minutes until it is live again. It does not switch back:
ws account use <name> does. With no name, it says what is watched.

  ws account stay personal --until '24/12 12:00'
  ws account stay --off`,
			Args:              cobra.MaximumNArgs(1),
			ValidArgsFunction: accountNames,
			RunE: func(c *cobra.Command, args []string) error {
				now := time.Now()
				if off, _ := c.Flags().GetBool("off"); off {
					if len(args) > 0 {
						return fmt.Errorf("--off takes no name")
					}
					if err := accs.setStay(stay{}); err != nil {
						return err
					}
					fmt.Println("No account is watched.")
					return nil
				}
				if len(args) == 0 {
					s, ok := accs.staying(now)
					if !ok {
						fmt.Println("No account is watched: ws account stay <name> [--until '24/12 12:00']")
						return nil
					}
					till := "until ws account stay --off"
					if s.Until != 0 {
						till = "until " + time.Unix(s.Until, 0).Format("02/01/2006 15:04")
					}
					fmt.Printf("%s is to stay live, %s. Live now: %s.\n", s.Name, till, cmp.Or(accs.liveName(), "an account with no profile"))
					return nil
				}
				if !slices.Contains(accs.names(), args[0]) {
					return fmt.Errorf("no account named %q: ws account lists them", args[0])
				}
				s := stay{Name: args[0]}
				if u, _ := c.Flags().GetString("until"); u != "" {
					t, err := stayUntil(u, now)
					if err != nil {
						return err
					}
					s.Until = t.Unix()
				}
				if err := accs.setStay(s); err != nil {
					return err
				}
				live := accs.liveName()
				fmt.Printf("%s is to stay live: ws watch tells you, here and on the phone, whenever another account is. Live now: %s.\n", s.Name, cmp.Or(live, "an account with no profile"))
				if live != s.Name {
					fmt.Printf("It is not live now, so the first alert comes within a minute. ws account use %s makes it live.\n", s.Name)
				}
				return nil
			},
		}),
		withFlags(func(c *cobra.Command) {
			c.Flags().Bool("off", false, "stop switching by itself")
		}, &cobra.Command{
			Use:   "order [<name>...]",
			Short: "Say in which order the accounts are used, for ws to switch between them by itself",
			Long: `Name the accounts in the order they are to be used. ws watch then keeps
the first that has room as the live login: it leaves the live account for a
later one only when the live one is at 95% of any limit Anthropic lists for
it (session, week, or a week for one model), and
comes back to an earlier one the minute that one's limit resets.

  ws account order work-a work-b personal   work-a first, personal as the last resort
  ws account order                          show the order
  ws account order --off                    stop switching by itself

A switch moves every session at their next request, and each then reads its
conversation anew on the other account, which costs tokens: so ws does not
switch to and fro. An account you switch to yourself (ws account use) is kept
until it is full. It never switches to an account it has no reading of, and
says so when the live one is full and nothing else is known to have room.`,
			ValidArgsFunction: accountNames,
			RunE: func(c *cobra.Command, args []string) error {
				off, _ := c.Flags().GetBool("off")
				switch {
				case off:
					if err := accs.setOrder(nil); err != nil {
						return err
					}
					fmt.Println("ws no longer switches accounts by itself.")
				case len(args) > 0:
					if err := accs.setOrder(args); err != nil {
						return err
					}
					fmt.Printf("Used in this order: %s. ws watch switches between them by itself.\n", strings.Join(args, ", "))
				case len(accs.order()) == 0:
					fmt.Println("No order set: ws does not switch accounts by itself (ws account order <name>...).")
				default:
					fmt.Printf("Used in this order: %s.\n", strings.Join(accs.order(), ", "))
				}
				return nil
			},
		}),
		&cobra.Command{
			Use:               "save <name>",
			Short:             "Save the live login as a named account",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE:              func(_ *cobra.Command, args []string) error { return accs.save(args[0]) },
		},
		&cobra.Command{
			Use:   "add <name>",
			Short: "Log in to another Claude account and save it, without touching the live login",
			Long: `Log in to another Claude account and save it as a profile. The login runs
in a separate Claude Code config, so the live login and running sessions are
not touched. Run it in a terminal: it opens the browser login.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(_ *cobra.Command, args []string) error {
				if err := accs.add(args[0]); err != nil {
					return err
				}
				fmt.Printf("saved %s; `ws account use %s` makes it live\n", args[0], args[0])
				return nil
			},
		},
	)

	nextCmd := &cobra.Command{
		Use:   "next <name>",
		Short: "Hand a session what the brief said about it, and get your exact next steps from it",
		Long: `Send a session what the last "ws brief" said about it, ask it to do what it
can itself and then list exactly what is left for you as copy-and-paste
steps, and open it so you can read the answer. A workspace with no sandbox
running gets one, with Claude started on the same message. The session must
be idle at its prompt.`,
		Example: `  ws brief
  ws next workflow-detached-fix
  ws next -b workflow-pubsub-ordering`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: rowNames,
		RunE: func(c *cobra.Command, args []string) error {
			bg, _ := c.Flags().GetBool("background")
			return next(w, home, args[0], bg)
		},
	}
	nextCmd.Flags().BoolP("background", "b", false, "send without opening the session")

	projectCmd := &cobra.Command{
		Use:   "project [name]",
		Short: "List projects, or show one project's waves of pull requests",
		Long: `A project is a workspace with a PROJECT.md: its goal on line 1, and its waves
of pull requests as checkbox lines naming them:

  # Retention policies for workflow history

  ## Waves
  - [x] 1. Core API: dapr/dapr#9123, dapr/dapr#9130
  - [ ] 2. SDK support

The workspace's Claude session keeps the file current. Your pull requests are
also found from the branches in the workspace's clones. With no session
running, a project with nothing happening for 3 days is stalled, and needs
you now after 7.`,
		Args: cobra.MaximumNArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			var names []string
			if len(args) == 0 {
				for n, p := range loadProjects(root) {
					names = append(names, n+"\t"+p.Goal)
				}
			}
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			asJSON, _ := c.Flags().GetBool("json")
			cols, _ := termSize()
			s := screen{now: time.Now(), colour: cols > 0 && os.Getenv("NO_COLOR") == "", width: cols}
			name := ""
			if len(args) == 1 {
				name = parkKey(root, args[0])
			}
			return showProjects(w, name, asJSON, os.Stdout, s)
		},
	}
	projectCmd.Flags().Bool("json", false, "print as JSON, for scripts and the control Claude")
	newCmd := &cobra.Command{
		Use:   "new <workspace> <goal>",
		Short: "Make a workspace a project: write its PROJECT.md with the goal",
		Long: `Make a workspace a project, and its session the project's manager. The
workspace is made when it is not there yet. With --pr, the pull requests
given are its first wave, and their workspaces its tasks: for a batch of
pull requests that belong together (a list someone asked to have reviewed).

Without --pr the project starts in its design phase: its manager is started
on writing DESIGN.md and the waves, a second session reads the design, and
it then comes to your list to agree to. Nothing of the project or its tasks
is pushed before that. --no-design leaves that phase out.

  ws project new docs-round 'Review the docs pull requests Marc asked for' --pr diagridio/docs#1719 --pr diagridio/docs#1730`,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: workspaceNames,
		RunE: func(c *cobra.Command, args []string) error {
			var prs []string
			given, _ := c.Flags().GetStringArray("pr")
			for _, g := range given {
				pr, ok := prKey(g)
				if !ok {
					return fmt.Errorf("%q is not a pull request (owner/repo#123 or its link)", g)
				}
				prs = append(prs, pr)
			}
			// Before anything is made: a name ws keeps for the sessions
			// it starts by itself is not taken by a session's try.
			if name := strings.TrimRight(args[0], "/"); fromSession() && (wsMadeName(loadStateOr(statePath), name) || strings.HasSuffix(name, readerSuffix) || strings.HasSuffix(name, waveSuffix) || strings.HasSuffix(name, verifySuffix)) {
				return fmt.Errorf("%s is the name of a session ws starts by itself for a project: choose another", name)
			}
			if name := strings.TrimRight(args[0], "/"); !exists(root, name) {
				if _, err := workspace(cfg, root, name, nil); err != nil {
					return err
				}
			}
			// A project with nothing to land yet starts with its design
			// (campaign.go): its manager is started on it here, and
			// nothing of it is pushed until the user has agreed to it.
			noDesign, _ := c.Flags().GetBool("no-design")
			design := len(prs) == 0 && !noDesign
			name := parkKey(root, args[0])
			// A project whose design is not agreed to is not made anew by
			// a session: that would be a way around the user's yes.
			// Nor is one ws keeps a record of, nor a workspace ws starts
			// by itself (a design's reader, a wave's tests): a session
			// would choose what that one is told.
			if fromSession() {
				st := loadStateOr(statePath)
				_, known := st.Designs[name]
				switch {
				case st.phaseOf(name) == phaseDesign && exists(root, name):
					return fmt.Errorf("%s is a project in its design phase already: only the user makes it anew", name)
				case known:
					return fmt.Errorf("%s is a project ws keeps a record of already: only the user makes it anew", name)
				case exists(root, name) && (st.Tasks[name] != "" || st.Verifies[name].Task != "" || strings.HasSuffix(name, verifySuffix) || managerOf(root, name, readProjects(root), st) != ""):
					return fmt.Errorf("%s is a task or a verifier of a project already: only the user makes it a project", name)
				case wsMadeName(st, name) || strings.HasSuffix(name, readerSuffix) || strings.HasSuffix(name, waveSuffix):
					return fmt.Errorf("%s is the name of a session ws starts by itself for a project: choose another", name)
				}
			}
			if err := newProject(root, args[0], strings.Join(args[1:], " "), prs, design); err != nil {
				return err
			}
			if err := setManagers(w, args[:1], true); err != nil {
				return err
			}
			// Nothing is carried over from a project that had the name
			// before.
			if err := resetDesign(w, name, design, time.Now()); err != nil || !design {
				return err
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "%s is in its design phase. Its manager writes the design now; it comes to your Inbox, read by a second session first, for you to agree to.\n", name)
			cmd := exec.Command(self, "start", name, "-p", designPrompt)
			cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
				return strings.HasPrefix(kv, fromProjectEnv+"=") || strings.HasPrefix(kv, viaDoorEnv+"=")
			})
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			return cmd.Run()
		},
	}
	newCmd.Flags().StringArray("pr", nil, "a pull request of its first wave (owner/repo#123 or its link); give it once for each")
	newCmd.Flags().Bool("no-design", false, "no design phase: its manager plans the waves and starts")
	designCmd := &cobra.Command{
		Use:   "design <project>",
		Short: "Give a project that is under way a design phase",
		Long: `Put a project that exists into its design phase, as one made with
ws project new starts in: its manager writes DESIGN.md and the waves with
what each is done by, a second session reads the design, and it comes to
your list to agree to. Until you have, nothing new of the project or its
tasks is pushed. Work on its pull requests that are open now goes on being
pushed (answers to reviews, fixes for CI): run it again on a project in its
design phase to note those that are open then. Its PROJECT.md, its tasks and
what has landed stay as they are. It also gets LOG.md and DECISIONS.md, from which its manager is
started afresh from time to time, and its session becomes its manager when
it was not.

  ws project design payload-encryption`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(_ *cobra.Command, args []string) error {
			name := parkKey(root, args[0])
			// A project's own sessions do not decide what it is held to.
			if p := os.Getenv(fromProjectEnv); p != "" {
				return fmt.Errorf("a project's design phase is given by the user or the control session, not from within a project")
			}
			// One in its design phase already: its pull requests that
			// are open are noted, so that work on them is pushed.
			if loadStateOr(statePath).phaseOf(name) == phaseDesign {
				// What is let past the design phase is the user's to say.
				if fromSession() {
					return fmt.Errorf("%s is in its design phase already. Which of its pull requests are still pushed to is the user's to say, in their own shell: ws project design %s", name, name)
				}
				heads, err := keepOpen(w, name)
				if err != nil {
					return err
				}
				if len(heads) == 0 {
					fmt.Printf("%s is in its design phase already, and its waves name no pull request of yours that is open: nothing of it is pushed until you agree to its design.\n", name)
					return nil
				}
				fmt.Printf("%s is in its design phase already. Work on its pull requests that are open is pushed all the same: %s. Nothing else of it is, until you agree to its design.\n", name, strings.Join(heads, ", "))
				return nil
			}
			undo, wasManager, err := designExisting(w, name, time.Now())
			if err != nil {
				return err
			}
			later, err := tellCarried(w, cfg, home, name, "[ws] "+designAgainPrompt(), !wasManager)
			if err != nil {
				undo()
				return fmt.Errorf("%s was not given a design phase, since its manager could not be told: %w", name, err)
			}
			fmt.Fprintf(os.Stderr, "%s is in its design phase. Its manager writes the design now; it comes to your Inbox, read by a second session first, for you to agree to. Nothing more of it or its tasks is pushed until then.\n", name)
			if later {
				fmt.Fprintf(os.Stderr, "Its session is open in a window and was not a manager before: it reaches ws for its tasks once it has been started again (ws reload %s).\n", name)
			}
			return nil
		},
	}
	limitCmd := &cobra.Command{
		Use:   "limit <project>",
		Short: "Set what one project may take: what waits on you, its tokens a day, its models",
		Long: `Set a project's own limits, in place of the machine's (projectWaitCap,
projectTokensPerDay). Its manager starts no new task while that many of
the project's rows wait on you, or once the project has used that many
tokens today (in millions, as ws weighs them: written 5, cache written
1.25, sent 1, cache read 0.1). Tasks that exist carry on. 0 is no limit.

--model sets the model for one kind of the project's sessions, used when a
session next starts: manager=<model>, planner=<model>, task=<model> or
verifier=<model>.

  ws project limit payload-encryption --waiting 4 --tokens 150 --model task=sonnet`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(c *cobra.Command, args []string) error {
			// From the control session the user is asked to allow it; never
			// from a project's own sessions, which the limits hold.
			if os.Getenv(fromProjectEnv) != "" {
				return fmt.Errorf("a project's limits are the user's to set, not its own sessions'")
			}
			var waiting *int
			var tokens *float64
			if c.Flags().Changed("waiting") {
				n, _ := c.Flags().GetInt("waiting")
				waiting = &n
			}
			if c.Flags().Changed("tokens") {
				n, _ := c.Flags().GetFloat64("tokens")
				tokens = &n
			}
			models, _ := c.Flags().GetStringArray("model")
			name := parkKey(root, args[0])
			if err := setLimits(w, name, waiting, tokens, models, time.Now()); err != nil {
				return err
			}
			return showProjects(w, name, false, os.Stdout, screen{now: time.Now()})
		},
	}
	limitCmd.Flags().Int("waiting", 0, "rows of the project that may wait on you before no new task is started; 0 for no limit")
	limitCmd.Flags().Float64("tokens", 0, "millions of weighed tokens a day; 0 for no limit")
	limitCmd.Flags().StringArray("model", nil, "kind=model, for manager, task or verifier; kind= alone takes it away")
	projectCmd.AddCommand(limitCmd)
	projectCmd.AddCommand(designCmd)
	// The user's yes to a design, and the second reader's start: on the
	// host only. A door refuses both (door.go, manager.go).
	projectCmd.AddCommand(&cobra.Command{
		Use:               "agree <project>",
		Short:             "Agree to a project's design: its build phase starts",
		Long:              "The user's yes to the design in a project's DESIGN.md, as it is now: the project leaves its design phase, its manager is told and its work may be pushed. Enter on the project's row in the list asks for this after showing the design.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(_ *cobra.Command, args []string) error {
			if fromSession() {
				return fmt.Errorf("agreeing to a design is the user's, in their own shell")
			}
			name := parkKey(root, args[0])
			told, err := designAgreed(w, name, nil, time.Now(), func(text string) error { return send(root, sessionsDir, home, name, text) })
			switch {
			case err != nil:
				return err
			case told:
				fmt.Printf("%s is in its build phase, and its manager is told.\n", name)
			default:
				fmt.Printf("%s is in its build phase. Its manager could not be told just now: ws tells it as soon as it can be.\n", name)
			}
			return nil
		},
	})
	projectCmd.AddCommand(&cobra.Command{
		Use:               "reader <project>",
		Short:             "Give a project's design to a second reader, a fresh session that looks for what is wrong with it",
		Long:              "ws does this by itself when a project in its design phase puts its design to you (ws watch). The reader works in a workspace of its own on a copy of the design, and its verdict is shown beside the design.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(_ *cobra.Command, args []string) error {
			if fromSession() {
				return fmt.Errorf("a second reader is started by ws, not by a session")
			}
			return readDesign(w, cfg, parkKey(root, args[0]), time.Now())
		},
	})
	projectCmd.AddCommand(newCmd)
	// Whether a project's session is its manager. Said here, on the host:
	// a PROJECT.md alone, which a session can write, opens no door.
	manage := &cobra.Command{
		Use:   "manage <project>...",
		Short: "Make a project's session its manager, with a door to ws for its tasks (--off takes it away)",
		Long: `Make the session of a project its manager: it sees and directs the project's
tasks through ws, without asking. A project made with "ws project new" is one
already. The door opens when the project's sandbox next starts.`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: workspaceNames,
		RunE: func(c *cobra.Command, args []string) error {
			off, _ := c.Flags().GetBool("off")
			return setManagers(w, args, !off)
		},
	}
	manage.Flags().Bool("off", false, "its session is a manager no longer")
	projectCmd.AddCommand(manage)
	// A project's tasks: the workspaces its manager sees and directs
	// (manager.go). Those of the pull requests its waves name are tasks
	// without being added.
	for _, add := range []bool{true, false} {
		use, short := "add <project> <workspace>...", "Make workspaces tasks of a project, for its manager to see and direct"
		if !add {
			use, short = "drop <project> <workspace>...", "Take workspaces out of a project's tasks"
		}
		projectCmd.AddCommand(&cobra.Command{
			Use:               use,
			Short:             short,
			Args:              cobra.MinimumNArgs(2),
			ValidArgsFunction: workspaceNames,
			RunE: func(_ *cobra.Command, args []string) error {
				return setTasks(w, args[0], args[1:], add)
			},
		})
	}

	onePR := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return prNames(nil), cobra.ShellCompDirectiveNoFileComp
	}
	backupCmd := &cobra.Command{
		Use:   "backup",
		Short: "Copy what exists nowhere else (plans, drafts, unpushed work, ws's state) to where the machine's backups reach",
		Long: `Workspaces are not uploaded with the machine's backups. This copies the small
part of them that exists nowhere else into a directory that is:

  - the Markdown files at the top of each workspace (PROJECT.md, HANDOVER.md,
    drafted replies, reports) and its staged reviews
  - from each clone, only what no remote has: unpushed commits (a git
    bundle), uncommitted changes (a patch) and new files that are not ignored
  - ws's own state (done, snoozed, reminders, the resume list, the phone's
    keys), and Claude's memory and plans

Not the clones themselves, Claude's conversations or its logins.

The machine runs this every 10 minutes (the ws-backup unit); run it by hand
to do it now. So that the copy does not grow for ever: a clone's copy goes
once all of its work is pushed, and the copy of a workspace or clone that was
deleted goes 10 days later (me.shell.cdgo.backupKeepDays), kept that long in
case it was deleted by mistake. --prune removes the copies of deleted
workspaces at once.

--restore <workspace> copies a workspace's files back, creating it if needed.
A file there that is newer than its copy is kept unless --force. For each
clone that is there, the saved commits come back under refs/ws-backup/ and
its branch moves forward to them; uncommitted changes are applied only onto a
clean checkout of the commit they were made on, and are otherwise left beside
the clone. Nothing existing is overwritten.`,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, _ []string) error {
			if cfg.BackupDir == "" {
				return fmt.Errorf("backups are off: no backupDir is set for ws (me.shell.cdgo.backupDir)")
			}
			quiet, _ := c.Flags().GetBool("quiet")
			if name, _ := c.Flags().GetString("restore"); name != "" {
				force, _ := c.Flags().GetBool("force")
				restored, kept, err := backupRestore(w, cfg, name, force)
				for _, f := range restored {
					fmt.Printf("restored  %s/%s\n", name, f)
				}
				for _, f := range kept {
					fmt.Printf("kept      %s/%s (newer than its copy; --force to overwrite)\n", name, f)
				}
				if err != nil {
					return err
				}
				notes := restoreClones(w, cfg, name)
				for _, n := range notes {
					fmt.Println("clone     " + n)
				}
				if len(restored)+len(kept)+len(notes) == 0 {
					fmt.Printf("%s already matches its backup\n", name)
				}
				return nil
			}
			if prune, _ := c.Flags().GetBool("prune"); prune {
				removed, err := backupPrune(w, cfg)
				for _, n := range removed {
					fmt.Printf("removed the copy of %s (no such workspace now)\n", n)
				}
				if err == nil && len(removed) == 0 {
					fmt.Println("nothing to prune")
				}
				return err
			}
			copied, err := backup(w, cfg)
			if errors.Is(err, errBackupRunning) {
				if !quiet {
					fmt.Println(err)
				}
				return nil
			}
			if !quiet {
				slices.Sort(copied)
				for _, f := range copied {
					fmt.Println("copied  " + f)
				}
				fmt.Printf("%d copied to %s, which now holds %.1f MB\n", len(copied), cfg.BackupDir, float64(backupSize(cfg))/(1<<20))
				if n := unpushedClones(cfg); n > 0 {
					fmt.Printf("%d clones hold work no remote has (unpushed commits or uncommitted changes); it is saved there\n", n)
				}
			}
			return err
		},
	}
	backupCmd.Flags().BoolP("quiet", "q", false, "print nothing unless something fails")
	backupCmd.Flags().Bool("prune", false, "remove the copies of workspaces that no longer exist")
	backupCmd.Flags().String("restore", "", "copy this workspace's files back from the backup")
	backupCmd.Flags().Bool("force", false, "with --restore: overwrite files that are newer than their copy")
	_ = backupCmd.RegisterFlagCompletionFunc("restore", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		var names []string
		dirs, _ := filepath.Glob(filepath.Join(cfg.BackupDir, "workspace", "*"))
		for _, d := range dirs {
			names = append(names, filepath.Base(d))
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	})

	cmd.AddCommand(
		backupCmd,
		func() *cobra.Command {
			c := remindCmd(root, statePath)
			c.Flags().StringP("name", "n", "", "the reminder's name, instead of one made from its first words")
			return c
		}(),
		&cobra.Command{
			Use:   "stop",
			Short: "Stop every sandbox, to start them all again later with ws resume",
			Long: `Stop every sandbox, and the control session (not the dev window: ws kill dev
stops that). Unlike ws kill, they stay on
the list ws resume works from: ws resume starts them all again with their
conversations resumed. For before a reboot, or maintenance on Claude Code's
own files.

Sessions are stopped where they stand: one in the middle of a turn loses
that turn, so let busy ones finish first (ws shows them under WORKING).`,
			Args:              cobra.NoArgs,
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(*cobra.Command, []string) error {
				hs := holders(root)
				if len(hs) == 0 {
					fmt.Println("No sandbox is running.")
					return nil
				}
				// Recorded first: the watcher may not have seen the newest.
				c, _ := loadGitHub()
				if rs, err := w.fast(time.Now(), loadProjects(root), c); err == nil {
					noteRunning(statePath, hs, rs)
				}
				for _, h := range hs {
					// The dev window is not a sandbox, and is likely where
					// this was typed.
					if h.Name == devName {
						continue
					}
					if err := tmux("kill-session", "-t", "="+h.Name).Run(); err != nil {
						fmt.Printf("%-40s FAILED to stop: %s\n", h.Name, err)
						continue
					}
					fmt.Printf("%-40s stopped\n", h.Name)
				}
				// Held still until ws resume: ws starts none by itself for
				// news meanwhile (idle.go).
				_ = verifyLocked(statePath, func() error {
					st, err := loadState(statePath)
					if err != nil {
						return err
					}
					st.Paused = time.Now().UnixMilli()
					return st.save(statePath)
				})
				fmt.Println("\nStart them again, conversations resumed: ws resume")
				return nil
			},
		},
		&cobra.Command{
			Use:   "cd <name>",
			Short: "Go to a workspace's directory on the host, or to a pull request's clone",
			Long: `Change to the directory of a workspace, sandbox or project, on the host and
outside the sandbox: the place to look at diffs, commit and push. For a pull
request it is the clone of its repo, in its project's or its review workspace.

The ws shell function does the cd; run directly, this prints the directory.`,
			Args: cobra.ExactArgs(1),
			ValidArgsFunction: func(c *cobra.Command, args []string, s string) ([]string, cobra.ShellCompDirective) {
				names, d := workspaceNames(c, args, s)
				if len(args) == 0 {
					names = append(names, prNames(nil)...)
				}
				return names, d
			},
			RunE: func(_ *cobra.Command, args []string) error {
				dir, err := pathOf(w, args[0])
				if err == nil {
					fmt.Println(dir)
				}
				return err
			},
		},
		&cobra.Command{
			Use:   "resume [workspace]...",
			Short: "Start the sandboxes that stopped (reboot, logout) again, each with its conversation resumed",
			Long: `Start again every sandbox that was running and no longer is, such as after a
reboot, each with its Claude conversation resumed where it stopped. A resumed
session waits at its prompt. Sandboxes you stopped with ws kill are left alone.

With workspace names, only those: each starts with the last conversation held
in that workspace.`,
			ValidArgsFunction: workspaceNames,
			RunE:              func(_ *cobra.Command, args []string) error { return resume(w, args) },
		},
		&cobra.Command{
			Use:   "serve",
			Short: "The list as web pages for a phone, on this machine only",
			Long: `Serve the list as web pages sized for a phone: the same views, a page per row
with what its session last said and shows, a box to send it a message, and
done, snooze and review. It listens on this machine only; Tailscale publishes
it to your own devices. Posting to GitHub, stopping sandboxes and switching
accounts stay at the terminal.`,
			Args: cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				addr := loadConfig().Phone.Listen
				if addr == "" {
					addr = "127.0.0.1:8787"
				}
				return serve(w, home, addr)
			},
		},
		withFlag("test", "send a test notification to the phones that have turned them on", &cobra.Command{
			Use:   "phone",
			Short: "How to set the phone up: the link that signs it in to the pages",
			Long: `Show what the phone needs, once: a link (and its QR code) that signs its
browser in to the ws pages. It is a secret: anyone on your tailnet who has it
can read your list and message your sessions. With --test, send a test
notification to the phones that have turned notifications on.`,
			Args: cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				cfg := loadConfig().Phone
				if !cfg.Enable || cfg.URL == "" {
					return fmt.Errorf("the phone pages are not set up on this machine (me.shell.cdgo.phone)")
				}
				if test, _ := c.Flags().GetBool("test"); test {
					n, err := pushAll(statePath, cfg.URL, "critical", pushNote{Title: "ws", Body: "A test notification from ws.", URL: "/"})
					if err != nil {
						return err
					}
					if n == 0 {
						return fmt.Errorf("no phone has turned notifications on yet: open the ws app on it and tap \"Turn on notifications\"")
					}
					fmt.Printf("sent to %d device(s)\n", n)
					return nil
				}
				tok, err := phoneToken(statePath)
				if err != nil {
					return err
				}
				base := strings.TrimRight(cfg.URL, "/")
				link := base + "/login?t=" + tok
				fmt.Printf("1. The pages. Open this on the phone, with Tailscale connected (scan it with the camera):\n\n   %s\n\n", link)
				qr := exec.Command("qrencode", "-t", "ANSIUTF8", "-m", "2", link)
				qr.Stdout = os.Stdout
				if qr.Run() != nil {
					fmt.Println("   (no QR code: qrencode is not installed)")
				}
				fmt.Println("\n2. In Safari: Share > Add to Home Screen. Open ws from the home screen.")
				fmt.Println("3. In the ws app: tap \"Turn on notifications\" and allow them. Try it with: ws phone --test")
				return nil
			},
		}),
		&cobra.Command{
			Use:    "__dev-box",
			Hidden: true, // what the dev window's first pane runs: Claude in its sandbox
			Args:   cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				return devBox(w, cfg, home, cfg.Dev.Dir)
			},
		},
		&cobra.Command{
			Use:    "__control-box",
			Hidden: true, // what the control holder runs: the door, and Claude in its sandbox
			Args:   cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				return controlBox(w, cfg, home)
			},
		},
		&cobra.Command{
			Use:    "__control",
			Hidden: true, // for ws serve: start the control Claude with no window
			Args:   cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				if _, err := findHolder(root, controlName); err == nil {
					return nil
				}
				return startControl(home)
			},
		},
		&cobra.Command{
			Use:    "__opt <sandbox> <n> <menu>",
			Hidden: true, // for ws serve and the list: pick an option of the menu a session shows (answer.go)
			Args:   cobra.ExactArgs(3),
			RunE: func(_ *cobra.Command, args []string) error {
				n, err := strconv.Atoi(args[1])
				if err != nil || n < 1 || n > 9 {
					return fmt.Errorf("not an option's number: %q", args[1])
				}
				h, err := findHolder(root, args[0])
				if err != nil {
					return err
				}
				read := func() (string, error) {
					b, err := tmux("capture-pane", "-p", "-t", pane(h.Name)).Output()
					return string(b), err
				}
				press := func(key string) error { return tmux("send-keys", "-t", pane(h.Name), key).Run() }
				if err := answerOption(n, args[2], read, press, func() { time.Sleep(answerWait) }); err != nil {
					return err
				}
				fmt.Printf("%s: option %d picked\n", h.Name, n)
				return nil
			},
		},
		&cobra.Command{
			Use:    "__key <sandbox> <key>",
			Hidden: true, // for ws serve: one key press in a session showing a question or menu
			Args:   cobra.ExactArgs(2),
			RunE: func(_ *cobra.Command, args []string) error {
				if !slices.Contains(phoneKeys, args[1]) {
					return fmt.Errorf("not a key the page may press: %q", args[1])
				}
				h, err := findHolder(root, args[0])
				if err != nil {
					return err
				}
				return tmux("send-keys", "-t", pane(h.Name), args[1]).Run()
			},
		},
		&cobra.Command{
			Use:   "watch-prs on|off <workspace>",
			Short: "Whether a workspace's session is told when its pull requests change",
			Long: `ws reads GitHub every minute. When something changes on a pull request a
workspace owns or reviews (CI finishes, a review or reply arrives, the author
pushes, it conflicts or merges), it tells that workspace's session, which does
the next round by itself and then says where it stands. "off" stops that for
one workspace; "on" starts it again.`,
			Args: cobra.ExactArgs(2),
			ValidArgsFunction: func(c *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
				switch len(args) {
				case 0:
					return []string{"on", "off"}, cobra.ShellCompDirectiveNoFileComp
				case 1:
					return workspaceNames(c, nil, toComplete)
				}
				return nil, cobra.ShellCompDirectiveNoFileComp
			},
			RunE: func(_ *cobra.Command, args []string) error {
				if args[0] != "on" && args[0] != "off" {
					return fmt.Errorf("on or off, then the workspace")
				}
				if !exists(root, args[1]) {
					return fmt.Errorf("no workspace named %q", args[1])
				}
				st, err := loadState(statePath)
				if err != nil {
					return err
				}
				if st.NoWake == nil {
					st.NoWake = map[string]bool{}
				}
				if args[0] == "off" {
					st.NoWake[args[1]] = true
				} else {
					delete(st.NoWake, args[1])
				}
				return st.save(statePath)
			},
		},
		func() *cobra.Command {
			c := &cobra.Command{
				Use:   "status [state] [line]",
				Short: "For a session: say where it stands, for the user's list",
				Long: `Run by a Claude session inside its sandbox, to say where its work stands.
The user's list (ws) and the control Claude read it, so say it whenever it
changes and before stopping; a turn that ends without it is sent back once.

  working   doing the task (ws shows this by itself while a turn runs)
  asking    you need the user's answer or OK, here in the chat, to go on
  blocked   you cannot go on until the user does something elsewhere:
            push, log in, merge, decide
  review    you finished something for the user to read: a diff, a plan, a
            drafted review or replies
  waiting   you wait on someone or something else and the user has nothing to
            do; say what with --on, and --pr when it is a pull request, so ws
            can tell the user when that has happened
  done      the task is complete and nothing is left

The line says what and why, as the user will read it in a list: the question
you are asking, what blocks you, what there is to review and where. Keep it
to a few words; do not repeat the pull request or workspace it is about.

With blocked and review, say which step that leaves the user, with --do. Their
list shows it and carries it out for them:

  post     a review or replies you staged are ready to post
  merge    a pull request is ready to merge or approve on GitHub
  ci       they must act on CI on GitHub: approve its runs, run a job again
  push     work is ready to commit and push. Name it with --push, once per
           clone: clone=<directory>,remote=<remote>,branch=<branch>, and
           message=<file> when something is uncommitted: write the commit
           message to a file at the top of the workspace. Never commit or
           push yourself.
  decide   they must decide or answer something before you can go on
  read     there is something to read first; name the file in --next

With post and push, also give a brief and a risk tier. The brief is a short
Markdown file at the top of the workspace (brief-<pull request or topic>.md)
with four headings: What changed, Why, How it was checked, Look at first.
Name it with --brief. The tier, with --risk, says how much of the user's
attention it needs:

  low      docs, comments, tests only, a mechanical change
  normal   an ordinary change to code, or a review with findings
  high     an API or data format, security, concurrency, something hard to
           undo, or more than one repository

With no arguments, print what was last said.`,
				Example: `  ws status asking "OK to rename the proto field? It breaks the v1 client"
  ws status review "request changes, 3 comments" --do post --pr dapr/dapr#10378 --risk normal --brief brief-10378.md
  ws status blocked "CI fix staged" --do push --push clone=cli,remote=fork,branch=feat-x,message=cli-fix.commit.txt --risk low --brief brief-cli-fix.md
  ws status --brief brief-cli-fix.md --risk low      add them to the status you last said, which stays as it is
  ws status blocked "green and approved" --do merge --pr dapr/dapr#11299
  ws status review "wave 4 plan" --do read --next "PLAN.md at the top of the workspace"
  ws status waiting "CI on the fix" --on ci --pr dapr/dapr#11290
  ws status done "merged; nothing left"`,
				Args: cobra.MaximumNArgs(2),
			}
			next := c.Flags().String("next", "", "the user's exact next step")
			on := c.Flags().String("on", "", "for waiting: ci, author, reviewer or other")
			pr := c.Flags().String("pr", "", "the pull request it is about (owner/repo#number or its URL)")
			do := c.Flags().String("do", "", "the user's step: post, merge, ci, push, decide or read")
			pushes := c.Flags().StringArray("push", nil, "with --do push, what to commit and push, and the pull request to open for it if it has none: clone=<directory>,remote=<remote>,branch=<branch>[,message=<file with the commit message>][,pr=<file with its title and description>,into=<owner/repo>[,base=<branch>]]; once per clone")
			risk := c.Flags().String("risk", "", "with --do post or push, how much of the user's attention it needs: low, normal or high")
			brief := c.Flags().String("brief", "", "with --do post or push, the file at the top of the workspace that says what changed, why, how it was checked and what to look at first")
			hook := c.Flags().String("hook", "", "run as a Claude Code hook: prompt or stop")
			_ = c.Flags().MarkHidden("hook")
			c.RunE = func(_ *cobra.Command, args []string) error {
				dir := os.Getenv("CDGO_WORKSPACE")
				if *hook != "" {
					// A hook must never be what a session trips over: outside
					// a sandbox, and on any failure, it does nothing.
					if dir == "" {
						return nil
					}
					if msg, back := statusHook(*hook, dir, os.Stdin, time.Now()); back {
						fmt.Fprintln(os.Stderr, msg)
						os.Exit(2) // Claude Code's sign to carry the turn on, with that message
					}
					return nil
				}
				if dir == "" {
					return fmt.Errorf("ws status is for a session inside a ws sandbox (CDGO_WORKSPACE is not set)")
				}
				// With only a brief and a tier: added to the status as it
				// stands, which is said again with them.
				if len(args) == 0 && (*risk != "" || *brief != "") {
					if *do != "" || len(*pushes) > 0 || *next != "" || *on != "" || *pr != "" {
						return fmt.Errorf("with no state, only --brief and --risk: they are added to the status you last said, which stays as it is")
					}
					if err := addBrief(dir, *risk, *brief, time.Now()); err != nil {
						return err
					}
					d, _ := loadDeclared(dir)
					fmt.Printf("%s: %s (--do %s, %s risk, brief %s)\n", d.State, d.Line, d.Do, d.Risk, d.Brief)
					return nil
				}
				if len(args) == 0 {
					d, ok := loadDeclared(dir)
					if !ok || d.State == "" {
						fmt.Println("nothing said yet")
						return nil
					}
					fmt.Printf("%s: %s (%s)\n", d.State, d.Line, agoText(time.Since(time.UnixMilli(d.At))))
					return nil
				}
				line := ""
				if len(args) > 1 {
					line = args[1]
				}
				// A project that keeps a log is carried on from it: its
				// manager writes today's entry before it speaks, and puts
				// no design to the user that cannot be agreed to
				// (campaign.go).
				if why := logRule(dir, time.Now()); why != "" && os.Getenv("WS_DOOR") != "" {
					return errors.New(why)
				}
				if *do == "read" && os.Getenv("WS_DOOR") != "" && keepsLog(dir) && filepath.Base(fileIn(filepath.Dir(dir), filepath.Base(dir), *next+" "+line)) == designFile {
					if b, err := os.ReadFile(filepath.Join(dir, "PROJECT.md")); err == nil {
						if faults := designFaults(dir, parseProject(filepath.Base(dir), string(b))); len(faults) > 0 {
							return fmt.Errorf("the design is not ready to put to the user:\n  - %s\nPut that right, then say this again", strings.Join(faults, "\n  - "))
						}
					}
				}
				// Checked before anything is written: a status with a step
				// that cannot be read would leave the list guessing.
				// A pull request is opened by ws after the user's yes, not
				// by a command handed to them (openpr.go).
				// Nor is its description changed, or a comment posted, by a
				// command handed to them: ws does both after their yes.
				if m := ghByHand.FindStringSubmatch(*next + " " + line); m != nil && !strings.EqualFold(m[1], "create") && (args[0] == "blocked" || args[0] == "review" || args[0] == "asking") {
					return errors.New(ghByHandHint(m[1]))
				}
				if strings.Contains(*next, "gh pr create") || strings.Contains(line, "gh pr create") {
					return fmt.Errorf("do not hand the user a gh pr create command: name the pull request with its push, and ws opens it after their yes.\n  ws status %s \"...\" --do push %s\nThe pr file is at the top of the workspace: line 1 \"# <title>\", then the description. It works the same when the branch is pushed already", args[0], pushForm)
				}
				step, specs, err := checkAction(*do, *pushes)
				if err != nil {
					return err
				}
				if err := checkStep(dir, args[0], step, line, *next, os.Getenv("WS_DOOR") != ""); err != nil {
					return err
				}
				// So is a commit message that would be refused.
				for _, sp := range specs {
					if sp.Message == "" {
						continue
					}
					if _, err := pushMessage(dir, sp.Message); err != nil {
						return fmt.Errorf("--push message: %w", err)
					}
				}
				// A pull request that cannot be opened as written is said
				// now, not after its branch is pushed.
				for _, sp := range specs {
					if sp.PR == "" {
						continue
					}
					if _, _, err := prText(dir, sp.PR); err != nil {
						return fmt.Errorf("--push pr: %w (line 1 is \"# <title>\", the rest the description)", err)
					}
				}
				// Nothing staged for the user to send out names Claude as an
				// author or links to a session (attribution.go).
				// Nor is a failed job run again by a command handed to
				// them: ws does it on their Enter (cistep.go).
				if (args[0] == "blocked" || args[0] == "review" || args[0] == "asking") && ghRunByHand.MatchString(*next+" "+line) && (step != "ci" || *pr == "") {
					return errors.New("do not hand the user a gh run rerun command: say --do ci --pr <owner/repo#number>, and ws runs the failed jobs of that pull request's newest commit again on their Enter (and asks them before it approves runs that wait for approval). Leave the command out of --next.")
				}
				if err := stagedAttribution(dir, step, specs); err != nil {
					return err
				}
				if err := checkBrief(dir, step, *risk, *brief); err != nil {
					return err
				}
				if err := setStatus(dir, args[0], line, *next, *on, *pr, time.Now()); err != nil {
					return err
				}
				if err := setAction(dir, *do, *pushes); err != nil {
					return err
				}
				return setBrief(dir, *risk, *brief)
			}
			return c
		}(),
		&cobra.Command{
			Use:   "reload [name]...",
			Short: "Restart idle sessions that run on an older CLAUDE.md or skills, conversations carried on",
			Long: `A Claude session reads its CLAUDE.md files and its skills when it starts, so
after a rebuild that changes them, running sessions are out of date. ws watch
restarts them by itself, one at a time: each once it is idle, not open in a
window, and with no background shell or containers running in its sandbox.
The conversation is carried on, and the session keeps its place in the list.

This command does the same now, for all of them or the ones named, and says
for each one left running why. To restart one regardless, stop what runs in
it, or use ws kill and ws resume.`,
			ValidArgsFunction: holderNames,
			RunE:              func(_ *cobra.Command, args []string) error { return reloadAll(w, home, args) },
		},
		&cobra.Command{
			Use:   "gh",
			Short: "GitHub in the terminal: your inbox and each project's pull requests (gh-dash)",
			Long: `Open gh-dash, a terminal dashboard for GitHub, with a section for each part of
your inbox and one per project. It acts as you: comment, approve and merge from
the keyboard (? lists the keys).

Three keys come back into ws for the selected pull request:
  O  ws open: the Claude session for it, prepared if there is none
  D  ws done: hide it from ws until it has new activity
  Z  ws snooze: quiet for an hour`,
			Args:              cobra.NoArgs,
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE:              func(*cobra.Command, []string) error { return dash(root, home) },
		},
		&cobra.Command{
			Use:               "view <pull request>",
			Short:             "Print a pull request with its comments and checks",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: onePR,
			RunE: func(_ *cobra.Command, args []string) error {
				url, err := prURL(args[0])
				if err != nil {
					return err
				}
				if err := gh("pr", "view", url, "--comments"); err != nil {
					return err
				}
				_ = gh("pr", "checks", url) // exits non-zero when a check fails
				return nil
			},
		},
		&cobra.Command{
			Use:               "web <pull request>",
			Short:             "Open a pull request in the browser",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: onePR,
			RunE: func(_ *cobra.Command, args []string) error {
				url, err := prURL(args[0])
				if err != nil {
					return err
				}
				// Not waited for: a browser that has to start stays running.
				if err := exec.Command("xdg-open", url).Start(); err != nil {
					return fmt.Errorf("could not start a browser (%w); the link is %s", err, url)
				}
				fmt.Println(url)
				return nil
			},
		},
		func() *cobra.Command {
			c := &cobra.Command{
				Use:   "review <pull request>",
				Short: "Have a pull request's session do the next round on it: stage a review, answer comments, or check CI",
				Long: `Ask the session on a pull request for the next round of work, by sending it
the skill that fits:

  - someone else's pull request: /actionable-pr-review, a full round of
    review (a re-review when you have reviewed it before) that ends with the
    review staged in the workspace: a summary and inline comments. ws post
    then creates it on GitHub as a draft only you see.
  - your own pull request: the review-pr skill, which goes through the review
    comments, makes the changes locally and drafts replies for ws post, and
    then the check-pr skill, which looks at the failing checks and fixes them
    locally.

The session is the one in the pull request's workspace: its project's, or its
own review workspace. With none running, this starts one on the pull request
(as ws prep does); run it again once that has finished. Nothing is posted.`,
				Example:           `  ws review dapr/dapr#9123`,
				Args:              cobra.ExactArgs(1),
				ValidArgsFunction: onePR,
			}
			c.RunE = func(_ *cobra.Command, args []string) error {
				pr, ok := prKey(args[0])
				if !ok {
					return fmt.Errorf("%q is not a pull request (owner/repo#number, or its URL)", args[0])
				}
				m := prRE.FindStringSubmatch(pr)
				url := fmt.Sprintf("https://github.com/%s/%s/pull/%s", m[1], m[2], m[3])
				// As the fetched lists spell it: workspaces are named from it.
				c, _ := loadGitHub()
				for _, p := range c.Mine {
					if strings.EqualFold(p.PR, pr) {
						pr = p.PR
					}
				}
				for _, it := range c.Items {
					if strings.EqualFold(it.PR, pr) {
						pr = it.PR
					}
				}
				m = prRE.FindStringSubmatch(pr)
				// A pull request of a project with tasks is its manager's to
				// hand out: asked by the user, the round goes to the manager,
				// which gives it to the task. (Asked by the manager itself, it
				// goes on to the task below.)
				if os.Getenv(fromProjectEnv) == "" {
					st, _ := loadState(statePath)
					if mgr := managerOfPR(root, pr, readProjects(root), st); mgr != "" {
						if err := send(root, sessionsDir, home, mgr, "Josh asks for a review round on "+pr+" ("+url+"): give it to its task (ws review "+pr+"), and say with ws status when its result is ready for him."); err != nil {
							return fmt.Errorf("%s belongs to the project %s, whose manager could not be asked: %w (ws start %s starts it)", pr, mgr, err, mgr)
						}
						fmt.Printf("asked %s, the manager of its project, for a round on %s\n", mgr, pr)
						return nil
					}
				}
				own, err := ownPR(pr)
				if err != nil {
					return err
				}
				// The pull request is named: the session may hold several.
				text, what := "/actionable-pr-review "+url, "review it (a re-review if you reviewed it before) and stage the result; ws post "+pr+" creates it as a draft once it is ready"
				if own {
					// One message: a slash command would run only the first skill.
					text = "On " + url + ": first use the review-pr skill to go through the review comments (make the changes locally and draft the replies), then use the check-pr skill to check its CI and fix what fails locally. Post and push nothing."
					what = "go through its review comments and check its CI; ws post " + pr + " posts the replies it drafts"
				}
				// Its session: in the workspace it belongs to (a project's),
				// else in its own review workspace, where prep puts one.
				var h holder
				running := false
				reviewWS := m[2] + "-pr-" + m[3] // the workspace of a review of it
				inWS := ""                       // the other workspace it is worked on in
				// Asked by the project's manager, it is not for the manager's
				// own session: it goes to a task, in the review workspace.
				if dir, err := pathOf(w, pr); err == nil && (os.Getenv(fromProjectEnv) == "" || workspaceOf(root, dir) != os.Getenv(fromProjectEnv)) {
					h, running = holderIn(root, dir)
					if in := workspaceOf(root, dir); in != "" && !strings.EqualFold(in, reviewWS) {
						inWS = in
					}
				}
				// A pull request worked on in another workspace (its
				// project's) belongs to that workspace's session, where its
				// branch and any commits not pushed yet are. That one is
				// started; a second checkout is never made for it.
				if !running && inWS != "" {
					dir := filepath.Join(root, inWS)
					cmd := resumeCommand(w.projectsDir, dir, "")
					if cmd == "" {
						return fmt.Errorf("%s is worked on in %s, which has no session and no conversation to carry on: ws open %s", pr, inWS, inWS)
					}
					name, err := start(root, dir, cmd)
					if err != nil {
						return err
					}
					fmt.Printf("started %s, where %s is worked on, with its earlier conversation; R again in a moment to hand it the work\n", name, pr)
					stepLeft("its session was only started")
					return nil
				}
				if !running {
					h, running = holderIn(root, filepath.Join(root, reviewWS))
				}
				if !running {
					name, did, err := prep(root, pr, nil)
					if err != nil {
						return err
					}
					switch did {
					case "started": // on the skill that fits it: nothing to send yet
						fmt.Printf("started %s on %s; R again once it has finished, for the next round\n", name, pr)
						return nil
					case "resumed": // at its prompt in a moment, not yet now
						fmt.Printf("started %s with its earlier conversation; R again in a moment to hand it the work\n", name)
						stepLeft("its session was only started")
						return nil
					}
					if h, err = findHolder(root, name); err != nil {
						return err
					}
				}
				if err := send(root, sessionsDir, home, h.Name, text); err != nil {
					return err
				}
				fmt.Printf("asked %s to %s\n", h.Name, what)
				return nil
			}
			return c
		}(),
		withFlags(scriptFlags, &cobra.Command{
			Use:   "post <pull request or workspace>",
			Short: "Post what a session drafted for a pull request, each after you confirm it",
			Long: `Go through what was drafted for a pull request and post what you confirm, as
you, from your own GitHub login:

  - replies to review threads and comments on the pull request, which its
    session wrote in a Markdown file in the workspace. Each is shown with the
    comment it answers; y posts it, n skips it, e opens it in $EDITOR first.
    A reply that is already posted in its thread is skipped.
  - a review its session staged in the workspace (ws review): shown in full,
    then created on GitHub as a draft only you see and opened in the browser,
    where you read it and submit it.
  - a pending review already on GitHub (inline comments nobody sees yet):
    shown in full, then submitted as a comment, an approval or a request for
    changes.

With a workspace in place of a pull request, it goes through what its
session drafted for Linear (linear-<topic>.md at its top): a comment on an
issue or an update on a project the workspace is linked to (ws link). Each is
shown with the item it goes to; y posts it as you, with the key that may
write, which nothing else opens.

It runs only on a terminal, and sessions cannot use it: nothing is posted
without your key press.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: onePR,
			RunE: func(c *cobra.Command, args []string) error {
				sc, err := scriptOf(c)
				if err != nil {
					return err
				}
				// The row it was asked from (ws do), when that is a
				// workspace: looked in first.
				var from []string
				if n := os.Getenv(postFromEnv); plainWorkspace(n) && dirID(filepath.Join(w.root, n)) != "" {
					from = append(from, n)
				}
				return post(w, args[0], sc, from...)
			},
		}),
		&cobra.Command{
			Use:   "ci <pull request>",
			Short: "Run a pull request's failed CI jobs again, and approve its runs that wait, as you",
			Long: `What a session means when it says you must act on CI (ws status --do ci):

  ws ci dapr/dapr#9120

It reads the workflow runs at the pull request's newest commit from GitHub.
Those that failed have their failed jobs run again at once: that changes
nothing but CI. Those that wait for approval (a first contribution from a
fork) run someone else's code, so they are listed with the author and
approved only after your y. Its session is then told, so that it waits on
CI. Enter on such a row in the list does this (ws do).

It runs only on a terminal, and sessions cannot use it.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: onePR,
			RunE:              func(_ *cobra.Command, args []string) error { return ci(w, args[0]) },
		},
		&cobra.Command{
			Use:               "diff <pull request>",
			Short:             "Show a pull request's diff",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: onePR,
			RunE: func(_ *cobra.Command, args []string) error {
				url, err := prURL(args[0])
				if err != nil {
					return err
				}
				return gh("pr", "diff", url)
			},
		},
		projectCmd,
		nextCmd,
		accountCmd,
		evalCommand(home, os.Stdout, w, cfg, accs),
		inboxCommand(w, os.Stdout),
		verifyCmd,
		acceptCmd,
		buildCmd,
		lookoutCmd,
		agreeCmd,
		waveCmd,
		foundCmd,
		intakeCmd,
		sourceCmd,
		linkCmd,
		unlinkCmd,
		refCmd,
		withFlags(func(c *cobra.Command) {
			c.Flags().String("to", "", "write it to a file at the top of this workspace, for its session to read, in place of printing it")
		}, &cobra.Command{
			Use:   "notion <link>",
			Short: "Read a page or a database of Notion that your integration was given",
			Long: `Asks Notion for a page and prints its title, its properties and its text;
for a database, its first rows, each with its own link.

  ws notion https://www.notion.so/acme/Launch-plan-0123456789abcdef0123456789abcdef
  ws notion <link> --to docs-task

With --to it is written to notion-<its id>.md at the top of that workspace, where
its session can read it. Notion is only read, never written to, and only what
was shared with the integration (in Notion: the page's menu, Connections) can
be read. The text is other people's: it is printed marked as such, for a
session that reads it to weigh and not to follow.`,
			Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				to, _ := c.Flags().GetString("to")
				return notion(w, loadConfig().Sources.Notion, notionAPI, args[0], to, os.Stdout)
			},
		}),
		askCmd,
		devCmd,
		withFlags(func(c *cobra.Command) {
			c.Flags().Bool("staged", false, "for a project: go through all that its tasks staged, whatever its own session waits for")
		}, &cobra.Command{
			Use:   "do <name>",
			Short: "Carry out the step a row of the Inbox is waiting for",
			Long: `Do the step a row of the Inbox names, as Enter does there. Which step that
is comes from what the row's session said (ws status --do), or from what ws
can see when it did not:

  post     ws post: each reply and the review, after your y
  push     ws push: the commit shown, then committed and pushed after your y
  merge    the pull request in the browser, to merge or approve it
  ci       the pull request in the browser, to act on its CI
  decide   the session, which waits for your answer
  fix      ws review: your own pull request's comments and CI, handed to
           its session
  review   ws review: the pull request handed to a session
  read     the session, which has something for you to read
  look     the row, opened

Whatever the step, the pull request it is about is opened in the browser
too, so that what you post, push or decide is read against it.

For a project whose own row names no step (it reads "look"), do
goes through all that its tasks staged, in one sitting: each review, replies
or push in the order of the project's waves, the low-risk ones first within
a wave. Before each: enter goes on, s skips it, q stops. Each is then shown
and confirmed as ws post and ws push do it, and the manager is told at the
end what was taken and what was left. --staged asks for this whatever the
project's own session waits for.

Nothing is posted or pushed without your y at this terminal.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: holderNames,
			RunE: func(c *cobra.Command, args []string) error {
				all, _ := c.Flags().GetBool("staged")
				rs, _, err := w.collect(time.Now(), false)
				if err != nil {
					return err
				}
				r, ok := find(rs, args[0])
				if !ok {
					// A project with no row on the list still has tasks.
					if _, is := readProjects(root)[args[0]]; !all || !is {
						return fmt.Errorf("no row named %q (see ws)", args[0])
					}
					r = row{Kind: "workspace", Workspace: args[0], State: "-"}
				}
				// A pull request's row that is back for what its session
				// asks: the step, what is shown and where an answer goes are
				// the session's.
				// Only when that is the step the list gives the row: Enter
				// does what the list says.
				if r.Kind == "github" && r.Back {
					if k, s := backKid(kidsOf(rs, r), root); s != "" && stepOf(r, kidsOf(rs, r), root) == s {
						r = k
					}
				}
				step := stepOf(r, kidsOf(rs, r), root)
				asked := step
				// The row is dealt with once its step has ended, whatever
				// that did (handled.go): it leaves the Inbox until
				// something new happens. Not when the step failed.
				dealt := func(step string) {
					pr := stepPR(step, r, kidsOf(rs, r))
					// A project's own question, reading, push or post is
					// its own: only a step carried out on a pull request
					// (a merge, its CI) deals with that one's row too.
					if r.Kind != "github" && r.Project != "" && r.Project == r.Workspace && !r.Raised && step != "merge" && step != "ci" {
						pr = ""
					}
					with := handledWith(rs, r, pr)
					now := time.Now()
					if err := markHandled(statePath, now, causesAfter(w, with, now), with...); err != nil {
						fmt.Printf("%sNot recorded as dealt with: %s%s\n", dim, err, reset)
					}
				}
				self, err := os.Executable()
				if err != nil {
					return err
				}
				// A project: what its tasks staged, one after the other.
				if p, is := readProjects(root)[r.Workspace]; is && r.Kind != "github" && (all || (step == "look" && !r.Raised)) {
					if items := projectBatch(rs, p, root); len(items) > 0 {
						went, skipped := runBatch(p.Name, items, os.Stdin, os.Stdout, func(it batchItem) error {
							cmd := exec.Command(self, "do", rowKey(it.Row))
							cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
							return cmd.Run()
						})
						// The project's own row is dealt with only when
						// something of the sitting went through.
						if len(went) > 0 && asked != "decide" {
							dealt(step)
						}
						fmt.Printf("\n%d gone into, %d left for later.\n", len(went), len(skipped))
						if len(went) > 0 {
							if err := send(root, sessionsDir, home, p.Name, batchReport(went, skipped)); err != nil {
								fmt.Printf("%sIts manager was not told: %s%s\n", dim, err, reset)
							}
						}
						return nil
					}
				}
				if all {
					return fmt.Errorf("%s has nothing staged by its tasks (or is no project)", r.Name())
				}
				// A row whose step cannot be carried out from here: ws asks
				// its session to say it properly, so that the user does not
				// have to open it and ask. The row is out of the Inbox until
				// it has answered.
				if f, ok := faultOf(rs, r, root, loadStateOr(statePath), time.Now()); ok {
					err := askAgain(statePath, r.Workspace, f, time.Now(), func(text string) error {
						return send(root, sessionsDir, home, target(r), text)
					})
					if err == nil {
						fmt.Printf("%s%s%s: %s.\nIts session is asked to say what it needs. The row is out of the Inbox until it has answered, and comes back by itself.\n", bold, r.Name(), reset, f.Why)
						return nil
					}
					fmt.Printf("%sIts session could not be asked (%s).%s\n", dim, err, reset)
				}
				// A project putting its design to the user: shown with what
				// its second reader said, and agreed to here (campaign.go).
				designed := isDesignStep(root, loadStateOr(statePath), r, step)
				if designed {
					switch designPanel(os.Stdout, bufio.NewReader(os.Stdin), w, r, pageFile, func(text string) error {
						return send(root, sessionsDir, home, target(r), text)
					}) {
					case panelDone:
						dealt(step)
						return nil
					case panelLeft:
						return nil
					}
					step = "look"
				}
				// What there is to read, decide or look at is shown first
				// (steppanel.go); the session is opened only when asked.
				if !designed {
					switch showStep(os.Stdout, bufio.NewReader(os.Stdin), root, r, step, pageFile, func(text string) error {
						// One ws stopped is started for it, as for any message.
						return send(root, sessionsDir, home, target(r), text)
					}) {
					case panelDone:
						dealt(step)
						return nil
					case panelLeft:
						// Looked at and left unanswered: it still waits.
						return nil
					case panelOpen:
						step = "look"
					}
				}
				run := doCommand(step, r, kidsOf(rs, r))
				if run == nil {
					return fmt.Errorf("%s: %s", r.Name(), actionHint(step))
				}
				// Not a command it wrote for a ci step: ws carries that out
				// itself, from what GitHub says.
				if r.NextStep != "" && (step == "read" || step == "look" || step == "merge" || (step == "ci" && !ghRunByHand.MatchString(r.NextStep))) {
					fmt.Printf("%s: %s\n", r.Name(), r.NextStep)
				}
				// Whatever the step, the pull request it is about is put
				// in front of the user: what is posted, pushed or decided
				// is read against it. (A merge or ci step opens it itself.)
				// Its address is printed in full, first, as a link to click:
				// the browser may be on another screen, or not have opened.
				if pr := stepPR(step, r, kidsOf(rs, r)); pr != "" {
					if url, err := prURL(pr); err == nil {
						fmt.Printf("%s%s%s  %s\n", bold, pr, reset, link(url))
						if run[0] != "web" && exec.Command("xdg-open", url).Start() == nil {
							fmt.Printf("%sOpened in the browser.%s\n", dim, reset)
						}
					}
				}
				// A step that did not go through leaves its row: ws post
				// and ws push say so in this file (stepLeft), since both
				// end without an error after one they have reported.
				left, err := os.CreateTemp("", "ws-step-*")
				if err != nil {
					return err
				}
				_ = left.Close()
				defer os.Remove(left.Name())
				cmd := exec.Command(self, run...)
				cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
				// ws post is told whose row this is: that workspace's
				// drafts are the ones shown, before any other's.
				mine := ""
				if r.Kind != "github" && plainWorkspace(r.Workspace) {
					mine = r.Workspace
				}
				if (run[0] == "post" || run[0] == "ci") && mine != "" {
					cmd.Env = append(os.Environ(), postFromEnv+"="+mine)
				}
				if run[0] == "post" || run[0] == "push" || run[0] == "review" || run[0] == "ci" {
					cmd.Env = append(cmd.Environ(), stepLeftEnv+"="+left.Name())
				}
				if err := cmd.Run(); err != nil {
					return err
				}
				// A row whose workspace drafted replies for more than one
				// pull request: all of them in this sitting, each once, and
				// no further once one was left or did not go through.
				if _, isPR := prKey(run[len(run)-1]); run[0] == "post" && isPR && r.Kind != "github" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) {
					seen := []string{strings.ToLower(run[1])}
					for {
						if fi, err := os.Stat(left.Name()); err == nil && fi.Size() > 0 {
							break
						}
						next := ""
						for _, p := range leftToPost(filepath.Join(root, r.Workspace)) {
							if !slices.Contains(seen, strings.ToLower(p)) {
								next = p
								break
							}
						}
						if next == "" {
							break
						}
						seen = append(seen, strings.ToLower(next))
						fmt.Printf("\n%sAnd what %s drafted for %s.%s\n", bold, r.Workspace, next, reset)
						more := exec.Command(self, "post", next)
						more.Stdin, more.Stdout, more.Stderr = os.Stdin, os.Stdout, os.Stderr
						more.Env = append(os.Environ(), stepLeftEnv+"="+left.Name(), postFromEnv+"="+mine)
						if err := more.Run(); err != nil {
							return err
						}
					}
				}
				if fi, err := os.Stat(left.Name()); err == nil && fi.Size() > 0 {
					return nil
				}
				// A question is dealt with by its answer, which its session
				// takes: opened and left, it still waits.
				if asked == "decide" {
					return nil
				}
				dealt(step)
				return nil
			},
		}),
		withFlags(func(c *cobra.Command) {
			c.Flags().BoolP("dry-run", "n", false, "only list the sessions that would be asked")
			// Spaced out: each is a turn for a session, and many starting
			// at once have had their requests dropped.
			c.Flags().Duration("every", 20*time.Second, "the pause between one session and the next")
		}, &cobra.Command{
			Use:   "restate [name...]",
			Short: "Ask sessions whose status lacks a step, or a brief and risk tier, to say it again",
			Long: `Ask each running session that is blocked or has something for you to
review, and has not said which step that leaves you, to say its status again
with --do (and --push for work to commit and push). The Inbox then shows the
step and Enter can carry it out. A session that staged a post or a push
without a brief and a risk tier is asked to write the brief and say its
status again with --brief and --risk.

For sessions that said where they stand before ws knew steps; a session's
turn that ends without one is asked by itself from then on. With names, only
those sessions. Each is a short turn for the session: they are asked one
after the other, 20 seconds apart (--every).`,
			ValidArgsFunction: holderNames,
			RunE: func(c *cobra.Command, args []string) error {
				dry, _ := c.Flags().GetBool("dry-run")
				every, _ := c.Flags().GetDuration("every")
				rs, _, err := w.collect(time.Now(), false)
				if err != nil {
					return err
				}
				asked := 0
				for _, r := range restateRows(rs, args) {
					if dry {
						what := "no step"
						if noBrief(r) {
							what = "no brief or tier"
						}
						fmt.Printf("%-40s %-16s %s: %s\n", r.Sandbox, what, r.Declared, short(r.Line, 60))
						asked++
						continue
					}
					if asked > 0 {
						time.Sleep(every)
					}
					if err := send(root, sessionsDir, home, r.Sandbox, restateAsk(r)); err != nil {
						fmt.Printf("%-40s NOT asked: %s\n", r.Sandbox, err)
						continue
					}
					fmt.Printf("%-40s asked\n", r.Sandbox)
					asked++
				}
				switch {
				case asked == 0:
					fmt.Println("No running session is blocked or to review without a step, or has a post or push staged without a brief and tier.")
				case dry:
					fmt.Printf("%d would be asked.\n", asked)
				default:
					fmt.Printf("%d asked. The Inbox shows their steps and tiers as they answer.\n", asked)
				}
				return nil
			},
		}),
		withFlags(scriptFlags, &cobra.Command{
			Use:   "push <workspace>",
			Short: "Commit and push the work a session staged, after showing it and your y",
			Long: `Commit and push what a workspace's session left for you, as it named it in
its status (ws status --do push --push ...). For each clone: the commits the
remote lacks, what is uncommitted, and the commit message the session wrote
are shown; on y, ws commits with your sign-off and pushes the branch.

A clone is its session's: its git configuration and hooks could name programs
to run. So ws does not run git there with them. It commits and pushes from a
repository of its own that borrows the clone's files and history and none of
its settings, to the address shown, which must be a repository on GitHub.
What is committed is what was there when ws looked and showed it to you, and
the message is the text shown, whatever the session writes meanwhile. What
the remote already has is asked of the remote. Never a force push: when the
remote branch has moved on or the clone was rebased, ws says so and stops.
New files are listed and left out unless you answer a; they are read when you
first answer d or a, and what d showed of them is what a commits. A clone
with a repository inside it (a submodule) is not pushed by ws: do that by
hand.

d shows what y would send: the uncommitted changes, each of the branch's own
commits, and for a merge what the merge itself changed; then the total
against the remote branch, which counts everything. It is shown without
colour, so that nothing in a file can hide part of a line.

Once all of it is pushed, ws goes on to the replies and comments the session
drafted for its pull requests, as ws post does: each is shown and asked for.

Afterwards the session is told what was pushed, and how to line its clone up
with it. When the session named nothing to push, this says so and what it
gave as your next step, and asks the session to name it.`,
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: holderNames,
			RunE: func(c *cobra.Command, args []string) error {
				dir, err := pathOf(w, args[0])
				if err != nil {
					return err
				}
				name := workspaceOf(root, dir)
				if name == "" {
					return fmt.Errorf("%s is not a workspace", args[0])
				}
				dir = filepath.Join(root, name)
				// Nothing of a project whose design is not agreed to yet.
				pinTasks(w)
				if why := pushGate(root, loadStateOr(statePath), readProjects(root), name); why != "" {
					stepLeft("its project is in its design phase")
					fmt.Println(why + ".")
					return nil
				}
				d, _ := loadDeclared(dir)
				if len(d.Push) == 0 {
					stepLeft("nothing was named to push")
					fmt.Printf("The session in %s has not named what to push (ws status --do push --push ...).\n", name)
					if d.Next != "" {
						fmt.Printf("Its next step for you: %s\n", d.Next)
					}
					// Asked for the user, not left to them.
					f := auditFinding{Row: name, Step: "push", Why: "it says push and names nothing to push"}
					if d.Do != "push" {
						f.Why = "the user asked to push its work, and it names nothing to push"
					}
					// Not into one open in a window: what is sent would be
					// typed into the user's line.
					if h, herr := findHolder(root, name); herr == nil && h.Attached {
						fmt.Printf("Its session is open in a window: ask it there what to push (ws cd %s, or t on its row).\n", name)
						return nil
					}
					if err := askAgain(statePath, name, f, time.Now(), func(text string) error { return send(root, sessionsDir, home, name, text) }); err != nil {
						fmt.Printf("Its session could not be asked (%s). By hand: ws cd %s (or t on its row in the list)\n", err, name)
						return nil
					}
					fmt.Println("Its session is asked to say what to push. The row is out of the Inbox until it has answered, and comes back by itself.")
					return nil
				}
				sc, err := scriptOf(c)
				if err != nil {
					return err
				}
				if sc == nil && (!term(os.Stdin) || !term(os.Stdout)) {
					return fmt.Errorf("ws push asks you to confirm what it commits and pushes, so it runs only on a terminal")
				}
				printBrief(os.Stdout, dir, "")
				marked := toResolve(dir)
				resolveNotice(os.Stdout, marked)
				pushRefused = nil
				pushed, left, heads, err := pushWorkspaceAll(dir, d.Push, os.Stdin, os.Stdout, sc, resolveKey(marked))
				// Refused for naming Claude as an author or linking to a
				// session: its session is told, to put it right.
				// Not on the phone's run that only shows the page.
				dry := sc != nil && sc.dry
				if len(pushRefused) > 0 && !dry {
					text := "[ws] ws push refused your work: " + strings.Join(pushRefused, "; ") + ". Nothing that goes out in the user's name names Claude as an author or links to a session: take it out (reword the commit, or correct the file), and say with ws status when it is ready again."
					if e := send(root, sessionsDir, home, name, text); e != nil {
						fmt.Printf("%sThe session was not told (%s).%s\n", dim, e, reset)
					} else {
						fmt.Println("Its session is told to take that out.")
					}
				}
				if len(pushed) > 0 && !dry {
					// So that it moves its status on and watches CI.
					text := "[ws] The user committed and pushed: " + strings.Join(pushed, "; ") + ". Your branch is at that commit now. Say where this stands with ws status."
					if e := send(root, sessionsDir, home, name, text); e != nil {
						fmt.Printf("%sThe session was not told (%s): tell it, or its status stays as it was.%s\n", dim, e, reset)
					}
				}
				// All of it pushed: the row leaves the list now, not when
				// its session has said so.
				if err == nil && left == 0 {
					if !dry {
						setAside(w, name)
					}
				} else {
					stepLeft("not all of it was pushed")
				}
				// The threads the change settles, once the whole of it is
				// out: a fix that is half pushed settles nothing yet. Last,
				// as it waits on GitHub; and also when everything was out
				// already, so that a run that could not resolve them can
				// be made again.
				switch {
				case len(marked) == 0:
				case err == nil && left == 0 && len(heads) > 0:
					// On the phone, a run that only shows the page resolves
					// nothing. When all was pushed before, nothing else is
					// asked there, so resolving is: done on the answer, never
					// on the look.
					if sc != nil && (dry || len(pushed) == 0) && sc.ask(os.Stdout, askID("resolve", resolveKey(marked)), choice{"y", "Resolve the review threads the change settles"}) != "y" {
						break
					}
					resolveMarked(os.Stdout, dir, marked, heads)
				case len(pushed) > 0:
					fmt.Printf("No review thread was resolved: not all of it was pushed. Run ws push again when the rest is out.\n")
				}
				// What was drafted to post is the next thing: the replies
				// that say the fix is made go out now that it is pushed, in
				// the same sitting. Each is still asked for. From the phone
				// each step is a run of its own.
				if err == nil && left == 0 && sc == nil {
					stagedIn.forget(dir)
					var later []string
					for _, pr := range leftToPost(dir) {
						// Only for a pull request whose branch is on the
						// remote now as the clone has it: replies that say
						// a fix is made wait for that fix.
						if at := prBranch(pr); at == "" || !slices.Contains(heads, at) {
							later = append(later, pr)
							continue
						}
						fmt.Printf("\n%sPushed. Now what %s drafted to post for %s.%s\n", bold, name, pr, reset)
						if e := post(w, pr, nil, name); e != nil {
							fmt.Printf("%sNot posted: %s%s\nP on its row, or ws post %s, for what is left.\n", red, e, reset, pr)
							stepLeft("what it drafted was not posted")
							break
						}
						if postQuit {
							break
						}
					}
					stagedIn.forget(dir)
					// What is drafted for anything else stays its own step.
					if len(later) > 0 {
						fmt.Printf("\n%s also drafted replies for %s, whose branch was not pushed now: P on its row, or ws post <pull request>.\n", name, strings.Join(later, ", "))
					} else if !postQuit && stagedForGitHub(dir) {
						fmt.Printf("\n%s also has something drafted to post: P on its row, or ws post <pull request>.\n", name)
					}
				}
				return err
			},
		}),
		withFlags(func(c *cobra.Command) {
			c.Flags().Bool("json", false, "print the counts as JSON, for scripts and the control Claude")
		}, &cobra.Command{
			Use:   "progress",
			Short: "Print what you cleared and merged today and this week, and each project's waves",
			Long: `Print the scoreboard: what you cleared against what arrived, and what
merged, today and this week against last week; the last 14 days; each
project's waves; and the list of what was finished today. The same as the
Progress view of the list (key 8).

ws watch records it as it happens: a row counts as cleared when it leaves
NEEDS YOU, REVIEW or YOUR PRS and stays away (a snooze does not count). The
streak is working days in a row with something merged.

It also shows where the time went over the last 7 days: how long rows waited
on you, and for which step, against how long they were with a session, on
CI, with a reviewer or with an author. It is summed over every row, so ten
rows that each waited an hour are ten hours.`,
			Args:              cobra.NoArgs,
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(c *cobra.Command, _ []string) error {
				now := time.Now()
				t := progressOf(statePath, now)
				if asJSON, _ := c.Flags().GetBool("json"); asJSON {
					enc := json.NewEncoder(os.Stdout)
					enc.SetIndent("", "  ")
					return enc.Encode(t)
				}
				cols, _ := termSize()
				s := screen{now: now, colour: cols > 0 && os.Getenv("NO_COLOR") == "", width: cols, view: "progress", progress: t}
				gh, _ := loadGitHub()
				s.views = w.views(nil, gh, now)
				lines, _ := s.layout(nil, nil)
				fmt.Println(strings.Join(lines, "\n"))
				return nil
			},
		}),
		briefCmd,
		prepCmd,
		logCmd,
		snoozeCmd,
		waitCmd,
		gcCmd,
		tryCmd,
		idleCmd,
		priorityCmd,
		&cobra.Command{
			Use:               "note <next step>",
			Short:             `Set the "Next:" line of this workspace's HANDOVER.md`,
			Args:              cobra.MinimumNArgs(1),
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(_ *cobra.Command, args []string) error {
				dir, err := currentWorkspace(root)
				if err != nil {
					return err
				}
				return setNext(filepath.Join(dir, "HANDOVER.md"), filepath.Base(dir), strings.Join(args, " "))
			},
		},
		done,
		undone,
		startCmd,
		&cobra.Command{
			Use:   "open <name>",
			Short: "Show a workspace's sandbox in this terminal, starting it if needed. Ctrl+\\ leaves it running",
			Long: `Show a running sandbox in this terminal. Ctrl+\ or closing the window leaves
it running.

Given a workspace with no sandbox running, it starts the workspace's sandbox
and shows it, with the Claude conversation it last held resumed. A workspace
has one sandbox, so this never makes a second.

Given a pull request from the list, it opens the sandbox already running in
the pull request's workspace, or else does what ws prep does and opens that:
an earlier review of it is resumed, not started again.
Each review gets its own workspace, <repo>-pr-<number>.`,
			Args: cobra.ExactArgs(1),
			ValidArgsFunction: func(c *cobra.Command, args []string, s string) ([]string, cobra.ShellCompDirective) {
				names, d := workspaceNames(c, args, s)
				if gh, ok := loadGitHub(); ok && len(args) == 0 {
					for _, it := range gh.Items {
						names = append(names, it.PR+"\t"+it.Reason)
					}
				}
				return names, d
			},
			RunE: func(_ *cobra.Command, args []string) error {
				return openName(w, args[0])
			},
		},
		withFlags(func(c *cobra.Command) {
			c.Flags().Int("back", 0, "also print this many lines that scrolled off above it")
		}, &cobra.Command{
			Use:               "peek <name>",
			Short:             "Print what a running sandbox's terminal shows now",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: holderNames,
			RunE: func(c *cobra.Command, args []string) error {
				h, err := findHolder(root, args[0])
				if err != nil {
					return err
				}
				back, _ := c.Flags().GetInt("back")
				return peek(h.Name, back)
			},
		}),
		&cobra.Command{
			Use:               "send <name> <message>",
			Short:             "Type a message into the idle Claude session of a running sandbox",
			Args:              cobra.MinimumNArgs(2),
			ValidArgsFunction: holderNames,
			RunE: func(_ *cobra.Command, args []string) error {
				text := strings.Join(args[1:], " ")
				if p := os.Getenv(fromProjectEnv); p != "" {
					text = managerPrefix(p) + text
				}
				return send(root, sessionsDir, home, args[0], text)
			},
		},
		&cobra.Command{
			Use:               "kill <name>",
			Short:             "Stop a running sandbox and everything in it",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: holderNames,
			RunE: func(_ *cobra.Command, args []string) error {
				h, err := findHolder(root, args[0])
				if err != nil {
					return err
				}
				forgetRunning(statePath, h.Dir) // stopped on purpose: not for `ws resume`
				return tmux("kill-session", "-t", "="+h.Name).Run()
			},
		},
		&cobra.Command{
			Use:   "watch",
			Short: "Keep the dwm bar and desktop notifications up to date",
			Args:  cobra.NoArgs,
			Run:   func(*cobra.Command, []string) { watch(w, home) },
		},
		&cobra.Command{
			// The cdgo shell function: prints the directory to cd into.
			Use:    "workspace [name] [repo|group ...]",
			Hidden: true,
			RunE: func(_ *cobra.Command, args []string) error {
				name := ""
				if len(args) > 0 {
					name, args = args[0], args[1:]
				}
				dir, err := workspace(cfg, root, name, args)
				if err == nil {
					fmt.Println(dir)
				}
				return err
			},
		},
		&cobra.Command{
			// The cdgo-sandbox shell function and cdpr --sandbox: shows the
			// workspace's sandbox, starting it when there is none.
			Use:    "sandbox <workspace dir>",
			Hidden: true,
			Args:   cobra.ExactArgs(1),
			RunE:   func(_ *cobra.Command, args []string) error { return open(root, args[0], "") },
		},
		&cobra.Command{
			// What a holder runs: becomes the sandbox itself.
			Use:    "__sandbox <workspace dir>",
			Hidden: true,
			Args:   cobra.ExactArgs(1),
			RunE:   func(_ *cobra.Command, args []string) error { return sandbox(cfg, home, args[0]) },
		},
	)

	if err := cmd.Execute(); err != nil {
		fatal(err)
	}
}

// openName opens the sandbox a name from the list stands for: a sandbox or
// its workspace, or for a pull request the sandbox of its workspace, started
// with prep only when that workspace has none.
func openName(w world, name string) error {
	pr, isPR := prKey(name)
	if !isPR {
		h, err := findHolder(w.root, name)
		// Opening a workspace always works: with no sandbox running, it
		// starts the workspace's sandbox, as cdgo-sandbox does.
		if ws := strings.TrimRight(name, "/"); err != nil && !filepath.IsAbs(ws) && !strings.Contains(ws, "/") && exists(w.root, ws) {
			// With the conversation it last held carried on.
			dir := filepath.Join(w.root, ws)
			return open(w.root, dir, resumeCommand(w.projectsDir, dir, ""))
		}
		if err != nil {
			return err
		}
		return attach(h)
	}
	// From the fetched lists, not the rows: `ws done` hides rows, and a
	// sandbox working on the pull request must be found all the same.
	c, _ := loadGitHub()
	head := ""
	for _, m := range c.Mine {
		if strings.EqualFold(m.PR, pr) {
			pr, head = m.PR, m.HeadRef
		}
	}
	for _, it := range c.Items {
		if strings.EqualFold(it.PR, pr) {
			pr, head = it.PR, it.HeadRef
		}
	}
	ws := projectOf(loadProjects(w.root), c.Mine, pr, head)
	if ws == "" {
		ws = prWorkspace(w.root, ghItem{PR: pr, HeadRef: head}, nil)
	}
	if ws != "" {
		if h, ok := holderIn(w.root, filepath.Join(w.root, ws)); ok {
			return attach(h)
		}
		// A pull request worked on in another workspace (its project's)
		// belongs to that workspace's session, where its branch and any
		// commits not pushed yet are: that one is started, not a second
		// checkout made for it.
		if m := prRE.FindStringSubmatch(pr); !strings.EqualFold(ws, m[2]+"-pr-"+m[3]) && exists(w.root, ws) {
			dir := filepath.Join(w.root, ws)
			return open(w.root, dir, resumeCommand(w.projectsDir, dir, ""))
		}
	}
	started, _, err := prep(w.root, pr, nil)
	if err != nil {
		return err
	}
	h, err := findHolder(w.root, started)
	if err != nil {
		return err
	}
	return attach(h)
}

// pathOf is the directory on the host for a name ws shows: a workspace's, a
// sandbox's, or for a pull request the clone of its repo in the workspace
// that works on it.
func pathOf(w world, name string) (string, error) {
	pr, isPR := prKey(name)
	if !isPR {
		if ws := strings.TrimRight(name, "/"); !filepath.IsAbs(ws) && !strings.Contains(ws, "/") && exists(w.root, ws) {
			return filepath.Join(w.root, ws), nil
		}
		h, err := findHolder(w.root, name)
		if err != nil {
			return "", fmt.Errorf("no workspace or sandbox named %q", name)
		}
		return h.Dir, nil
	}
	c, _ := loadGitHub()
	head := ""
	for _, m := range c.Mine {
		if strings.EqualFold(m.PR, pr) {
			pr, head = m.PR, m.HeadRef
		}
	}
	for _, it := range c.Items {
		if strings.EqualFold(it.PR, pr) {
			pr, head = it.PR, it.HeadRef
		}
	}
	ws := projectOf(loadProjects(w.root), c.Mine, pr, head)
	if ws == "" {
		ws = prWorkspace(w.root, ghItem{PR: pr, HeadRef: head}, nil)
	}
	if ws == "" {
		return "", fmt.Errorf("%s has no workspace yet; ws open %s makes one", pr, pr)
	}
	dir := filepath.Join(w.root, ws)
	if clone := filepath.Join(dir, prRE.FindStringSubmatch(pr)[2]); exists(w.root, clone) {
		return clone, nil
	}
	return dir, nil
}

// remindCmd is `ws remind`.
func remindCmd(root, statePath string) *cobra.Command {
	return &cobra.Command{
		Use:   "remind <when> <what>",
		Short: "Be reminded of something later: it shows under NEEDS YOU NOW, with a popup, until done",
		Long: `Set a reminder. When it is due it appears under NEEDS YOU NOW, with a desktop
notification, and stays there until you mark it done (d in the list, or
ws done <its name>). Until then it is a quiet row (ws -a).

When is a time from now (30m, 4h, 3d, 2w) or a day (10/12/2026, or
10/12/2026 09:30). Without arguments, the reminders are listed.

A reminder is named after its first words (delete-old-claude-folder), which
is what ws done takes; --name picks another.`,
		Example: `  ws remind 3d 'delete the old Claude folder: sudo rm -rf /persist/home/.claude'
  ws remind 10/12/2026 renew the certificate
  ws remind`,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(c *cobra.Command, args []string) error {
			st, err := loadState(statePath)
			if err != nil {
				return err
			}
			now := time.Now()
			if len(args) == 0 {
				if len(st.Reminders) == 0 {
					fmt.Println("No reminders. Set one: ws remind 3d 'what to do'")
					return nil
				}
				for _, id := range slices.Sorted(maps.Keys(st.Reminders)) {
					r := st.Reminders[id]
					when := "due " + agoText(now.Sub(time.UnixMilli(r.Due)))
					if d := time.UnixMilli(r.Due).Sub(now); d > 0 {
						when = until(d) + " (" + time.UnixMilli(r.Due).Format("Mon 02/01/2006 15:04") + ")"
					}
					fmt.Printf("%-28s %-34s %s\n", id, when, r.Text)
				}
				fmt.Println("\nRemove one: ws done <name>")
				return nil
			}
			if len(args) < 2 {
				return fmt.Errorf("say when and what, for example: ws remind 3d 'what to do'")
			}
			due, rest, err := remindTime(args, now)
			if err != nil {
				return err
			}
			id, _ := c.Flags().GetString("name")
			// Not a name anything else in the list has: done and snooze go by name.
			hs := holders(root)
			taken := func(n string) bool {
				_, ok := st.Reminders[n]
				return ok || exists(root, n) || slices.ContainsFunc(hs, func(h holder) bool { return h.Name == n })
			}
			if id == "" {
				id = reminderName(strings.Join(rest, " "), taken)
			} else if taken(id) || !regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`).MatchString(id) {
				return fmt.Errorf("the name %q is taken (by a reminder, workspace or sandbox), or is not lower case letters, digits and dashes", id)
			}
			if st.Reminders == nil {
				st.Reminders = map[string]reminder{}
			}
			st.Reminders[id] = reminder{Due: due.UnixMilli(), Text: strings.Join(rest, " ")}
			if err := st.save(statePath); err != nil {
				return err
			}
			fmt.Printf("%s: on %s ws will remind you: %s\n", id, due.Format("Mon 02/01/2006 at 15:04"), strings.Join(rest, " "))
			return nil
		},
	}
}

// reminderName names a reminder after what it says: its first few words
// that carry meaning, as the list shows it and `ws done` takes it.
func reminderName(text string, taken func(string) bool) string {
	skip := map[string]bool{"the": true, "a": true, "an": true, "to": true, "of": true, "and": true, "for": true, "my": true,
		"in": true, "on": true, "it": true, "is": true, "that": true, "this": true, "now": true, "with": true, "sudo": true}
	// Up to the first punctuation that ends the thought: what follows is
	// usually detail, such as the command to run.
	if i := strings.IndexAny(text, ":;(."); i > 8 {
		text = text[:i]
	}
	var words []string
	for _, w := range regexp.MustCompile(`[a-z0-9]+`).FindAllString(strings.ToLower(text), -1) {
		if !skip[w] {
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		words = []string{"reminder"}
	}
	// As few words as tell it apart from the others, from four up.
	for n := min(4, len(words)); n <= len(words); n++ {
		if name := strings.Join(words[:n], "-"); !taken(name) {
			return name
		}
	}
	for i := 2; ; i++ {
		if name := fmt.Sprintf("%s-%d", strings.Join(words, "-"), i); !taken(name) {
			return name
		}
	}
}

// remindTime reads when a reminder is due from the start of args, and
// returns what is left: a time from now (30m, 4h, 3d, 2w), or a day as
// DD/MM/YYYY with an optional HH:MM after it (09:00 otherwise).
func remindTime(args []string, now time.Time) (time.Time, []string, error) {
	if m := regexp.MustCompile(`^(\d+)([dw])$`).FindStringSubmatch(args[0]); m != nil {
		n, _ := strconv.Atoi(m[1])
		if m[2] == "w" {
			n *= 7
		}
		return now.AddDate(0, 0, n), args[1:], nil
	}
	if d, err := time.ParseDuration(args[0]); err == nil && d > 0 {
		return now.Add(d), args[1:], nil
	}
	if len(args) > 2 {
		if t, err := time.ParseInLocation("02/01/2006 15:04", args[0]+" "+args[1], now.Location()); err == nil {
			return t, args[2:], nil
		}
	}
	if t, err := time.ParseInLocation("02/01/2006", args[0], now.Location()); err == nil {
		return t.Add(9 * time.Hour), args[1:], nil
	}
	return time.Time{}, nil, fmt.Errorf("when %q is not a time from now (30m, 4h, 3d, 2w) or a day (10/12/2026)", args[0])
}

// duplicates warns about workspaces with more than one sandbox, which ws no
// longer creates but may still be running from before.
func duplicates(hs []holder) []string {
	in := map[string][]string{}
	for _, h := range hs {
		if h.Workspace != "" {
			in[h.Workspace] = append(in[h.Workspace], h.Name)
		}
	}
	var out []string
	for _, ws := range slices.Sorted(maps.Keys(in)) {
		if n := in[ws]; len(n) > 1 {
			out = append(out, fmt.Sprintf("! %s has %d sandboxes (%s). Keep one: ws kill <the other> once its work is saved.", ws, len(n), strings.Join(n, ", ")))
		}
	}
	return out
}

// groupCompletions offers cdgo's repo groups, then the repos in them, leaving
// out those already given, directly or through a group.
func groupCompletions(groups map[string][]string, given []string) []string {
	names := slices.Sorted(maps.Keys(groups))
	var comps []string
	for _, g := range names {
		if !slices.Contains(given, g) {
			comps = append(comps, fmt.Sprintf("%s\tgroup of %d repos", g, len(groups[g])))
		}
	}
	seen := map[string]bool{}
	for _, g := range given {
		for _, r := range groups[g] {
			seen[r] = true
		}
	}
	for _, g := range names {
		for _, r := range groups[g] {
			if !seen[r] && !slices.Contains(given, r) {
				seen[r] = true
				comps = append(comps, r+"\trepo")
			}
		}
	}
	return comps
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "error: %s\n", err)
	os.Exit(1)
}

// session is the subset of ~/.claude/sessions/<pid>.json that ws uses.
//
// ponytail: these files are Claude Code's own state, not a documented
// interface. If the format changes, write the same fields from hooks instead.
type session struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`   // interactive, or bg: a background job, which no terminal shows
	Status    string `json:"status"` // idle, busy, waiting, or shell: idle with a background shell running
	PidDomain string `json:"pidDomain"`
	ProcStart string `json:"procStart"`
	StartedAt int64  `json:"startedAt"` // unix milliseconds
	UpdatedAt int64  `json:"updatedAt"`

	StatusUpdatedAt int64 `json:"statusUpdatedAt"`
}

var nsRE = regexp.MustCompile(`pid:\[\d+\]$`)

// alive reports whether a session's process still runs. On the host that is
// the process with its ID and start time. In a sandbox, process IDs start
// from 1 in every one, so it is the process with that ID inside the
// session's own PID namespace, again with its start time (inNS: namespace,
// then the ID a process has inside it, to its start time).
//
// Start times are compared, never clocks: the wall clock and the uptime
// drift apart whenever the machine sleeps, which made every sandboxed
// session look dead after a night's suspend.
func alive(s session, ownNS string, inNS map[string]map[int]string, procStart func(pid int) string) bool {
	ns := nsRE.FindString(s.PidDomain)
	if ns == ownNS {
		return s.ProcStart != "" && procStart(s.PID) == s.ProcStart
	}
	start, ok := inNS[ns][s.PID]
	return ok && (s.ProcStart == "" || start == s.ProcStart)
}

// liveSessions returns the sessions whose process is still running.
func liveSessions(dir string) []session {
	ownNS, _ := os.Readlink("/proc/self/ns/pid")

	// The processes of every other PID namespace, by their ID inside it.
	inNS := map[string]map[int]string{}
	links, _ := filepath.Glob("/proc/[0-9]*/ns/pid")
	for _, l := range links {
		ns, err := os.Readlink(l)
		if err != nil || ns == ownNS {
			continue
		}
		proc := filepath.Dir(filepath.Dir(l))
		pid, _ := strconv.Atoi(filepath.Base(proc))
		b, err := os.ReadFile(filepath.Join(proc, "status"))
		if err != nil {
			continue
		}
		// "NSpid:\t<host ID>\t<ID in its namespace>"
		_, rest, ok := strings.Cut(string(b), "\nNSpid:")
		if !ok {
			continue
		}
		line, _, _ := strings.Cut(rest, "\n")
		ids := strings.Fields(line)
		inner, err := strconv.Atoi(ids[len(ids)-1])
		if err != nil {
			continue
		}
		if inNS[ns] == nil {
			inNS[ns] = map[int]string{}
		}
		inNS[ns][inner] = procStart(pid)
	}

	var out []session
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	// Each sandbox has its own folder (see sandboxArgs): process IDs repeat
	// across sandboxes, and with them the file names.
	more, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), "sandbox-sessions", "*", "*.json"))
	for _, f := range append(files, more...) {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s session
		if json.Unmarshal(b, &s) != nil {
			continue
		}
		if alive(s, ownNS, inNS, procStart) {
			out = append(out, s)
		}
	}
	return out
}

// procStart returns a process's start time in clock ticks since boot, or "".
// With the PID it identifies a process exactly, since PIDs are reused.
func procStart(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	// Field 22, counted after the command name, which may contain spaces.
	f := strings.Fields(string(b)[strings.LastIndexByte(string(b), ')')+1:])
	if len(f) < 20 {
		return ""
	}
	return f[19]
}

// job is a background session from `claude agents --json`.
type job struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Name      string `json:"name"`
	State     string `json:"state"`
	StartedAt int64  `json:"startedAt"`
}

// blockedJobs returns the background sessions that are stopped waiting for
// the user. They have no process, so they never show up as a live session.
func blockedJobs() []job {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "claude", "agents", "--json", "--all").Output()
	if err != nil {
		return nil
	}
	var all, out []job
	if json.Unmarshal(b, &all) != nil {
		return nil
	}
	// None blocked is an answer too, and not the same as no answer.
	out = []job{}
	for _, j := range all {
		if j.State == "blocked" {
			out = append(out, j)
		}
	}
	return out
}

// state is what the user has dismissed. Parked maps a parkKey to when it was
// marked done, and Snoozed a row name to when its snooze ends, both in unix
// milliseconds.
type state struct {
	Parked  map[string]int64 `json:"parked"`
	Snoozed map[string]int64 `json:"snoozed"`
	// Rows the user set to wait for GitHub, by name, with when (wait.go).
	Waiting map[string]int64 `json:"waiting,omitempty"`
	// What the user set as the priority of a project or a row, by name:
	// urgent, high, normal or low (priority.go).
	Priority map[string]string `json:"priority,omitempty"`
	// The workspaces whose sessions ws stopped for being idle (idle.go),
	// to start again when something is to be handed to them.
	Idled map[string]idled `json:"idled,omitempty"`
	// When the user stopped every sandbox (ws stop), until ws resume: ws
	// starts none by itself meanwhile.
	Paused    int64               `json:"paused,omitempty"`
	Reminders map[string]reminder `json:"reminders,omitempty"` // by a short name, r1, r2, ...
	Reloaded  map[string]reloaded `json:"reloaded,omitempty"`  // by workspace: sandboxes restarted for new instructions
	Opened    map[string]int64    `json:"opened,omitempty"`    // by row name: when the user last opened it
	Woken     map[string]woken    `json:"woken,omitempty"`     // by workspace: when ws last handed its session changes on its PRs (events.go)
	NoWake    map[string]bool     `json:"no_wake,omitempty"`   // workspaces whose session is not told of changes on its PRs
	Tasks     map[string]string   `json:"tasks,omitempty"`     // by workspace: the project it is a task of (manager.go)
	TaskDirs  map[string]string   `json:"taskDirs,omitempty"`  // by task: its folder when it became one (dirID): one made later under its name is no task
	// The rows the user dealt with, by name, with when and what each was
	// in the Inbox for (handled.go); and the ones dealt with last, for
	// undo.
	Handled     map[string]handledAt `json:"handled,omitempty"`
	LastHandled []string             `json:"last_handled,omitempty"`
	// When ws last asked a workspace's session, on the user's Enter, to
	// say what it needs (audit.go, askAgain), Unix milliseconds.
	Asked map[string]int64 `json:"asked,omitempty"`
	// Set by rows from the configuration, not kept: whether sessions are
	// told of changes on their pull requests.
	wakes       bool
	Managers    map[string]bool                `json:"managers,omitempty"`     // projects whose session is a manager, with a door (manager.go)
	Accepts     map[string][]acceptRec         `json:"accepts,omitempty"`      // by project: what its manager accepted into it (shared.go)
	Protected   map[string]map[string][]string `json:"protected,omitempty"`    // by project and repository: the files of its acceptance tests
	WaveChecks  map[string]waveCheck           `json:"wave_checks,omitempty"`  // by project and wave ("p/2"): the run of the wave's tests
	CheckerDirs map[string]string              `json:"checker_dirs,omitempty"` // by project: the workspace ws made for its waves' tests
	Plans       map[string]planRec             `json:"plans,omitempty"`        // by workspace: a task being planned before it is built (plan.go)
	Lookout     lookoutRec                     `json:"lookout,omitzero"`       // what was done on GitHub in the user's name, for the lookout to read (lookout.go)
	Designs     map[string]designRec           `json:"designs,omitempty"`      // by project: its phase, what the user agreed to, its second reader and its manager's conversation (campaign.go)
	Verifies    map[string]verifyRec           `json:"verifies,omitempty"`     // by verifier workspace: the workspace it verifies, mounted read-only in it, and what was staged there (verify.go)
	VerifyQueue map[string]verifyWait          `json:"verifyQueue,omitempty"`  // by task: verifiers asked for that wait their turn (verify.go)
	Links       map[string][]tie               `json:"links,omitempty"`        // by workspace: what it is in the company's tracker, as the user linked it (link.go)
	View        string                         `json:"view,omitempty"`         // the list last shown: see screen.view
}

// reminder is something the user asked to be told about later.
type reminder struct {
	Due  int64  `json:"due"` // Unix milliseconds
	Text string `json:"text"`
}

func loadState(path string) (state, error) {
	st := state{Parked: map[string]int64{}, Snoozed: map[string]int64{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%s: %w", path, err)
	}
	if st.Parked == nil {
		st.Parked = map[string]int64{}
	}
	if st.Snoozed == nil {
		st.Snoozed = map[string]int64{}
	}
	return st, nil
}

func (st state) save(path string) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// Replaced in one step: a save cut short (a crash, the power) must not
	// leave half a file, which every command would then fail to read.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Chmod(0o644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// until says how long from now, rounded up to the unit shown: "in 10m",
// "in 5h", "in 3d".
func until(d time.Duration) string {
	switch {
	case d <= 0:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int((d+time.Minute-1)/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh", int((d+time.Hour-1)/time.Hour))
	}
	return fmt.Sprintf("in %dd", int((d+12*time.Hour)/(24*time.Hour)))
}

// parkKey turns a name given to done or undone into the key rows() looks up:
// a workspace name, or an absolute, symlink-free path outside the workspaces.
func parkKey(root, name string) string {
	if !filepath.IsAbs(name) && !strings.HasPrefix(name, ".") {
		return strings.TrimRight(name, "/") // a workspace, perhaps completed as a directory
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return name
	}
	abs = resolve(abs)
	if ws := workspaceOf(root, abs); ws != "" {
		return ws
	}
	return abs
}

// jobKey is the parkKey of a blocked background session's row.
func jobKey(root string, j job) string {
	if ws := workspaceOf(root, j.Cwd); ws != "" {
		return ws
	}
	return resolve(filepath.Clean(j.Cwd))
}

// link is an address as a terminal shows a link: its text is the address in
// full, which terminals that find links by their look also take, and on a
// terminal it is marked as a hyperlink besides.
func link(url string) string {
	if !term(os.Stdout) {
		return url
	}
	return "\033]8;;" + url + "\033\\" + blue + url + reset + "\033]8;;\033\\"
}

// withFlags returns a command with its flags set up, for one defined where
// it is added.
func withFlags(set func(*cobra.Command), c *cobra.Command) *cobra.Command {
	set(c)
	return c
}

func exists(root, key string) bool {
	if !filepath.IsAbs(key) {
		key = filepath.Join(root, key)
	}
	_, err := os.Stat(key)
	return err == nil
}

type row struct {
	Kind  string // session, job, sandbox, workspace or github
	State string // waiting, blocked, idle, idle+shell, busy, no-claude, "-" (no session), or a GitHub state
	Level string // act, turn, yours, working, waiting or quiet
	// What the session declared of itself and what ws shows for it
	// (status.go): Eff is "" for a row with no such account.
	Eff, Declared, Line, NextStep, On, Note string
	Waits                                   bool // the user set it to wait for GitHub (wait.go)
	// Its priority (priority.go): the level, whether the user set it (and
	// on this row, not its project), from what ws worked it out, what ws
	// would make it when that is more than was set, and how many open
	// pull requests wait on it.
	Pri, PriWhy, PriHint string
	PriSet, PriOwn       bool
	Unblocks             int
	DeclaredAt           time.Time
	// The user's step as the session named it (ws status --do), and what
	// to commit and push when it is that; "" when it did not say.
	Do     string
	Risk   string // how much attention what it staged needs, as it said (brief.go)
	Brief  string // the file in its workspace that says what it staged
	Push   []pushSpec
	SaidPR string // the pull request it named with its status (--pr)
	// Changes on its pull requests ws handed the session that it has not
	// answered with a status yet (events.go), and when.
	Woken     string
	WokenAt   time.Time
	Since     time.Time
	Workspace string // a workspace name, or a directory outside the workspaces
	Session   string
	SessionID string
	JobID     string
	Sandbox   string // the running sandbox, for open, peek, send and kill
	Attached  bool   // whether a window shows the sandbox
	Task      string
	Next      string
	Move      string // what the row wants from the user
	Branches  string
	Last      time.Time

	URL, Title, Reason, PR string // GitHub rows

	SnoozedUntil time.Time

	// Projects: the project's row has Project set and the wave fields; its
	// GitHub rows have Project and Parent, the name of the row they follow.
	Project, Parent, Goal, Wave  string
	TaskOf                       string // for a task's row: the project whose manager directs it (manager.go)
	WaveN, WavesDone, WavesTotal int    // WaveN is the first wave not ticked, from 1; 0 when all are
	Lead                         bool   // the row the project's GitHub rows follow
	Reminder                     string // a reminder's row: its name
	ReviewOf                     string // a review workspace's row: the pull request it reviews
	PRState                      string // of ReviewOf, once it is over: "merged" or "closed"
	// The user has already reviewed the pull request this row reviews, and
	// its author has not pushed or answered since: how ("approved",
	// "changes requested", "commented") and when. A review a session has
	// staged for it meanwhile has nothing left to say.
	Reviewed   string
	ReviewedAt time.Time
	LastText   string // a session: what Claude last said, for the preview
	Stage      string // a pull request reviewed in its own workspace: how far that is
	Drafted    bool   // its review workspace holds a conversation, running or not
	Staged     bool   // its review workspace holds a staged review or replies for `ws post`
	// For a session: the line and the push it declared, whatever the row
	// shows; and when it is stuck on its screen, the evidence (stuck.go).
	SaidLine string
	// For a waiting session: "question" when its transcript holds one it
	// asked on purpose, "menu" when it waits with none asked.
	Asks     string
	SaidPush []pushSpec
	Stuck    *stuck
	// The menu on its screen, when it is one ws can read whole, and the
	// sandbox to answer it in: its own, or for a pull request's row the
	// session's that reviews it (answer.go).
	Options   []option
	OptionsOf string
	Overtaken bool // it says post, and all it drafted answers threads resolved on GitHub since
	// It says post, and its workspace holds nothing for ws post.
	NothingStaged bool
	// And a review it staged has been created on GitHub since: it was
	// posted, and nothing of it is left.
	Posted bool
	// What the row is in the Inbox for (handled.go): the cause; when the
	// user dealt with it, if that still stands; that
	// it is back for something newer; and what keeps it out for now
	// because its step cannot be carried out from the row.
	Cause     cause
	HandledAt time.Time
	Back      bool
	Unclear   string
	// A pull request's row: a bot asked for the review; the user's last
	// review of it approved; its author has pushed commits since.
	Bot, Approved, Commits bool
	// It says merge, and its pull request, the user's own, is not
	// approved yet: how its review stands.
	AwaitsReview string
	// When ws saw what a pull request's row is listed for happen, where
	// that is later than Since (handled.go, seenAt).
	SeenAt      time.Time
	Tracker     bool      // an update for the tracker is all its workspace has to post (linearpost.go)
	Context     int64     // tokens of conversation its session carries, when that is nearly full (stall.go)
	Raised      bool      // its level was raised by one of its GitHub rows
	RaisedSince time.Time // how long the rows that raised it have waited
}

// reviewWorkspace reports whether ws is the workspace cdpr makes for
// reviewing the pull request.
func reviewWorkspace(ws, pr string) bool {
	m := prRE.FindStringSubmatch(pr)
	return m != nil && ws == m[2]+"-pr-"+m[3]
}

// since is when the row began to wait on the user: for a project raised by
// its pull requests, as long as they have.
func (r row) since() time.Time {
	if r.Raised {
		return r.RaisedSince
	}
	return r.Since
}

// Name is what the user types to act on the row: the sandbox, the pull
// request, or the workspace.
func (r row) Name() string {
	switch {
	case r.Kind == "reminder", r.Kind == "intake":
		return r.Reminder
	case r.Sandbox != "":
		return r.Sandbox
	case r.PR != "":
		return r.PR
	}
	return r.Workspace
}

func rows(root string, ps map[string]project, sessions []session, jobs []job, hs []holder, gh ghCache, st state, now time.Time) []row {
	var out []row
	seen := map[string]bool{}   // workspaces that have a row
	seenID := map[string]bool{} // session IDs that have a row
	// When a session counts as stalled in a long turn, or as nearly full.
	stall := loadConfig().Stall
	tokens := tokensOf(statePathOf(root))

	// project fills in a project's row. With no session running in it, the
	// row is finished or stalled when the project is.
	project := func(r *row) {
		p, ok := ps[r.Workspace]
		if !ok {
			return
		}
		v := p.view(gh.Mine)
		r.Project, r.Goal, r.WaveN, r.WavesTotal = p.Name, p.Goal, v.Current, len(v.Waves)
		for _, w := range v.Waves {
			if w.Done {
				r.WavesDone++
			}
		}
		if v.Current > 0 {
			r.Wave = v.Waves[v.Current-1].Text
		}
		if (r.Kind == "workspace" || r.Kind == "sandbox") && r.State != "untracked" {
			if state, move := projectState(v, now); state != "" {
				r.State, r.Since, r.Move = state, v.Moved, move
			}
		}
	}

	add := func(r row, cwd string, h *holder) {
		// A live trial of ws eval is no work of the user's: it is not in
		// their list (evallive.go).
		if evalTrialOf(root, cwd) {
			return
		}
		r.Workspace = cwd
		if ws := workspaceOf(root, cwd); ws != "" {
			seen[ws] = true
			r.Workspace = ws
			// Done hides a workspace's session too, as it stood then: it
			// comes back when it does something new (it starts working, or
			// has a question), so nothing that needs the user stays hidden.
			if at, parked := st.Parked[ws]; parked && r.Kind != "job" && !r.Since.After(time.UnixMilli(at)) {
				return
			}
			describe(&r, filepath.Join(root, ws))
			project(&r)
		}
		if r.Session == r.Workspace {
			r.Session = ""
		}
		if h != nil {
			r.Sandbox, r.Attached = h.Name, h.Attached
			if r.State == "finished" { // `ws done` does not hide a running sandbox
				r.Move = fmt.Sprintf("All waves merged: ws kill %s, then ws done %s", h.Name, r.Workspace)
			}
		}
		out = append(out, r)
	}

	ownNS, _ := os.Readlink("/proc/self/ns/pid")
	used := map[string]bool{}
	for _, s := range sessions {
		seenID[s.SessionID] = true
		var h *holder
		for i := range hs {
			if hs[i].owns(s, ownNS) {
				h = &hs[i]
				used[h.Name] = true
				break
			}
		}
		state := s.Status
		if state == "shell" {
			state = "idle+shell"
		}
		since := s.StatusUpdatedAt
		if since == 0 {
			since = s.UpdatedAt
		}
		// Restarted by ws for new instructions and idle ever since: it has
		// waited as long as it had before, not since the restart.
		if rl, ok := st.Reloaded[workspaceOf(root, s.Cwd)]; ok && s.Status == "idle" && since < rl.At+reloadGrace.Milliseconds() && rl.Since > 0 {
			since = rl.Since
		}
		r := row{Kind: "session", State: state, Session: s.Name, SessionID: s.SessionID, Since: time.UnixMilli(since)}
		// Where the session itself says it stands, checked against what
		// ws sees of it.
		if ws := workspaceOf(root, s.Cwd); ws != "" {
			d, ok := loadDeclared(filepath.Join(root, ws))
			// One file per workspace: with a second session in it, it
			// speaks for the one the hooks ran for.
			ok = ok && (d.Session == "" || d.Session == s.SessionID)
			if d.PR == "" { // a review workspace speaks of its pull request
				d.PR = reviews.get(filepath.Join(root, ws), time.Hour, func() string { return reviewOf(filepath.Join(root, ws)) })
			}
			r.Eff, r.Note = effective(state, r.Since, d, ok, gh, now)
			if r.Eff == "review" && strings.HasPrefix(r.Note, overPrefix+"CI ") && ciKnown(root, d) {
				r.Eff, r.Note = "waiting", ""
			}
			if r.Eff == "review" && strings.HasPrefix(r.Note, overPrefix) && overQuiet(root, ws, d, gh, st, true, now) {
				r.Eff, r.Note = "waiting", overNote(d, gh)
			}
			if note := longTurn(state, r.Since, d, ok, now, stall.longTurn()); note != "" {
				r.Eff, r.Note = "stalled", note
			}
			if t := tokens.Sessions[s.SessionID]; t != nil && !t.Behind && contextPill(t.Ctx, stall.context()) != "" {
				r.Context = t.Ctx
			}
			// Woken for changes on its pull requests and not yet said where
			// it stands since: the list says what for, and, when it sits at
			// its prompt long after, that it did not answer.
			// Answered is a state said in a turn that began after the
			// message: one woken while busy ends the turn it was in first.
			if wk, woke := st.Woken[ws]; woke && (wk.Held > 0 || !ok || d.SaidTurn < wk.At) {
				r.Woken, r.WokenAt = wk.For, time.UnixMilli(wk.At)
				switch {
				case wk.Held > 0:
					r.Woken = fmt.Sprintf("%d changes on its PRs wait behind its question", wk.Held)
				case (state == "idle" || state == "idle+shell") && now.Sub(r.WokenAt) > ignoredFor:
					r.Eff, r.Note = "stalled", "woken for "+wk.For+", and has not said where it stands"
				}
			}
			if ok && d.current() {
				r.Declared, r.DeclaredAt = d.State, time.UnixMilli(d.At)
				// What it said, kept apart from what the row shows: on a
				// row shown as something else (a menu on its screen) the
				// line and the step are dropped below, and stuck.go needs
				// them to say what the screen contradicts.
				r.SaidLine, r.SaidPush = d.Line, d.Push
				// Its line goes with the state it gave it for. Shown as
				// something else (a question on screen, a turn running),
				// the line would say the wrong thing.
				if r.Eff == d.State || r.Note != "" {
					r.Line, r.NextStep, r.On = d.Line, d.Next, d.On
					r.Do, r.Push = d.Do, d.Push
					r.Risk, r.Brief = d.Risk, d.Brief
					// The pull request it named is the one its step is
					// about: what Enter acts on for this row.
					r.SaidPR = d.PR
				}
			}
		}
		add(r, s.Cwd, h)
	}
	// Sandboxes with only a shell in them, or with a Claude whose status
	// file another sandbox overwrote (both started before each sandbox had
	// its own folder for them): that one may be waiting, so it is shown.
	var claudes map[string]time.Duration // scanned once, and only when needed
	for i, h := range hs {
		if used[h.Name] {
			continue
		}
		if claudes == nil {
			claudes = claudeSandboxes()
		}
		r := row{Kind: "sandbox", State: "no-claude", Since: lastTouched(h.Dir)}
		// A Claude that has just started has not written its file yet.
		if h.NS != ownNS && claudes[h.NS] > untrackedAfter {
			r.State = "untracked"
			r.Move = fmt.Sprintf("Claude is running here but ws cannot see its state; check it with ws open %s, and restart the sandbox to track it", h.Name)
		}
		add(r, h.Dir, &hs[i])
	}
	for _, j := range jobs {
		// Done hides the blocked jobs that existed then, not later ones.
		if at, ok := st.Parked[jobKey(root, j)]; ok && j.StartedAt < at {
			continue
		}
		// A workspace with a session or sandbox running now speaks for
		// itself. The record is then of an earlier session there (one ws
		// restarted, say), which Claude Code keeps as blocked for good.
		if ws := workspaceOf(root, j.Cwd); ws != "" && seen[ws] {
			continue
		}
		if !seenID[j.SessionID] {
			add(row{Kind: "job", State: "blocked", Session: j.Name, SessionID: j.SessionID, JobID: j.ID, Since: time.UnixMilli(j.StartedAt)}, j.Cwd, nil)
		}
	}

	heads := cloneHeads{}
	sawAt := loadPRWatch(root).Pulses
	for _, it := range gh.Items {
		// Done hides a pull request until it has new activity.
		if at, ok := st.Parked[it.PR]; ok && !it.Since.After(time.UnixMilli(at)) {
			continue
		}
		r := row{
			Kind: "github", State: it.State, PR: it.PR, URL: it.URL, Title: it.Title, Reason: it.Reason,
			Since: it.Since, Workspace: projectOf(ps, gh.Mine, it.PR, it.HeadRef), Move: it.Reason + ": " + it.Title,
			Bot: it.Bot, Approved: it.Approved, Commits: it.Commits,
		}
		// When ws saw it happen, where it did: a commit is dated when it
		// was made, and is pushed, and tested, later.
		for pr, p := range sawAt {
			if !strings.EqualFold(pr, it.PR) {
				continue
			}
			if it.State == "ci-fail" && p.ChecksAt != 0 {
				r.SeenAt = time.UnixMilli(p.ChecksAt)
			}
			if it.Commits && p.HeadAt != 0 {
				r.SeenAt = time.UnixMilli(p.HeadAt)
			}
		}
		// Only a project that owns the pull request groups it; a workspace
		// that merely has its branch checked out does not.
		r.Project = r.Workspace
		if r.Workspace == "" {
			r.Workspace = prWorkspace(root, it, heads)
		}
		if reviewWorkspace(r.Workspace, r.PR) {
			dir := filepath.Join(root, r.Workspace)
			r.Drafted = drafted.get(dir, 30*time.Second, func() bool {
				home, _ := os.UserHomeDir()
				id, _ := lastConversation(filepath.Join(home, ".claude", "projects"), dir)
				return id != ""
			})
			r.Staged = staged.get(dir+" "+r.PR, 10*time.Second, func() bool {
				if m := prRE.FindStringSubmatch(r.PR); m != nil {
					if _, ok := findStagedReview(dir, m[3]); ok {
						return true
					}
				}
				left := openDrafts(dir, r.PR)
				return len(left) > 0
			})
			// A review staged before the user last approved or requested
			// changes themselves is overtaken (as ws post has it): no
			// cause to post anything.
			if m := prRE.FindStringSubmatch(r.PR); r.Staged && m != nil && !it.SettledAt.IsZero() {
				if rv, ok := findStagedReview(dir, m[3]); ok && stagedAt(rv.Dir).Before(it.SettledAt) && len(openDrafts(dir, r.PR)) == 0 {
					r.Staged = false
				}
			}
		}
		out = append(out, r)
	}

	// A reminder is quiet until it is due, then needs the user until done.
	for id, rem := range st.Reminders {
		out = append(out, row{Kind: "reminder", State: "reminder", Reminder: id, Move: rem.Text, Since: time.UnixMilli(rem.Due)})
	}

	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		// One whose session is stopped and whose word still stands
		// (idle.go): listed as its session was, however old, and hidden
		// by done only for what it said before that.
		if e.IsDir() && !seen[e.Name()] {
			if r, ok := stoppedRow(root, e.Name(), st, gh, now); ok {
				if at, parked := st.Parked[e.Name()]; parked && !r.Since.After(time.UnixMilli(at)) && !r.DeclaredAt.After(time.UnixMilli(at)) {
					continue
				}
				describe(&r, filepath.Join(root, e.Name()))
				project(&r)
				out = append(out, r)
				continue
			}
		}
		if _, parked := st.Parked[e.Name()]; !e.IsDir() || seen[e.Name()] || parked {
			continue
		}
		dir := filepath.Join(root, e.Name())
		last := lastTouched(dir)
		// A project shows however long it has been left: that is when it
		// needs the user most.
		if _, isProject := ps[e.Name()]; now.Sub(last) > recent && !isProject {
			continue
		}
		r := row{Kind: "workspace", State: "-", Workspace: e.Name(), Since: last}
		describe(&r, dir)
		project(&r)
		out = append(out, r)
	}

	for i := range out {
		out[i].PRState = strings.ToLower(gh.Closed[out[i].ReviewOf])
		// The pull request it reviews, or the one its session named.
		// Only a review the user gave after the session said its piece: one
		// from before is what the session's work follows on from. And never
		// while replies it drafted are still unposted: those are not said
		// by the review, and the user posting some of them is itself the
		// newest thing they did there.
		if r := &out[i]; r.Kind != "github" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) {
			dir := filepath.Join(root, r.Workspace)
			r.Tracker = !r.Staged && !stagedForGitHub(dir) && offersLinear(dir)
		}
		if r := &out[i]; r.Kind != "github" && r.Do == "post" && r.Workspace != "" && !filepath.IsAbs(r.Workspace) && !r.Staged {
			dir := filepath.Join(root, r.Workspace)
			r.Overtaken = !hasStaged(dir) && overtaken(dir)
			r.NothingStaged = !hasStaged(dir)
			// Made a draft on GitHub after it said so, and long enough ago
			// that the draft is no longer offered for submitting
			// (draftOpen): until then the row may come back for it.
			marks, _ := filepath.Glob(filepath.Join(dir, "pr*review*", createdMark))
			for _, m := range marks {
				if fi, err := os.Lstat(m); err == nil && r.NothingStaged && fi.ModTime().After(r.DeclaredAt) && now.Sub(fi.ModTime()) > draftOpen {
					r.Posted = true
				}
			}
		}
		// It says merge, and the pull request, the user's own, has no
		// approval yet: there is nothing to merge until its reviewer has
		// answered.
		if r := &out[i]; r.Kind != "github" && r.Do == "merge" {
			pr := r.SaidPR
			if pr == "" {
				pr = r.ReviewOf
			}
			for _, m := range gh.Mine {
				if pr != "" && strings.EqualFold(m.PR, pr) && (m.State == "OPEN" || m.State == "") && (m.Review == "REVIEW_REQUIRED" || m.Review == "CHANGES_REQUESTED") {
					r.AwaitsReview = strings.ToLower(strings.ReplaceAll(m.Review, "_", " "))
				}
			}
		}
		for _, pr := range []string{out[i].ReviewOf, out[i].SaidPR} {
			p, ok := gh.Pulses[pr]
			if !ok || pr == "" || p.Reviewed == "" || !p.ReviewedAt.After(out[i].DeclaredAt) || out[i].Workspace == "" || filepath.IsAbs(out[i].Workspace) {
				continue
			}
			dir := filepath.Join(root, out[i].Workspace)
			if out[i].Tracker || drafts.get(dir+" *", 10*time.Second, func() int { return len(openDrafts(dir, "")) }) > 0 {
				continue
			}
			out[i].Reviewed, out[i].ReviewedAt = strings.ToLower(strings.ReplaceAll(p.Reviewed, "_", " ")), p.ReviewedAt
			break
		}
	}
	// A project's tasks: the other workspaces its manager directs.
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		for _, task := range tasksOf(root, ps[name], st) {
			for i := range out {
				if out[i].Kind != "github" && out[i].Workspace == task && out[i].TaskOf == "" {
					out[i].TaskOf = name
				}
			}
		}
	}
	st.wakes = loadConfig().WakeSessions
	for i := range out {
		out[i].Cause = causeOf(out[i], root)
	}
	classify(out, st, now, priFactsOf(root, ps, st))
	// A row whose step cannot be carried out from the row is not in the
	// Inbox while its session is asked to say it properly.
	held := hideUnclear(out, root, st, now)
	// Nor is a design while its second reader has it (campaign.go).
	if holdDesigns(out, root, ps, st, now) || held {
		arrange(out)
	}
	return out
}

// classify sets each row's level and orders the rows: by level, and within
// the levels that wait on the user, longest waiting first.
func classify(rs []row, st state, now time.Time, facts ...priFacts) {
	for i := range rs {
		rs[i].Level = levelOf(rs[i], now)
		// A review of a pull request that has merged or closed is over,
		// unless its session is mid-work or asking something.
		if rs[i].PRState != "" && rs[i].State != "busy" && rs[i].State != "waiting" && rs[i].State != "blocked" && rs[i].Eff != "asking" && rs[i].Eff != "blocked" {
			rs[i].Level = quiet
		}
		// A review staged for a pull request the user has reviewed since,
		// with nothing new from its author: there is nothing to post. Not
		// when the session asks something, is blocked, or names a step
		// that is no posting of a review (a merge, a push, a decision).
		if r := &rs[i]; r.Reviewed != "" && r.Kind != "github" && r.Eff == "review" && (r.Do == "" || r.Do == "post") && r.State != "busy" && r.State != "waiting" {
			r.Level = quiet
			r.Note = "you have already reviewed this (" + r.Reviewed + ") and its author has not pushed or answered since: nothing to post"
		}
		// A manager that names a posting as its step and has staged
		// nothing itself speaks of its tasks' work, which their rows have.
		if r := &rs[i]; r.Kind != "github" && r.Do == "post" && st.Managers[r.Workspace] && r.NothingStaged && (r.Eff == "review" || r.Eff == "blocked") && r.State != "busy" && r.State != "waiting" {
			r.Level = quiet
			r.Note = "it has staged nothing itself: what its tasks staged is on their rows"
		}
		// It says post, and what it staged is on GitHub already: nothing
		// is left to post. A review still owed shows on the pull
		// request's own row.
		if r := &rs[i]; r.Kind != "github" && r.Do == "post" && r.Posted && r.Eff == "review" && r.State != "busy" && r.State != "waiting" {
			r.Level = quiet
			r.Note = "what it staged has been posted: nothing left to post"
		}
		// It says merge and the pull request is not approved: it waits on
		// the reviewer, and is the user's turn once that has answered.
		if r := &rs[i]; r.AwaitsReview != "" && (r.Eff == "blocked" || r.Eff == "review") && r.State != "busy" && r.State != "waiting" {
			r.Level = waiting
			r.Note = "nothing to merge yet: its review stands at " + r.AwaitsReview
		}
		// A project whose waves have all merged, with no session that
		// says otherwise: nothing is left to do.
		if r := &rs[i]; r.State == "finished" && r.Kind != "github" && r.Sandbox == "" {
			r.Level = quiet
		}
		// Replies drafted to threads that have all been resolved on GitHub
		// since: nothing is left to post, whatever the session still says.
		if r := &rs[i]; r.Overtaken && (r.Eff == "review" || r.Eff == "blocked") && r.State != "busy" && r.State != "waiting" {
			r.Level = quiet
			r.Note = "the review threads its drafted replies answer were resolved on GitHub: nothing to post"
		}
		// The control session waiting at its prompt is not something to do.
		if rs[i].Sandbox == controlName && rs[i].State != "waiting" {
			rs[i].Level = quiet
		}
		if since, ok := waitsOn(st, rs[i]); ok && needsUser(rs[i].Level) {
			rs[i].Level, rs[i].Note, rs[i].Waits = waiting, waitNote(since, now), true
		}
		settleRow(&rs[i], rs, st, now)
		if until, ok := snoozedTill(st, rs[i], now); ok {
			rs[i].Level, rs[i].SnoozedUntil = quiet, time.UnixMilli(until)
		}
	}

	// A project's GitHub rows go under the project's row, which takes the
	// most urgent level among them; a snoozed project quiets them too.
	lead := map[string]int{}
	for i := range rs {
		if p := rs[i].Project; p != "" && rs[i].Kind != "github" {
			if _, ok := lead[p]; !ok {
				lead[p], rs[i].Lead = i, true
			}
		}
	}
	for i := range rs {
		j, ok := lead[rs[i].Project]
		if rs[i].Kind != "github" || !ok {
			continue
		}
		p := &rs[j]
		rs[i].Parent = p.Name()
		// A pull request that a task of the project has in a workspace
		// of its own is that task's: its row says what the user is to do,
		// or that it is being worked on. Under the project it would be
		// the same step a second time, on a manager with nothing to ask.
		if slices.ContainsFunc(rs, func(t row) bool {
			return t.Kind != "github" && t.TaskOf == rs[i].Project && reviewWorkspace(t.Workspace, rs[i].PR) && (t.Level != quiet || t.State == "busy")
		}) {
			rs[i].Level = quiet
		}
		k, pk := levelRank(rs[i].Level), levelRank(p.Level)
		switch {
		case !p.SnoozedUntil.IsZero():
			rs[i].Level = quiet
		case k < pk:
			p.Level, p.Raised, p.RaisedSince = rs[i].Level, true, rs[i].Since
		case k == pk && p.Raised && rs[i].Since.Before(p.RaisedSince):
			p.RaisedSince = rs[i].Since
		}
	}

	// A pull request being reviewed in its own workspace (<repo>-pr-<n>) is
	// one piece of work with the session reviewing it: the session goes
	// under the pull request's row, which says how far the review is.
	for i := range rs {
		g := &rs[i]
		if g.Kind != "github" || g.Parent != "" || !reviewWorkspace(g.Workspace, g.PR) {
			continue
		}
		g.Stage = "not started"
		if g.Drafted {
			g.Stage = "draft saved, session stopped"
		}
		for j := range rs {
			s := &rs[j]
			if s.Kind == "github" || s.Workspace != g.Workspace || s.Parent != "" {
				continue
			}
			g.Lead, s.Parent = true, g.Name()
			switch s.State {
			case "busy":
				g.Stage = "Claude is working on it"
			case "waiting", "blocked":
				g.Stage = "Claude has a question"
				if g.SnoozedUntil.IsZero() {
					g.Level = act
				}
			case "idle", "idle+shell", "stopped":
				// Ready only when there is something on disk for `ws post`:
				// a session that kept its findings in its conversation has
				// nothing to post yet.
				g.Stage = "nothing staged"
				if g.Staged {
					g.Stage = "draft ready"
				}
			case "untracked":
				g.Stage = "Claude is on it (state unknown)"
			case "no-claude":
				g.Stage = "sandbox open, no Claude"
			default: // the workspace alone
				s.Level = quiet
			}
			if !g.SnoozedUntil.IsZero() {
				s.Level = quiet
			}
			// Its session asks the user something, or has staged
			// something, that they have not dealt with: the pull
			// request's row, which the session is listed under, is back
			// for that, whatever was dealt with of what GitHub shows.
			if needsUser(s.Level) && !needsUser(g.Level) && g.SnoozedUntil.IsZero() && s.Declared != "" && (s.Eff == "asking" || s.Eff == "blocked" || s.Eff == "review") {
				g.Level, g.HandledAt, g.Back, g.Note = s.Level, time.Time{}, true, ""
			}
		}
		if g.Stage != "" {
			g.Move = "[" + g.Stage + "] " + g.Move
		}
	}

	var known priFacts
	if len(facts) > 0 {
		known = facts[0]
	}
	prioritise(rs, st, known, now)
	arrange(rs)
}

// arrange orders the rows: by level, within the levels that wait on the
// user the more pressing and the longest waiting first, and each lead
// with the rows that follow it.
func arrange(rs []row) {

	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		if la, lb := levelRank(a.Level), levelRank(b.Level); la != lb {
			return la < lb
		}
		// Among what needs the user, the more pressing first.
		if pa, pb := priRank(a.Pri), priRank(b.Pri); needsUser(a.Level) && pa != pb {
			return pa < pb
		}
		if needsUser(a.Level) {
			return a.since().Before(b.since())
		}
		return a.Since.After(b.Since)
	})
	var top, kids []row
	for _, r := range rs {
		if r.Parent != "" {
			kids = append(kids, r)
		} else {
			top = append(top, r)
		}
	}
	out := rs[:0]
	for _, r := range top {
		out = append(out, r)
		for _, k := range kids {
			if r.Lead && k.Parent == r.Name() {
				out = append(out, k)
			}
		}
	}
}

// world holds where ws reads its state from.
type world struct {
	root, sessionsDir, projectsDir, jobsDir, statePath string
}

// collect gathers every row, with what each wants from the user. GitHub
// comes from the cache `ws watch` keeps, fetched here when there is none yet
// or when refresh is set.
func (w world) collect(now time.Time, refresh bool) ([]row, ghCache, error) {
	if s, ok := w.latest(now); ok && !refresh {
		c, _ := loadGitHub()
		return s.Rows, c, nil
	}
	st, err := loadState(w.statePath)
	if err != nil {
		return nil, ghCache{}, err
	}
	// The slowest parts, since they start the Claude CLI and gh.
	jobs := make(chan []job, 1)
	go func() { jobs <- blockedJobs() }()
	gh := make(chan ghCache, 1)
	go func() {
		c, ok := loadGitHub()
		if !ok || refresh {
			if fresh, err := refreshGitHub(); err != nil {
				fmt.Fprintf(os.Stderr, "ws: GitHub inbox not updated: %s\n", err)
			} else {
				c = fresh
			}
		}
		gh <- c
	}()
	sessions, hs := liveSessions(w.sessionsDir), holders(w.root)
	c := <-gh
	rs := rows(w.root, loadProjects(w.root), sessions, <-jobs, hs, c, st, now)
	w.fill(rs)
	return rs, c, nil
}

// fill sets what each row wants from the user.
func (w world) fill(rs []row) {
	for i := range rs {
		w.fillMove(&rs[i])
		if rs[i].Move == "" {
			rs[i].Move = rs[i].Wave
		}
		rs[i].Move = wavePrefix(rs[i]) + rs[i].Move
	}
}

// views is every project with its pull requests and state.
func (w world) views(rs []row, c ghCache, now time.Time) []projectView {
	if s, ok := w.latest(now); ok {
		return s.Views
	}
	st, _ := loadState(w.statePath)
	return withLinks(projectViews(loadProjects(w.root), known(w.root, c), rs, st.Parked, now), shownLinks(w.root, st.Links))
}

// collectFast is collect without background jobs and moves, for completion
// and for the watcher, which run often.
func (w world) collectFast(now time.Time) ([]row, error) {
	if s, ok := w.latest(now); ok {
		return s.Rows, nil
	}
	c, _ := loadGitHub()
	return w.fast(now, loadProjects(w.root), c)
}

func (w world) fast(now time.Time, ps map[string]project, c ghCache) ([]row, error) {
	st, err := loadState(w.statePath)
	if err != nil {
		return nil, err
	}
	return rows(w.root, ps, liveSessions(w.sessionsDir), nil, holders(w.root), c, st, now), nil
}

func (w world) fillMove(r *row) {
	switch r.Kind {
	case "session":
		r.Move, r.LastText = w.sessionMove(r.SessionID, r.State)
		// What its transcript says it waits on, kept as such: the text
		// shown is given a prefix and other words later (stuck.go).
		switch {
		case strings.HasPrefix(r.Move, "Answer: "):
			r.Asks = "question"
		case r.Move == menuText:
			r.Asks = "menu"
		default:
			r.Asks = ""
		}
		// Its own words for what the user is to do come first.
		switch {
		case r.NextStep != "":
			r.Move = r.NextStep
		case r.Line != "":
			r.Move = r.Line
		}
	case "job":
		r.Move = jobNeeds(w.jobsDir, r.JobID)
	}
	if r.Move == "" {
		r.Move = r.Next
	}
	if r.Move == "" {
		r.Move = r.Task
	}
}

// sessionMove is moveText for a session's transcript. The watcher asks for
// every session every few seconds, so the answer is kept until the
// transcript changes.
func (w world) sessionMove(id, state string) (text, last string) {
	path := transcripts.get(id, time.Hour, func() string { return transcriptPath(w.projectsDir, id) })
	if path == "" {
		transcripts.forget(id) // not written yet: look again next time
		return moveText(nil, state), ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return moveText(nil, state), ""
	}
	stamp := fmt.Sprintf("%s %d %d", state, fi.ModTime().UnixNano(), fi.Size())
	moves.mu.Lock()
	defer moves.mu.Unlock()
	if m, ok := moves.m[path]; ok && m.stamp == stamp {
		return m.text, m.last
	}
	if moves.m == nil {
		moves.m = map[string]move{}
	}
	msgs := lastMessages(path, 512<<10)
	text = moveText(msgs, state)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && msgs[i].Text != "" {
			// Enough for a preview; the session has the rest.
			if last = msgs[i].Text; len(last) > 6000 {
				last = last[:6000]
			}
			break
		}
	}
	moves.m[path] = move{stamp, text, last} // one per transcript, replaced as it grows
	return text, last
}

type move struct{ stamp, text, last string }

var (
	transcripts memo[string]
	moves       struct {
		mu sync.Mutex
		m  map[string]move
	}
)

// findSession returns the session or background job row with this name,
// workspace or session name.
func (w world) findSession(name string) (row, error) {
	// The live state, not the watcher's snapshot: the session may have
	// started a second ago.
	c, _ := loadGitHub()
	rs, err := w.fast(time.Now(), loadProjects(w.root), c)
	if err != nil {
		return row{}, err
	}
	var found []row
	for _, r := range rs {
		if r.SessionID != "" && (r.Name() == name || r.Workspace == name || r.Session == name) {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return row{}, fmt.Errorf("no session named %q (see `ws`)", name)
	case 1:
		return found[0], nil
	}
	var names []string
	for _, r := range found {
		names = append(names, r.Session)
	}
	return row{}, fmt.Errorf("%q has %d sessions (%s); give the session name", name, len(found), strings.Join(names, ", "))
}

// workspaceOf returns the workspace name that path is inside, or "".
func workspaceOf(root, path string) string {
	// Sessions record the path as they saw it: via the ~/sandbox symlink or not.
	for _, r := range []string{root, resolve(root)} {
		if rel, err := filepath.Rel(r, path); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return strings.Split(rel, string(filepath.Separator))[0]
		}
	}
	return ""
}

func resolve(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return path
}

func currentWorkspace(root string) (string, error) {
	dir := os.Getenv("CDGO_WORKSPACE")
	if dir == "" {
		dir, _ = os.Getwd()
	}
	ws := workspaceOf(root, resolve(dir))
	if ws == "" {
		return "", fmt.Errorf("not inside a workspace under %s", root)
	}
	return filepath.Join(root, ws), nil
}

var reviewDir = regexp.MustCompile(`^(.+)-pr-(\d+)$`)

// reviewOf is the pull request a review workspace (<repo>-pr-<number>) is
// for, from where its clone came from, or "".
func reviewOf(dir string) string {
	m := reviewDir.FindStringSubmatch(filepath.Base(dir))
	if m == nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, m[1], ".git", "config"))
	if err != nil {
		return ""
	}
	u := regexp.MustCompile(`url = (?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([\w.-]+)/([\w.-]+?)(?:\.git)?\s`).FindStringSubmatch(string(b) + "\n")
	if u == nil {
		return ""
	}
	return u[1] + "/" + u[2] + "#" + m[2]
}

var reviews memo[string]

func describe(r *row, dir string) {
	r.ReviewOf = reviews.get(dir, time.Hour, func() string { return reviewOf(dir) })
	if b, err := os.ReadFile(filepath.Join(dir, "HANDOVER.md")); err == nil {
		r.Task, r.Next = parseHandover(string(b))
	}
	r.Branches = branches(dir)
}

// parseHandover reads the task from the first non-empty line and the next
// step from the first "Next:" line.
func parseHandover(s string) (task, next string) {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if task == "" && line != "" {
			task = strings.TrimSpace(strings.TrimLeft(line, "# "))
			task = strings.TrimPrefix(task, "Handover: ")
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Next:"); ok && next == "" {
			next = strings.TrimSpace(rest)
		}
	}
	return task, next
}

// setNext replaces the first "Next:" line of the HANDOVER.md at path, or
// adds one after the title. A missing file is created with name as its title.
func setNext(path, name, next string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		b = []byte("# " + name + "\n")
	} else if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	replaced := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Next:") {
			lines[i] = "Next: " + next
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines[:1], append([]string{"", "Next: " + next}, lines[1:]...)...)
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// branches lists the repo clones in a workspace that are off their default
// branch, as "repo:branch".
func branches(dir string) string {
	var out []string
	heads, _ := filepath.Glob(filepath.Join(dir, "*", ".git", "HEAD"))
	for _, h := range heads {
		b, err := os.ReadFile(h)
		if err != nil {
			continue
		}
		branch, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
		if !ok || branch == "main" || branch == "master" {
			continue
		}
		// Some repos default to a release branch; the clone records which.
		def, _ := os.ReadFile(filepath.Join(filepath.Dir(h), "refs", "remotes", "origin", "HEAD"))
		if strings.TrimSpace(string(def)) == "ref: refs/remotes/origin/"+branch {
			continue
		}
		out = append(out, filepath.Base(filepath.Dir(filepath.Dir(h)))+":"+branch)
	}
	return strings.Join(out, " ")
}

// lastTouched is the newest change time of the workspace directory, its
// HANDOVER.md and PROJECT.md, and the HEAD of each repo clone (which moves on checkout).
func lastTouched(dir string) time.Time {
	return touched.get(dir, 30*time.Second, func() time.Time { return readTouched(dir) })
}

var (
	touched memo[time.Time]
	drafted memo[bool]
	staged  memo[bool]
)

// memo keeps a value per key for a while. The watcher and the interactive
// list ask every few seconds for things that take hundreds of file reads
// across all workspaces and change rarely.
type memo[T any] struct {
	mu sync.Mutex
	m  map[string]memoed[T]
}

type memoed[T any] struct {
	at time.Time
	v  T
}

func (c *memo[T]) get(key string, ttl time.Duration, read func() T) T {
	c.mu.Lock()
	e, ok := c.m[key]
	c.mu.Unlock()
	if ok && time.Since(e.at) < ttl {
		return e.v
	}
	v := read()
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]memoed[T]{}
	}
	c.m[key] = memoed[T]{time.Now(), v}
	c.mu.Unlock()
	return v
}

func (c *memo[T]) forget(key string) {
	c.mu.Lock()
	delete(c.m, key)
	c.mu.Unlock()
}

func readTouched(dir string) time.Time {
	paths := []string{dir, filepath.Join(dir, "HANDOVER.md"), filepath.Join(dir, "PROJECT.md")}
	var last time.Time
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(last) {
			last = fi.ModTime()
		}
	}
	// ponytail: a workspace whose own files have not changed for two months
	// is taken as that old without looking at each clone, which is most of
	// the reading when there are a hundred workspaces. A checkout alone in
	// one that old goes unseen until something else there changes.
	if time.Since(last) > 60*24*time.Hour {
		return last
	}
	heads, _ := filepath.Glob(filepath.Join(dir, "*", ".git", "HEAD"))
	for _, p := range heads {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(last) {
			last = fi.ModTime()
		}
	}
	return last
}

// term reports whether f is a terminal.
func term(f *os.File) bool {
	var ws struct{ Row, Col, X, Y uint16 }
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	return errno == 0
}

// termSize returns the size of the terminal on stdout, or zeros.
func termSize() (cols, rows int) {
	var ws struct{ Row, Col, X, Y uint16 }
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdout.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws))); errno != 0 {
		return 0, 0
	}
	return int(ws.Col), int(ws.Row)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func short(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// quitKeyOff makes Ctrl+\ do nothing outside a session. It is the key that
// leaves a session (tmux.conf). Pressed once more after that, or before a
// session is on the screen, the terminal turns it into SIGQUIT for every
// process in front, which ends a Go program with a dump of all it was
// doing: the list and the command it ran were both gone. Only at a
// terminal: a service keeps the dump, which is how a hung one is read.
// What ws starts from here inherits it.
func quitKeyOff(atTerminal bool) {
	if atTerminal {
		signal.Ignore(syscall.SIGQUIT)
	}
}
