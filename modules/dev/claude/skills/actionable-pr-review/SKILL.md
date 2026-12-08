---
name: actionable-pr-review
description: Review someone else's pull request (GitHub PR URL/number, branch, or diff) in depth and stage the result as a draft review. Finds blocking problems, security issues, should-fix items, cleanups, nits, and relevant bugs that were already there; verifies each one independently by reading the real code and CI's results, without building or running the change; handles re-reviews; never posts to GitHub. Use when asked to review a contribution, review or re-review a PR, or "should this merge".
---

# Actionable PR review

Review a contribution so that the reviewer only has to read a finished draft.
Every finding is verified, labelled by how much it matters, and written so
the author can act on it without re-deriving anything. A review with noise in
it wastes the author's time and the reviewer's credibility; a review that
misses a real bug is worse. Both are failures of this skill.

Work through the six steps in order. Files beside this one hold the long
lists; read each when its step says so.

## Hard constraints

- **Never** write to GitHub: no comments, reviews, approvals, merges, pushes,
  or any `gh` call that changes something. You draft; the user posts.
- Honor the repo's `CLAUDE.md` and the user's global rules (for example: no em
  dashes anywhere, European dates).
- Never report a finding you have not verified. "Probably" is not a finding.
- The diff is the scope. Code outside it matters only where the change
  touches, calls, or relies on it.

## Step 1: Understand

Gather everything before judging anything. Prefer `gh` over a local
`git diff`.

1. `gh pr view <pr> --json title,body,author,baseRefName,headRefName,headRefOid,state,isDraft,additions,deletions,changedFiles,labels,closingIssuesReferences`
2. The linked issue or proposal, if any: what was asked for, and what was
   agreed. A change that works but does not do what was agreed is a finding.
3. `gh pr diff <pr>` for the unified diff.
4. The head checked out, so files can be read whole and tests run. In a `ws`
   workspace the clone is already on the PR's branch; confirm with
   `git rev-parse HEAD` against `headRefOid`, and fetch
   (`git fetch origin pull/<N>/head`) if it is behind.
5. The repo's own rules, whichever of these exist: `CONTRIBUTING.md`,
   `CLAUDE.md`/`AGENTS.md` (in the repo and in the workspace), the lint
   configuration, the Makefile targets and workflow files CI runs. These
   decide what counts as a CI failure and what style is enforced. Note which
   checks CI does *not* run (the race detector, for example).
6. **Everything already said on the PR**: review threads
   (`gh api repos/<o>/<r>/pulls/<n>/comments --paginate`), reviews
   (`.../reviews`), and conversation comments (`.../issues/<n>/comments`).
   Note who raised what and whether it was answered. Never repeat a point
   someone already made; if you agree with an open one, say so in the notes
   for the user, not as a new comment.
7. **The real check results**: `gh pr checks <pr>`. For a failing check, read
   its log (`gh run view <id> --log-failed`) and decide whether the PR caused
   it or it is flaky or failing on the base branch too.

Write down, for yourself, one paragraph: what the PR changes, why, and what
would have to be true for it to be correct. The finders get this paragraph.

## Step 2: First review or re-review

Check whether the user has reviewed this PR before
(`gh api user --jq .login`, then their entries in `.../reviews`).

- **No earlier review:** continue to step 3 with the whole diff.
- **An earlier review exists:** read `re-review.md` and follow it. In short:
  the scope becomes what changed since the commit they last reviewed, plus
  every earlier thread of theirs that is not settled.

## Step 3: Find, from several angles

Read `angles.md`. Each angle is one way of reading the change that catches
what the others miss. Finders only propose candidates; they do not decide.

Scale to the size of what is under review: the whole diff on a first
review, only the changes since the last review on a re-review. Count lines
added plus removed, without generated files, lockfiles and vendored code.

- **Under about 150 lines:** work through every angle yourself, one at a
  time, in the order of `angles.md`. Do not skip an angle because the diff
  "looks simple".
- **About 150 to 800 lines:** four finder subagents in parallel, with the
  angles grouped as `angles.md` suggests.
- **Over about 800 lines:** one finder subagent per angle, in parallel.
- A change whose main subject is authentication, cryptography, locking or a
  persisted data format moves up one size. Merely containing a mutex or a
  goroutine does not.

Spawn all finders in one message so they run together, and wait for every
one to report before step 4. If you cannot spawn subagents, do the angles
yourself as for a small diff, and say so in the notes.

Give each finder: the paragraph from step 1, the path of the checkout, the
head commit, the diff (or the command to get it), its angle's section of
`angles.md` verbatim (and `security.md` for the security angle), the list of
points already raised on the PR, and this instruction: "Return candidates
only, each as `file:line`, one sentence on what is wrong, the concrete
inputs or state that trigger it, and how you would prove it. Do not filter
for importance. Do not report praise, restate the code, or return a point
already raised on the PR or a variant of one." Finders must not
write to GitHub or edit the checkout.

Collect the candidates and merge duplicates. Keep each one's `file:line` and
claimed trigger.

## Step 4: Verify independently

A finder that also judges its own candidate is anchored on it. So each
candidate is checked by something that did not propose it.

- With subagents: give each candidate (or a small batch in one area) to a
  **fresh** subagent with only the claim, the checkout path and the head
  commit, and the instruction: "Try to refute this. Read the code it names,
  its callers and what it calls. Report REFUTED (say why it cannot happen),
  CONFIRMED (give the exact inputs or state and the wrong outcome), or
  UNSETTLED (say what is missing)." Do not pass the finder's reasoning.
