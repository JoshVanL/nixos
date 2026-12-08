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
- A line starting `Next: ` with the single next step, and who it waits on (e.g. `Next: Josh to post the review on dapr/dapr#1234`).
- Update the `Next:` line whenever the next step changes, and before you stop to wait for input. Create the file if it is missing. The rest of the file is free-form notes.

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
- The rest of the file is free-form notes: decisions, links, what each wave covers. HANDOVER.md still holds the single next step.
