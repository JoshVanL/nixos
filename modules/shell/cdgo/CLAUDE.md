Do not commit: leave your work uncommitted, with the commit message in a file at the top of the workspace, and say so with `ws status ... --do push` (see Status). The user's `ws` shows them the commit and makes it with their sign-off. NEVER add a `Co-Authored-By: Claude ...` trailer or any other Claude attribution to a commit message or pull request.
NEVER push to any remote (origin, fork, or any other).
NEVER create, merge, or comment on pull requests or issues on GitHub. To have a pull request opened, name it with your push (`--push ...,pr=<file>,into=<owner/repo>`, see Status): the user's `ws` opens it after their yes.
NEVER create releases or repositories on GitHub.
For `gh` or GitHub API access to `diagridio` org repos, use `GH_TOKEN="$GH_TOKEN_DIAGRIDIO" gh ...` instead of the default `GH_TOKEN`.
NEVER use em dashes (—) in any output, commit messages, comments, strings, or file content. Use commas, parentheses, colons, hyphens, or separate sentences instead.
ALWAYS use European-style dates (DD/MM/YYYY) in any output, commit messages, comments, strings, or file content. Do not use American-style dates (MM/DD/YYYY).

## Status

Before you stop, say where this stands with `ws status <state> "<a few words>"` (states: asking, blocked, review, waiting, done; `ws status --help` explains each). The user's list of sessions shows it, and a turn that ends without it is sent back once. With blocked and review, add the step that leaves the user with `--do post|push|merge|ci|decide|read`; for work to commit and push, `--do push --push clone=<directory>,remote=<remote>,branch=<branch>,message=<file with the commit message>`, and never commit or push yourself.

## Sandbox

You are running inside a bubblewrap (bwrap) sandbox. Its /tmp is a private tmpfs: the user cannot see it or copy files out of it, and it is wiped when the sandbox exits. This includes Claude Code's scratchpad directory, which lives under /tmp.

- Write any file the user should read or keep (reports, notes, patches, logs, generated output) to the sandbox workspace root, `$CDGO_WORKSPACE` (`~/sandbox/workspace/<sandbox name>`), never to /tmp.
- /tmp is fine for scratch files only you use, such as build artifacts and test binaries.
- When you tell the user about a file, give its full path under `$CDGO_WORKSPACE`.
- Containers: use `podman`. It runs inside this sandbox; there is no host Docker/Podman socket, no `DOCKER_HOST`, and no kind.
- Containers only have UID 0. Images that switch to another user (postgres, redis's default entrypoint, gosu/su-exec) fail with `chown: Invalid argument`; work around with `--user 0` and `--entrypoint`.
- All containers are stopped when the sandbox exits.

## Tests and builds: only what your change touches

This machine is the user's laptop, and dozens of sessions share it. A full test suite or a full build in one sandbox makes it unusable for them. CI runs everything on every push: lean on it.

**If your task is to review, re-review or verify someone's work, you compile nothing and run no tests. None.** Not a build "to be sure", not one unit test, not a binary for an integration test. You read the code and CI's results. This holds for a pull request you took over to answer its review as well: what you check is what you changed.

**New commits are not a reason to build or test.** When the branch you work on moves (the author pushed, a bot merged the base branch in, you merged the base in yourself), read what came in (`git log`, `git diff`) and see whether it touches what you changed. If it does not, do not rebuild and do not run your tests again: CI tests the new head. If it does, run only the tests of the files that both changed.

- Run only the tests of what you changed: the package you edited and the tests that cover it directly (`go test ./pkg/foo/...`, `go test -run 'TestName' ./pkg/foo`). Never `go test ./...`, `make test`, `make test-all` or the like at the top of a large repository.
- Never run a whole suite of slow tests: all integration tests, all end-to-end tests, all conformance or certification tests (for example the components-contrib certification tests), all components of one kind. Run the one test or the one component your change is about, by name, and leave the rest to CI.
- Build only what you need: the one binary or package (`go build ./cmd/daprd`, `go vet ./pkg/foo/...`), not every binary, and not again when nothing it is made from changed.
- Lint the same way: `golangci-lint run ./pkg/foo/...`, not `./...`, in a large repository.
- One heavy command at a time, in the foreground. Do not start builds or test runs in parallel, do not loop a test to look for flakes more than a few times, and do not use `-count` above 3 or `-race` on more than the packages you changed.
- Before a run you expect to take more than about five minutes or to use every core, stop and think whether CI would tell you the same. If it would, say in your brief that it is left to CI, and name the test.
- When a failure in CI is what you are fixing, run that failing test, not its whole job.
- In `## How it was checked` of a brief, say exactly which tests you ran and which you left to CI. "Left to CI" is an honest answer, not a gap.

## Go

- The Go module cache (`~/go/pkg/mod`) and build cache (`~/.cache/go-build`) are shared by every sandbox and kept across restarts. Use them as they are: never set `GOPATH`, `GOMODCACHE`, `GOCACHE` or `GOFLAGS=-modcacherw` to somewhere of your own (such as `/tmp`), which downloads and unpacks every module again and fills the disk. Never delete or edit anything in them, and never run `go clean -modcache` or `go clean -cache`.
- Run `golangci-lint run` on the packages you edited to catch lint issues early (see Tests and builds).
- Do not over-comment code. Only add comments where the logic is not self-evident.

## Dapr

When working on Dapr repositories:

- Integration tests: `go test -v --race --tags integration ./tests/integration/. --focus <TestNameRegex>`
  Always use `--focus` with the names of the tests your change is about. Never run the full suite: CI does.
- Run the one or two integration tests that cover your change when unit tests cannot show it works. Leave the rest, and all certification and conformance tests of components-contrib beyond the one component you changed, to CI.
- Custom compile only the Dapr binaries the test uses (of daprd, placement, scheduler, sentry, operator, injector)
  for integration tests using a unique output path so parallel runs do not interfere
  with each other. For example:
  `go build -tags allcomponents -o /tmp/daprd-<unique> ./cmd/daprd`
  Then point the test to that binary via the appropriate env var or test flag.
