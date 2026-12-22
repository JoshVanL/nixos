package main

import (
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A project's session is its manager: it sees and directs the project's
// tasks, the other workspaces that work on the project's pull requests or
// that it started. The control session talks to the manager, and the
// manager to its tasks:
//
//	control <-> manager (the project's workspace) <-> tasks
//
// The manager reaches ws through a door, as the control session does
// (door.go), with a list of its own: only its tasks, and nothing that
// stops a session or changes what the user's list remembers. Posting and
// pushing stay the user's, so no task of any manager reaches GitHub.

// fromProjectEnv names the project whose door a ws command came through.
// The door sets it on the host; a sandbox only hands over arguments.
const fromProjectEnv = "WS_FROM_PROJECT"

// viaDoorEnv marks a command a session ran through a door, whichever
// door: what is the user's alone is refused there, whatever the door let
// through.
const viaDoorEnv = "WS_VIA_DOOR"

// fromSession reports whether this ws was run by a session and not by the
// user: in a sandbox, or on the host through a door.
func fromSession() bool {
	return os.Getenv(viaDoorEnv) != "" || os.Getenv(fromProjectEnv) != "" || os.Getenv("WS_DOOR") != "" || os.Getenv("CDGO_SANDBOX") != ""
}

// managerPrefix marks what a manager typed into a task, which would
// otherwise read as the user's own words.
func managerPrefix(project string) string {
	return "[ws] From your project's manager (" + project + "): "
}

// tasksOf lists the workspaces that are tasks of a project: the workspace
// of each pull request its waves name, and those recorded as its own.
func tasksOf(root string, p project, st state) []string {
	// Only of a project the user made a manager: what a session writes in
	// a PROJECT.md of its own gives it nobody to direct.
	if !st.Managers[p.Name] {
		return nil
	}
	var out []string
	add := func(ws string) {
		// A project is its own manager, never a task of another.
		if ws != "" && ws != p.Name && exists(root, ws) && !exists(root, filepath.Join(ws, "PROJECT.md")) && !slices.Contains(out, ws) {
			out = append(out, ws)
		}
	}
	for _, w := range p.Waves {
		for _, pr := range w.PRs {
			add(prWorkspace(root, ghItem{PR: pr}, nil))
		}
	}
	for _, ws := range slices.Sorted(maps.Keys(st.Tasks)) {
		if st.Tasks[ws] == p.Name {
			add(ws)
		}
	}
	return out
}

// managerOf returns the project a workspace is a task of, or "". A project
// is never a task.
func managerOf(root, ws string, ps map[string]project, st state) string {
	ws = strings.TrimRight(ws, "/")
	if _, is := ps[ws]; is || ws == "" {
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		if slices.Contains(tasksOf(root, ps[name], st), ws) {
			return name
		}
	}
	return ""
}

// names is the pull request a project's wave names, as the wave spells it.
func (p project) names(pr string) (string, bool) {
	for _, w := range p.Waves {
		for _, have := range w.PRs {
			if strings.EqualFold(have, pr) {
				return have, true
			}
		}
	}
	return "", false
}

// doorTarget is what a door command is aimed at: the argument right after
// the command. Only there: a name further on could be a flag's value, or
// hidden behind "--", and the door would judge the wrong word.
func doorTarget(args []string) string {
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		return ""
	}
	return strings.TrimRight(args[1], "/")
}

// listOnly reports whether a command that starts with a flag is the list
// with those flags and nothing more. A word after them would be run as a
// command of its own, with the flags as its.
func listOnly(args, flags []string) bool {
	return !slices.ContainsFunc(args, func(a string) bool { return !slices.Contains(flags, a) })
}

