Do not commit: leave your work uncommitted, with the commit message in a file at the top of the workspace, and say so with `ws status ... --do push` (see Status). The user's `ws` shows them the commit and makes it with their sign-off. NEVER add a `Co-Authored-By: Claude ...` trailer or any other Claude attribution to a commit message or pull request.
NEVER push to any remote (origin, fork, or any other).
NEVER create, merge, or comment on pull requests or issues on GitHub.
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

## Go

- The Go module cache (`~/go/pkg/mod`) and build cache (`~/.cache/go-build`) are shared by every sandbox and kept across restarts. Use them as they are: never set `GOPATH`, `GOMODCACHE`, `GOCACHE` or `GOFLAGS=-modcacherw` to somewhere of your own (such as `/tmp`), which downloads and unpacks every module again and fills the disk. Never delete or edit anything in them, and never run `go clean -modcache` or `go clean -cache`.
- Run `golangci-lint run ./...` when editing Go files to catch lint issues early.
- Do not over-comment code. Only add comments where the logic is not self-evident.

## Dapr

When working on Dapr repositories:

- Integration tests: `go test -v --race --tags integration ./tests/integration/. --focus <TestNameRegex>`
  Use `--focus` to target specific test names rather than running the full suite.
- Run integration tests when your changes need verification beyond unit tests.
- Custom compile Dapr binaries (daprd, placement, scheduler, sentry, operator, injector)
  for integration tests using a unique output path so parallel runs do not interfere
  with each other. For example:
  `go build -tags allcomponents -o /tmp/daprd-<unique> ./cmd/daprd`
  Then point the test to that binary via the appropriate env var or test flag.
