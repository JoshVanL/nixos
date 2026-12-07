# Re-review

The user has reviewed this pull request before. The author has since pushed
commits, replied, or both. A re-review answers three questions: were the
earlier points dealt with, did the new changes break anything, and can it
merge now. It does not start over.

## 1. Find where the last review stood

- The user's reviews: `gh api repos/<o>/<r>/pulls/<n>/reviews --paginate`,
  theirs by login. The commit they last reviewed is the `commit_id` of
  their newest submitted review that looked at the code: one with inline
  comments, or failing that, the newest one whose commit is not the current
  head. A later review with only a body (a note about sign-off, a question)
  does not move that point, even though it sits on a newer commit. If every
  review of theirs is on the current head, nothing has changed since: settle
  the threads (section 3) and skip section 4.
- Ignore a review in state `PENDING`: that is an unsent draft, and its
  comments are not visible to the author. Tell the user it exists.
- Note any review of theirs in state `CHANGES_REQUESTED` that was not
  dismissed or followed by an approval: that request still stands.
- Their threads: `gh api repos/<o>/<r>/pulls/<n>/comments --paginate`.
  A thread is a comment with no `in_reply_to_id` plus its replies. Whether a
  thread is resolved is only in GraphQL
  (`pullRequest.reviewThreads { isResolved, isOutdated, comments }`).

## 2. What changed since

- `git diff <last reviewed commit>..<head>` when the branch was only added
  to. If it was rebased or force-pushed, that range is noise: compare the
  two versions of the PR's own diff instead
  (`git range-diff <base>..<last reviewed> <base>..<head>`), or diff the
  two PR diffs.
- If the last reviewed commit is no longer reachable, say so in the notes
  and review the changed files against the threads by hand.

## 3. Settle each earlier thread

For every thread the user opened, decide one of:

- **Fixed:** the code now does what was asked. Check the fix itself is
  right; a fix that introduces a new problem is a new finding.
- **Answered:** the author replied without changing code. Judge the reply
  on its merits against the code. If they are right, say so. If not, the
  point stands, with what their reply misses.
- **Partly done:** name what remains.
- **Not addressed:** no change and no reply.
- **Overtaken:** the code it was about is gone.

Do this from the code, not from the author's "done" or a resolved mark.

What is left of an earlier point (partly done, or answered wrongly) goes in
a reply on its own thread, never in a new inline comment: the history stays
in one place.

## 4. Review the new changes

Run steps 3 to 5 of the skill with the scope narrowed to what changed since
the last review, plus anything it touches.

Something in the PR's own diff that the user already reviewed and did not
comment on is raised now only if it is Blocking: a point missed the first
time costs the author a round, so it must be worth it. Say in its comment
that it was missed earlier.

A bug that predates the PR ("Already there") is raised on a re-review only
when the new changes touch or rely on it. Otherwise it goes in the notes.

## 5. Write the outputs

In addition to the staged review (new inline comments, if any, and
`body.md`):

- **Replies to earlier threads**, in a Markdown file at the top of the
  workspace named `replies-<repo>-<n>.md`, in the form `ws post` reads: a
  line with only the thread's link
  (`https://github.com/<o>/<r>/pull/<n>#discussion_r<id>`, optionally a
  short label in parentheses after it), then the reply text on the lines
  below, running to the next link or heading. Write a reply only where one
  is needed: a point that still stands, a partly done one, or an answer to
  the author's question. A thread that is simply fixed needs no reply; list
  it in the notes so the user can resolve it.
- **`body.md`** replaces the first-review summary: two or three sentences
  on what was dealt with since the last review and what is still open. An
  earlier request that still stands is named as still standing, not raised
  again. With nothing open: a short approval note.
- **`NOTES.md`** gets a table of every earlier thread with its link, its
  state from section 3, and one line of evidence, then the usual notes.

The recommended verdict: **approve** when every earlier Blocking point is
fixed and nothing new blocks; **request changes** when one still stands or
a new one appeared; **comment** otherwise. When an earlier
changes-requested review of the user's still stands and its reason is not
fixed, the PR is already blocked by it: recommend **comment** for this
round so the request is not duplicated, and say in the notes and in
`body.md` that the earlier request remains.