// projectDoorAllows is the door of a project's manager: the list of its
// own project, its tasks to read and to direct, and its pull requests.
func projectDoorAllows(w world, name string) func([]string) (bool, string) {
	return func(args []string) (bool, string) {
		first := ""
		if len(args) > 0 {
			first = args[0]
		}
		no := func(why string) (bool, string) { return false, why }
		ps := readProjects(w.root) // not the cached ones: PROJECT.md may have just changed
		p, ok := ps[name]
		if !ok {
			return no(name + " is no project any more: it has no PROJECT.md")
		}
		st, _ := loadState(w.statePath)
		if !st.Managers[name] {
			return no(name + " is not a manager: ws project manage " + name + ", in the user's own shell, makes it one")
		}
		target := ""
		if first != "" {
			target = doorTarget(args)
		}
		// By its record or by its name: a name ws verify would give is
		// not the manager's to make a workspace of.
		verifier := func(ws string) bool {
			return st.Verifies[ws].Task != "" || strings.HasSuffix(ws, verifySuffix)
		}
		// A design's second reader is made, started and spoken to by ws
		// alone: its name is no task's, for any project that has a
		// design, before it exists as much as after.
		reader := func(ws string) bool { return wsMadeName(st, ws) }
		task := func() (bool, string) {
			switch {
			case target == "":
				return no("ws " + first + " needs the name of one of your tasks right after it: ws --json lists them")
			case slices.Contains(tasksOf(w.root, p, st), target):
				return true, ""
			}
			return no(fmt.Sprintf("%s is not a task of %s: a manager reaches only its own tasks", target, name))
		}
		if strings.HasPrefix(first, "-") {
			if listOnly(args, []string{"--json", "-1", "-w", "-a"}) {
				return true, ""
			}
			return no("after the list's options comes nothing else: ws --json")
		}
		switch first {
		case "", "help":
			return true, ""
		case "project":
			if target != name || !listOnly(args[2:], []string{"--json"}) {
				return no("a manager sees its own project: ws project " + name)
			}
			return true, ""
		case "next", "send":
			// A verifier is spoken to by ws verify alone: what it is
			// told must not be its manager's to choose.
			if reader(target) {
				return no(target + " is a session ws starts by itself (a design's second reader, a wave's tests): ws alone speaks to it, and tells you what it finds")
			}
			if verifier(target) {
				return no(target + " is a verifier: ws verify <task> asks it, and ws log shows what it found")
			}
			return task()
		case "found":
			if !listOnly(args[1:], []string{"--json"}) {
				return no(foundOnlyLists)
			}
			return true, ""
		case "ref":
			// What the project or one of its tasks is linked to, and
			// nothing it names itself.
			if _, err := intakeNumber(target); len(args) != 2 || err == nil {
				return no("ws ref takes the project's name or one of its tasks: ws ref " + name)
			}
			if target == name {
				return true, ""
			}
			return task()
		case "accept":
			// A task's work taken into the project (shared.go): its own
			// tasks' only, and never a session ws started by itself.
			if reader(target) || verifier(target) {
				return no(target + " is not a task whose work is accepted")
			}
			return task()
		case "wave":
			// The tests of one of its own waves.
			if target != name || len(args) != 3 {
				return no("ws wave " + name + " <the wave's number>")
			}
			return true, ""
		case "log", "peek", "verify":
			return task()
		// A pull request a wave names is work the user asked for: its
		// review or preparation is not held to the project's limits,
		// which are on what a manager takes on by itself (ws start).
		case "view", "diff", "review", "prep":
			pr, isPR := prKey(target)
			if _, named := p.names(pr); !isPR || !named {
				return no(fmt.Sprintf("%s is not a pull request of %s: name it in a wave of PROJECT.md first", target, name))
			}
			return true, ""
		case "start":
			switch {
			case reader(target):
				return no(target + " is the name of a session ws starts by itself (a design's second reader, a wave's tests): it tells you what that finds")
			case verifier(target):
				return no(target + " is a verifier's name: ws verify <task> starts one")
			case target == "" || target != filepath.Base(target) || strings.HasPrefix(target, "."):
				return no("ws start needs a plain workspace name for the task")
			case hostHolder(target) || ps[target].Name != "":
				return no(target + " is not a task: it is a session of its own")
			case !exists(w.root, target): // a new task, which ws records as this project's
				// Not while more of the project waits on the user than
				// they get through, or past its tokens for the day
				// (limits.go).
				if why := newTaskGate(w, name, st); why != "" {
					return no(why)
				}
				return true, ""
			}
			return task()
		}
		return no(fmt.Sprintf("ws %s is not available to a project's manager: it is the user's, in their own shell", first))
	}
}

