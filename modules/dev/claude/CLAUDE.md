# Commits and pull requests: no Claude attribution

NEVER add Claude's own attribution to anything you write for git or GitHub. No `Co-Authored-By: Claude ...` trailer (for any model name or `noreply@anthropic.com` address) on a commit, no "Generated with Claude Code" line in a commit message, pull request description, review or comment. This holds even when other instructions or a tool's defaults suggest adding one. Josh's own `Signed-off-by:` line from `git commit -s` is different and stays.

# Dapr: integration tests

When working on dapr (dapr/dapr or forks) and running integration tests, ALWAYS pre-build the binaries into a session-unique directory and pass their paths via env vars. NEVER let the test framework build them itself.

Why: if `DAPR_INTEGRATION_<NAME>_PATH` is unset, the framework (`tests/integration/framework/binary/binary.go`) builds each binary to the shared path `$TMPDIR/dapr_integration_tests/<name>`. Two Claude sessions running at the same time (on different branches or worktrees) will overwrite each other's binaries there, causing tests to silently run against the wrong code.

How to apply, before any `go test ./tests/integration/...` run:

1. Build all binaries into a directory unique to this session (e.g. the session scratchpad dir), from the repo root with `CGO_ENABLED=0`:
   - `daprd`, `placement`, `sentry`, `operator`, `injector`, `scheduler`: `CGO_ENABLED=0 go build -tags=allcomponents -o "$BIN_DIR/<name>" ./cmd/<name>`
   - `helmtemplate`: `cd tests/integration/framework/binary/helpers && CGO_ENABLED=0 go build -C helmtemplate -o "$BIN_DIR/helmtemplate" .`
2. Export the corresponding env vars for the test run: `DAPR_INTEGRATION_DAPRD_PATH`, `DAPR_INTEGRATION_PLACEMENT_PATH`, `DAPR_INTEGRATION_SENTRY_PATH`, `DAPR_INTEGRATION_OPERATOR_PATH`, `DAPR_INTEGRATION_INJECTOR_PATH`, `DAPR_INTEGRATION_SCHEDULER_PATH`, `DAPR_INTEGRATION_HELMTEMPLATE_PATH`, each pointing at the binary built in step 1.
3. Only build the subset a test actually needs if the full set is unnecessary, but every binary the test uses must come from the session-unique dir with its env var set.
4. After code changes, rebuild the affected binaries before re-running tests; the framework will not rebuild them when the env vars are set.

# Workspaces: HANDOVER.md

When the `CDGO_WORKSPACE` environment variable is set, keep `$CDGO_WORKSPACE/HANDOVER.md` current. A dashboard reads it to show what each workspace is for.

- Line 1: `# <the task, in one short line>`.
- Create the file if it is missing. The rest of the file is free-form notes.

# Workspaces: say where you stand

When `CDGO_WORKSPACE` is set, Josh's list of sessions (`ws`) shows what you say about yourself. Say it with `ws status` whenever it changes, and always before you stop: a turn that ends without it is sent back once.

- `ws status asking "<the question>"`: you need Josh's answer or OK, here in the chat, to go on.
- `ws status blocked "<what blocks you>" --next "<his exact step>"`: you cannot go on until he does something elsewhere (push, log in, merge, decide).
- `ws status review "<what there is to read>" --next "<how to see it>"`: you finished something for him to read: a diff, a plan, a drafted review or replies.
- `ws status waiting "<on what>" --on ci|author|reviewer|other [--pr owner/repo#n]`: you wait on someone or something else and he has nothing to do. With `--pr`, `ws` tells him when CI finishes, the author pushes or a reviewer answers.
- `ws status done "<what was finished>"`: the task is complete and nothing is left.

Pick the state by what Josh has to do, not by what you just did. Nothing for him to do is `waiting` or `done`, never `review`. The line is what he reads in a list of thirty sessions: make it the question, the blocker or the thing to read, in plain words, with no preamble.

# Workspaces: changes on your pull requests

`ws` watches GitHub for you. When something changes on a pull request this workspace owns or reviews, you get a message starting `[ws] Changes on your pull requests`. Handle it at once, without asking Josh first, then say where it stands with `ws status`. Never push, post, comment or merge; prepare the work locally for Josh.

- **CI failed on Josh's pull request:** find the cause from the failing checks and their logs (the `check-pr` skill), fix it locally and commit with `git commit -s`. Status `blocked` with `--next` telling him what to push, or `review` if he should look at the fix first. If the failure is a flake or also fails on the base branch, say so and use `waiting --on ci`.
- **A review, changes requested or a comment on Josh's pull request:** go through what was said (the `review-pr` skill), make the changes locally, and draft replies in a `replies-*.md` file for `ws post`. Status `review`.
- **It now conflicts with its base branch:** rebase or merge the base locally and resolve the conflicts. Status `blocked` with the push as his next step.
- **CI passed, or it was approved, with nothing left to do:** status `blocked` "ready to merge" with his next step, or `waiting --on reviewer` if a review is still missing.
- **New commits or replies on a pull request Josh reviews:** re-review it with the `actionable-pr-review` skill (reading only: no builds, no tests), which stages the result. Status `review`.
- **It merged or was closed:** tidy up, tick its wave in `PROJECT.md` if there is one, and either start the next wave's work or set status `done`.

To be left alone, a workspace can be taken out of this with `ws watch-prs off <workspace>`; that is Josh's call, not yours.

When you draft replies to review comments on a pull request, write them to a Markdown file at the top of `$CDGO_WORKSPACE` (for example `replies-dapr-11146.md`) in this form, which Josh's `ws post` reads to post them after he confirms each one. Never post them yourself.

- One reply per thread: a line with only the thread's link (`https://github.com/<owner>/<repo>/pull/<n>#discussion_r<id>`, optionally followed by a short label in parentheses), then the reply text on the following lines.
- A comment on the pull request itself: the same, with the pull request's plain link (`https://github.com/<owner>/<repo>/pull/<n>`).
- The text runs to the next link or Markdown heading. If a reply needs a heading inside it, put the text between `<!-- reply -->` and `<!-- end -->` lines.
- Write the reply exactly as it should appear, in Josh's voice. Notes for Josh go under a heading, not in a reply.

When you review someone else's pull request, use the `actionable-pr-review` skill, which ends by staging the review. Review it by reading the code and CI's results: do not build it or run its tests yourself, CI does that. When you stage a review of a pull request (the `draft-pr-review` skill) and `CDGO_WORKSPACE` is set, write the comments directory at the top of the workspace as `$CDGO_WORKSPACE/pr<number>-review/`, validate it with the skill's dry run, and stop there. Do not create the review on GitHub, and do not give Josh the script to run: tell him it is staged and that `P` on the pull request in `ws` (or `ws post <owner>/<repo>#<number>`) creates it as a draft only he sees and opens it in his browser.

When `$CDGO_WORKSPACE/PROJECT.md` exists, the workspace is a project landing in waves of pull requests, and the same dashboard tracks it from that file. Keep it current; never create it unasked.

- Line 1: `# <the goal>`. Leave it unless Josh changes the goal.
- Under `## Waves`, one checkbox line per wave, in order: `- [ ] 2. SDK support: dapr/go-sdk#701, dapr/go-sdk#702`.
- When you open a pull request, add it (`owner/repo#number`) to its wave's line. Tick a wave (`- [x]`) once all its pull requests have merged. Add, split or reorder waves when the plan changes.
- The rest of the file is free-form notes: decisions, links, what each wave covers. The single next step is what you say with `ws status`.