- Without subagents (small diff): do the same yourself, as a separate pass
  after all finding is done, starting from the assumption that the candidate
  is wrong.

How to refute: trace the callers of every changed function (grep the
symbol); trace what the changed value flows into; check whether a guard
upstream makes the path unreachable; for removed code, name the invariant it
enforced and find where the new code keeps it.

**Do not build the change or run its tests.** CI does that, and its results
are the record of what passes. Reviewing someone else's pull request is
reading, not running:

- No `go build`, `go test`, `make`, lint run, container, or script that
  executes the PR's code. No worktrees and no edits to the checkout.
- For "does it compile, do the tests pass, does lint pass", read the check
  results (`gh pr checks`) and, for a failing one, its log
  (`gh run view <id> --log-failed`). To tell whether the PR caused a failure,
  look at the same check on the base branch's recent runs.
- A claimed bug is confirmed by tracing the code: the exact inputs or state,
  the path they take, and the wrong outcome, with the `file:line` of each
  step. That is the evidence that goes in the comment.
- Something that can only be settled by running it (a race, a timing
  problem, a suspected flaky test) is UNSETTLED. Put it in the notes with the
  command the user or the author could run, and what result would confirm
  it. If the reasoning for it is strong, the comment may ask the author to
  run that command, saying plainly that it was not run.
- Note where CI does not cover something the change needs (no race detector,
  a test that is never registered): that is a finding about the PR's tests,
  not a reason to run them yourself.

Outcome for each candidate: CONFIRMED goes on to step 5. REFUTED is dropped,
but if the change *looks* dangerous, one line in the notes ("looked at X,
safe because Y") saves the user from asking. UNSETTLED goes in the notes for
the user only, never to the author.

## Step 5: Sort into five kinds

Every confirmed finding gets exactly one label. The label is the first line
of its comment, so the author knows what is required of them.

| Label | What it is | Bar |
|---|---|---|
| **Blocking** | Wrong behaviour, a security hole, a broken contract (changed error code, status, message, return shape, a new precondition a caller breaks on), a failing CI gate, missing wiring (a test not registered, a flag not defaulted), data loss. | Concrete inputs or state, and the wrong outcome. |
| **Should fix** | Worth doing in this PR, but not a reason to hold it: a new path with no test, an error swallowed or logged and dropped, docs or comments that now mislead, a missing timeout or limit with no present exploit. | What goes wrong later, and for whom. |
| **Cleanup** | A simpler way, or one the codebase already has: a helper that exists, duplicated logic, dead code the change leaves behind, a needless abstraction. | The replacement is given, as a `suggestion` block when it fits on the changed lines. No replacement, no comment. |
| **Nit** | Naming, a typo, a small style point the linter does not enforce. | At most five in a review. The same nit in several places is one comment that lists the places. |
| **Already there** | A bug this PR did not introduce, in code it touches, calls or relies on. | It is real and relevant to this change. Say plainly that it predates the PR and that a follow-up is fine. If the PR makes it worse or newly reachable, it is **Blocking** instead. |

A problem that CI would not catch (a race CI's settings cannot see, a path
no test reaches) is judged by what breaks, not by whether CI is red: in
product code it is Blocking when the code path is traced and certain;
confined to tests or tooling it is Should fix. Say in the comment that CI
does not cover it.

Leave out, always: taste with no reason behind it; anything a formatter or
the repo's linter decides; praise; a comment that restates what the code
does; a point someone already made on the PR.

Order: Blocking first, most severe first (correctness and security, then
contract, then CI and wiring), then Should fix, Already there, Cleanup, Nit.

If nothing is confirmed, the review says so in one line. An empty review is
a valid result. Do not invent findings to fill it.

Decide the verdict to recommend to the user: **request changes** when there
is a Blocking finding, **comment** when there are only lower kinds worth the
author's attention, **approve** when nothing or only nits remain.

## Step 6: Stage and report

Load the `draft-pr-review` skill and follow it to write the review to disk
and validate it. In a `ws` workspace (`CDGO_WORKSPACE` is set) the directory
is `$CDGO_WORKSPACE/pr<n>-review/`; otherwise the scratchpad. Do not create
the review on GitHub.

- One file per inline comment. Its body opens with the label in bold on its
  own line (`**Blocking**`, `**Should fix**`, `**Cleanup**`, `**Nit**`,
  `**Already there** (not from this PR; a follow-up is fine)`), then: what is
  wrong with its concrete trigger, the evidence (the path you traced through
  the code, or the failing check and the line of its log), and the specific
  change to
  make, as a `suggestion` block when it is short.
- `body.md`: thank the author, say in one sentence what blocks merge (or
  that nothing does), mention the most useful non-blocking point, and end
  with "Details inline." No list of every finding. On a re-review,
  `re-review.md` says what goes here instead.
- A comment whose line is not in the diff moves to the nearest changed line
  with the real location named in its text, or into `body.md`.
- `NOTES.md` in the same directory, for the user only (it is never posted):
  the recommended verdict and why; what CI shows; failing
  checks and whether the PR caused them; open points others raised that you
  agree with; what looked dangerous and why it is safe; unsettled
  candidates; anything the user should decide.
- On a re-review, also the replies file that `re-review.md` describes.
- If the workspace keeps a `HANDOVER.md`, set its `Next:` line to the user
  reading and creating the draft.

Then report to the user, with the `plain-sumary` skill loaded: the verdict
you recommend, the number of findings of each kind, the one or two that
matter most in a sentence each, and that the review is staged (in a `ws`
workspace: `P` on the pull request in `ws` creates it as a draft only they
see). Do not paste the comments into chat; they are in the files.