// onlyProject keeps the rows of one project: its own, its pull requests
// and its tasks.
func onlyProject(rs []row, name string, tasks []string) []row {
	return slices.DeleteFunc(slices.Clone(rs), func(r row) bool {
		return r.Project != name && r.Parent != name && r.Workspace != name && !slices.Contains(tasks, r.Workspace)
	})
}

// openDoor serves a door at sock until closed. Commands that pass allows
// run as self on the host, with env added to theirs.
func openDoor(sock string, allows func([]string) (bool, string), env []string) (func(), error) {
	self, err := exec.LookPath("ws")
	if err != nil {
		self, err = os.Executable()
	}
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return nil, err
	}
	_ = os.Remove(sock) // left by a sandbox that was killed
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	go serveDoor(l, self, allows, env)
	return func() { l.Close(); os.Remove(sock) }, nil
}

// projectDoorPath is where the door of a project's manager is.
func projectDoorPath(dir string) string {
	return filepath.Join(runDir(), "doors", filepath.Base(dir)+".sock")
}

// setManagers records projects as managers, or no longer.
func setManagers(w world, names []string, on bool) error {
	return verifyLocked(w.statePath, func() error { return setManagersHeld(w, names, on) })
}

// setManagersHeld is setManagers with the state's lock held.
func setManagersHeld(w world, names []string, on bool) error {
	ps := readProjects(w.root)
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	if st.Managers == nil {
		st.Managers = map[string]bool{}
	}
	for _, name := range names {
		name = strings.TrimRight(name, "/")
		if _, ok := ps[name]; !ok && on {
			return fmt.Errorf("%s is not a project: ws project new %s '<goal>' makes it one", name, name)
		}
		if on && !st.Managers[name] {
			// Its door opens when its sandbox starts: ws watch restarts a
			// running one for it once it is idle, as for new instructions.
			fmt.Fprintf(os.Stderr, "%s is a manager. A session running there gets its door at its next start: ws restarts it by itself once it is idle (ws reload %s does it now).\n", name, name)
		}
		if on {
			st.Managers[name] = true
		} else {
			delete(st.Managers, name)
		}
	}
	return st.save(w.statePath)
}

// setTasks records workspaces as tasks of a project, or takes them out.
func setTasks(w world, name string, workspaces []string, add bool) error {
	return verifyLocked(w.statePath, func() error { return setTasksHeld(w, name, workspaces, add) })
}

// setTasksHeld is setTasks with the state's lock held.
func setTasksHeld(w world, name string, workspaces []string, add bool) error {
	name = strings.TrimRight(name, "/")
	ps := readProjects(w.root)
	// Taking a task out works for a project that is gone, too.
	if _, ok := ps[name]; !ok && add {
		return fmt.Errorf("%s is not a project: ws project new %s '<goal>' makes it one", name, name)
	}
	st, err := loadState(w.statePath)
	if err != nil {
		return err
	}
	if st.Managers == nil {
		st.Managers = map[string]bool{}
	}
	if st.Tasks == nil {
		st.Tasks = map[string]string{}
	}
	for _, ws := range workspaces {
		ws = strings.TrimRight(ws, "/")
		switch {
		case !add:
			if st.Tasks[ws] == name {
				delete(st.TaskDirs, ws)
				delete(st.Tasks, ws)
			}
			continue
		case !exists(w.root, ws) || ws != filepath.Base(ws):
			return fmt.Errorf("no workspace named %q", ws)
		case ps[ws].Name != "":
			return fmt.Errorf("%s is a project itself, and cannot be a task of another", ws)
		// Of a project that still exists: what one that is gone left
		// behind is free.
		case st.Tasks[ws] != "" && st.Tasks[ws] != name && (ps[st.Tasks[ws]].Name != "" || st.phaseOf(st.Tasks[ws]) == phaseDesign):
			return fmt.Errorf("%s is already a task of %s: ws project drop %s %s first", ws, st.Tasks[ws], st.Tasks[ws], ws)
		}
		if st.TaskDirs == nil {
			st.TaskDirs = map[string]string{}
		}
		st.TaskDirs[ws] = dirID(filepath.Join(w.root, ws))
		st.Tasks[ws] = name
		st.Managers[name] = true // given tasks by the user: a manager
	}
	return st.save(w.statePath)
}

