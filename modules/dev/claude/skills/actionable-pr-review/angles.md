# Review angles

Each angle is a different way of reading the same change. A finder takes one
angle and reports candidates only: `file:line`, what is wrong, the concrete
trigger, and how to prove it. Importance is decided later.

When four finders are used, group them: (1 + 2), (3 + 4), (5 + 6), (7 + 8).

## 1. Line by line

Read every changed line as if it were wrong.

- Off-by-one, inverted condition, wrong operator, wrong variable (a copy of
  the line above with one name not changed).
- Nil, empty, zero, negative, very large, duplicate, and Unicode inputs.
- Integer overflow and truncation in conversions; time zone and clock
  assumptions; map iteration order relied on.
- Every error return: checked, wrapped with context, and not replaced by a
  less specific one. Every early return: does it skip cleanup below it?
- Shadowed variables (`:=` inside a block hiding the outer `err`).
- Loop variables captured by a closure or goroutine.
- Defaults: what happens when the new field or flag is absent?

## 2. Removed and replaced behaviour

Deleted lines are where silent regressions hide.

- For each removed check, branch, lock, retry, log or metric: name the
  invariant it enforced, then find where the new code still enforces it.
- **Refactor parity.** Does the new path give byte-identical observable
  behaviour? Compare old and new: message text, status and error codes,
  error reason strings, ordering, defaults. A difference a client keys on
  is a finding.
- After an import is added or removed, is it actually used, or still needed?
  Grep the file. Unused import and undefined symbol both break the build.
- Does a kept type assertion or `errors.As` still match the type the new
  code produces?
- Renames: every reference updated, including strings, docs, config keys,
  metrics names and tests?

## 3. Callers and contracts across files

The diff shows the change, not who depends on it.

- For every changed function, type, field, constant or config key: grep its
  users. Does each one handle the new return value, error, precondition or
  nil?
- Interface changes: every implementation updated, including mocks and
  fakes in tests?
- Changed serialized shapes (JSON, protobuf, stored state, wire formats):
  can old data still be read, and can an old reader cope with new data?
- A function that has no callers: say so. It changes how much the finding
  matters.
- Does the change do the same thing in one place that already exists
  elsewhere, slightly differently? (Candidate for Cleanup, or for a bug in
  one of the two.)

## 4. Concurrency, lifecycle and failure

- Shared state reached from more than one goroutine or thread: what guards
  it? Is the lock held across a blocking call, or released too early?
- Lock ordering against existing code paths; double unlock; a `defer` in a
  loop.
- Goroutines and tasks: what stops them? Do they leak on error, timeout or
  shutdown? Is a channel closed twice, or never drained?
- Context: passed through, respected, and not stored? Is a cancelled
  context used for cleanup that must still run?
- Resources: every open, lock, subscribe and start has its close on every
  path, including the error paths.
- Startup and shutdown order; restart and crash in the middle of the new
  operation; retry and duplicate delivery; partial failure of a batch.
- Timeouts and backoff: present, bounded, and not zero by default.

## 5. Security

Read `security.md` and walk its whole list against the change.

## 6. Tests and CI

- Does each new behaviour and each fixed bug have a test that would fail
  without the change? Would the test still pass if the fix were reverted?
- Is the new test file registered where the suite needs it (an `import _`
  chain, a build tag, a test list)?
- Flakiness: sleeps in place of waits, real time, real network, fixed
  ports, order dependence, shared global state, a goroutine outliving the
  test.
- Data races that reading the code shows (shared state written without a
  guard, a goroutine outliving its test), including in the test's own setup.
  Do not run the race detector; say whether CI does.
- Assertions that cannot fail, or that check the mock, not the behaviour.
- CI gates the repo enforces: lint, import ordering, formatting, generated
  code up to date (protobuf, CRDs, docs, mocks), license headers, DCO
  sign-off, commit message rules.
- Failing checks on the PR: caused by the change, flaky, or already failing
  on the base branch?

## 7. API, compatibility, upgrade and docs

- Public API, CLI flags, config, CRDs, metrics, log fields: additions are
  defaulted and documented; removals and renames are a breaking change.
- Version skew: a rolling upgrade where old and new run together; a
  downgrade after new data was written.
- Feature gates and preview flags: is the new behaviour gated where the
  project expects it, and off by default if it should be?
- Does the change do what the linked issue or proposal agreed, and no more?
- Docs, comments and examples the change makes untrue, in the diff or
  beside it.
- Performance where it matters: a new call in a hot path, an allocation per
  request, an N+1, work done under a lock, an unbounded cache.

## 8. Cleanups, nits and what was already there

This angle looks for what is not a bug in the change.

- **Cleanups:** a helper the codebase already has for what the change
  writes by hand; logic duplicated within the diff; dead code or an unused
  parameter the change leaves behind; an abstraction with one user; a
  simpler construct that does the same. Only when you can write the
  replacement.
- **Nits:** misleading names, typos in identifiers, comments and messages,
  comment that contradicts the code, inconsistent wording in user-facing
  text. Skip anything a formatter or the repo's linter decides.
- **Already there:** read the functions the change touches as a whole, and
  the code it calls or relies on. A real bug there that the PR did not
  introduce is worth reporting when it is relevant to this change: the same
  mistake the PR fixes in one place and leaves in a sibling, a hazard the
  new code now depends on, or one the change makes easier to hit. State
  clearly that it predates the PR.
