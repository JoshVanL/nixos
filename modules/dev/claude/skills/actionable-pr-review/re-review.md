# Re-review

The user has reviewed this pull request before. The author has since pushed
commits, replied, or both. A re-review answers three questions: were the
earlier points dealt with, did the new changes break anything, and can it
merge now. It does not start over.

## 1. Find where the last review stood

- The user's reviews: `gh api repos/<o>/<r>/pulls/<n>/reviews --paginate`,
  theirs by login, newest submitted one. Its `commit_id` is the commit they
  last reviewed. Ignore a review in state `PENDING`: that is an unsent
  draft, and its comments are not visible to the author. Tell the user it
  exists.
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

## 4. Review the new changes

Run steps 3 to 5 of the skill with the scope narrowed to what changed since
the last review, plus anything it touches. Do not raise, as new, something
that was in the code the user already reviewed and did not comment on,
unless it is Blocking: a point missed the first time and raised on round two
costs the author a round, so it must be worth it. Say in its comment that it
was missed earlier.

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
- **`body.md`** says, in two or three sentences, what was dealt with since
  the last review and what is still open. With nothing open: a short
  approval note.
- **`NOTES.md`** gets a table of every earlier thread with its link, its
  state from section 3, and one line of evidence, then the usual notes.

The recommended verdict: **approve** when every earlier Blocking point is
fixed and nothing new blocks; **request changes** when one still stands or
a new one appeared; **comment** otherwise.