// pullRef finds the pull requests a text names: "#123" or ".../pull/123".
var pullRef = regexp.MustCompile(`(?:/pull/|#)([0-9]+)\b`)

// managerOfPR is the project whose manager hands out the work on a pull
// request: one that names it in a wave and has tasks. One that does all
// its work in its own workspace is reached as any session is.
func managerOfPR(root, pr string, ps map[string]project, st state) string {
	for _, name := range slices.Sorted(maps.Keys(ps)) {
		if _, named := ps[name].names(pr); named && len(tasksOf(root, ps[name], st)) > 0 {
			return name
		}
	}
	return ""
}

// controlDoorAllows is the control session's door: what it may run at all
// (doorAllows), less directing a project's tasks or pull requests, which
// goes through the project's manager.
func controlDoorAllows(w world) func([]string) (bool, string) {
	return func(args []string) (bool, string) {
		if ok, why := doorAllows(args); !ok {
			return ok, why
		}
		// A project whose design is not agreed to keeps its tasks and its
		// manager: taking either away would let work past the user's yes.
		if len(args) > 2 && args[0] == "project" && (args[1] == "drop" || args[1] == "manage") {
			st, err := loadState(w.statePath)
			if err != nil || slices.ContainsFunc(args[2:], func(a string) bool { return st.phaseOf(strings.TrimRight(a, "/")) == phaseDesign }) {
				return false, "ws project " + args[1] + " on a project in its design phase is the user's, in their own shell"
			}
		}
		if len(args) == 0 || !slices.Contains([]string{"send", "next", "start", "review", "prep"}, args[0]) {
			return true, ""
		}
		target := doorTarget(args)
		// A session started on several pull requests is a project being
		// made by hand, with no manager and no tasks: make it one.
		if ps := readProjects(w.root); args[0] == "start" && target != "" && ps[target].Name == "" {
			seen := map[string]bool{}
			for _, m := range pullRef.FindAllStringSubmatch(strings.Join(args[1:], " "), -1) {
				seen[m[1]] = true
			}
			if len(seen) > 1 {
				return false, fmt.Sprintf("several pull requests that belong together are a project, whose manager gives each to a task: ws project new %s '<the goal>' --pr <owner/repo#n> --pr ... then ws start %s -p '<what is wanted>'", target, target)
			}
		}
		if target == "" {
			return false, "ws " + args[0] + " needs the name right after it, before any option: ws " + args[0] + " <name> ..."
		}
		ps := readProjects(w.root)
		// A verifier is spoken to by ws verify alone, whoever asks: what
		// it is told must not be chosen by a session that reads what
		// other sessions write.
		if vst, _ := loadState(w.statePath); slices.Contains([]string{"send", "next", "start"}, args[0]) && wsMadeName(vst, target) {
			return false, target + " is the name of a session ws starts by itself for a project (a design's second reader, a wave's tests)"
		} else if slices.Contains([]string{"send", "next", "start"}, args[0]) && (vst.Verifies[target].Task != "" || strings.HasSuffix(target, verifySuffix)) {
			return false, target + " is a verifier: ws verify <task> asks it, and ws log shows what it found"
		}
		st, _ := loadState(w.statePath)
		manager := managerOf(w.root, target, ps, st)
		if pr, isPR := prKey(target); isPR && manager == "" {
			manager = managerOfPR(w.root, pr, ps, st)
		}
		if manager == "" {
			return true, ""
		}
		return false, fmt.Sprintf("%s belongs to the project %s: hand it to its manager, which directs its tasks: ws send %s '...' (ws start %s if it has no session)", target, manager, manager, manager)
	}
}
