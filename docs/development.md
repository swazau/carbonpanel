# Development commands

## Merging to main

Wait for **Merge Queue Gate** and any review or change-specific checks to pass.
Choose **Merge when ready** on the pull request, or use
`gh pr merge <number> --match-head-commit <reviewed-sha>` from this repository.
GitHub tests the combined commit with the latest main and any changes ahead in
the queue, so routine base updates are automatic. Linux backend
tests, lint, frontend build and tests, protobuf, installer, release contracts,
MCP and documentation checks run on that combined commit. The Windows, Go race
and browser suites still run on ordinary pull requests and main.

For a failed queued change, open the **Merge Queue Gate** log to see which
required job failed. Fix the change and re-enter the queue after checks pass.
A queue run does not publish artifacts to a registry or deploy the site.

## Checking a change locally

Run the parts of **Merge Queue Gate** that work on a development machine from
the repository root, in Bash (Git Bash on Windows):

```sh
make verify-fast  # Go format, vet and lint; knowledge and proto lint; frontend check and lint
make verify       # the same, then the Go and frontend tests
```

Without Make, run `bash scripts/verify.sh fast` or `bash scripts/verify.sh full`.
A clean run prints a start line and a result line. A failed step prints its name
and output, the remaining steps still run, and the command exits nonzero.

It needs Git, Go and the Bun version in `toolchain-versions.json`. Go builds
`golangci-lint` and Buf at the versions pinned in `ci.yml` and that file, so the
first run needs network access and takes longer. The frontend install uses the
frozen lockfile.

Go format and Go lint report only what the branch adds, including uncommitted
work, relative to `main` of the `carbon-mine/carbonpanel` remote, or of `origin`
if there is none. Fetch first. If the pull request targets another branch, name
it on that remote: `VERIFY_BASE=<remote>/<branch> make verify`. In a fork clone
`origin` is your fork, so add a remote for `carbon-mine/carbonpanel` first if you
have none. CI has no Go format check. Part of `main` is not `gofmt`-clean, so
editing an unformatted block can report it, and so can renaming an unformatted
file until the rename is staged.

A pass does not replace CI. The Go steps cover the operating system they run on;
CI lints and runs the full suite on Linux, and compiles every package and runs
some tests for Windows. The Windows, race, browser, vulnerability, protobuf
compatibility, installer, release, MCP and landing page jobs and the production
frontend build are not included. On a checkout with CRLF line endings, some
frontend tests that search source text fail; use a checkout with LF endings.

## Frontend source layout

- `web/carbon-panel/src/routes/` contains SvelteKit pages, layouts, and route-local views.
- `src/lib/features/` keeps feature-owned views, state helpers, and their tests
  together. Settings, Files, Players, and Mods use this layout.
- `src/lib/components/` contains shared UI, including Carbon primitives and
  components used across feature areas. The design tokens live in
  `src/lib/design-system/`.
- `src/lib/api/` and `src/lib/stores/` own application and RPC adapters.
  `src/lib/proto/` is generated from the repository's protobuf definitions.

## Ruleset files

`.github/rulesets/` records the active rulesets returned by the repository API,
including the merge queue settings and any applicable inherited rulesets.
A maintainer changes rulesets in the repository's settings, then runs this with
the [GitHub CLI](https://cli.github.com/) and commits the result:

```bash
python3 scripts/check_rulesets.py export
```

The daily **Ruleset drift** workflow fails when the live rulesets and the files
differ, and prints the difference. Run `python3 scripts/check_rulesets.py check`
for the same comparison locally. Neither covers bypass actors, which GitHub shows
only to accounts that can edit the ruleset: review those in the settings. Classic
branch protection rules are not covered either.

A previously recorded ruleset that becomes inactive appears as missing. Check
the **Ruleset drift** run in the Actions tab for the result.
[GitHub's scheduled workflow notifications](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#actor-for-scheduled-workflows)
follow the account that last changed the schedule and its Actions notification
preferences.

## Checking the workflow files

The **Toolchain policy** workflow runs [actionlint](https://github.com/rhysd/actionlint)
over `.github/workflows/` when a workflow changes, with
[ShellCheck](https://www.shellcheck.net/) for the Bash `run` scripts. Both are
pinned by version and checksum in `.github/workflows/toolchain-policy.yml`. To
run it locally, install the ShellCheck version pinned there, since other versions
can report different findings, and then:

```bash
go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
```

Without ShellCheck on `PATH`, actionlint skips the scripts and still passes.
`.github/actionlint.yaml` lists the findings that are ignored, and why.

## Git and container build inputs

Local data, databases, generated output, keys, and local integration settings
are excluded by the repository's Git and Docker policies. Git ignore rules do
not protect files already tracked by Git; review changes to tracked config
before committing. The Docker policy also excludes the tracked root MCP config
and environment setup from image build contexts.

Run `python scripts/test-ignore-policies.py` for the Git sentinel matrix. With
Docker available, add `--docker` to compare clean and cluttered disposable build
contexts and verify essential source inputs. These checks only create and remove
their own temporary fixtures; they do not clean project data.

Use the Go version in `go.mod` and the Bun version in CI. Install the console
dependencies with `bun install --frozen-lockfile` from `web/carbon-panel`.

`make deps` downloads Go modules and installs the frontend with its frozen lockfile.
Use `make deps-update-buf` or `make deps-update-frontend` for deliberate lockfile
updates. Proto generation uses Buf 1.50.0 and the pinned remote plugins in
`buf.gen.yaml`. After the frozen frontend install, `make gen` stages generation
and formatting before replacing generated output; `make proto-clean` is the
separately named removal operation. For native Windows or Linux with Buf 1.50.0
on PATH, `bun scripts/proto-generate.mjs --check` compares regenerated Go and
TypeScript with the checkout without modifying them; omit `--check` to install
the staged outputs. `BUF` and `BUF_VERSION`
select an explicit local executable and expected version; `BUF_IMAGE` selects
an explicit Docker image for Make. Review compatibility and regenerate after any
intentional tool or remote-plugin update. OpenAPI schemas are generated build
artifacts and are not part of the tracked output comparison.

`toolchain-versions.json` records the tested Go, Bun and Buf CLI defaults. Go
also appears in `go.mod`, Docker builder arguments and CI; Bun and Buf defaults
appear in Docker and workflow files. Run `bun scripts/check-toolchain-policy.mjs`
after updating the policy and all those consumers. Update pinned remote plugins
separately, regenerate and compare Go/TypeScript, then run frontend, backend,
proto and image checks. Image builds accept explicit `GO_IMAGE`, `BUN_IMAGE`
and `BUF_IMAGE` build arguments for a deliberate compatible alternative. Tags
select versions but are not immutable image digests.

From any working directory, the Bash or PowerShell wrapper locates this checkout:

```sh
bun run dev
# Equivalent from the repository root: make dev
# Bash: ./scripts/dev.sh
# PowerShell: ./scripts/dev.ps1
```

`scripts/dev.ts` owns both development processes. It uses Air on `PATH`, then
`GOBIN` or `GOPATH/bin`, otherwise builds `./cmd/carbon-panel` into a stable `tmp/carbon-panel-dev` binary
(`.exe` on Windows) and launches it. Go commands build
the whole command package, including its operations, recovery and backup files.
Air and fallback launches share the same repository root and configuration.

The default profile explicitly binds the controller and proxy listeners to
`127.0.0.1`, and passes the same loopback host to Vite. The frontend runs on port
5174; the controller uses `CARBONPANEL_SERVER_PORT` or port 8080. Set
`CARBONPANEL_API_TARGET` to use an intentional alternate API target. Running
Vite directly also defaults to loopback; `CARBONPANEL_DEV_HOST` is its explicit
host override.

For intentional LAN exposure, select the profile explicitly:

```sh
bun run dev --lan
# Wrappers accept --lan as well.
```

This selects `0.0.0.0` for development listeners. It may require a deliberate
firewall rule for the stable development executable. Normal development does
not change firewall/UAC policy, install software, or request elevation. The
production controller and public proxy bind defaults are unchanged.

Press Ctrl+C in the owning session to stop its children and process trees. A
child's unexpected exit stops the peer and returns failure. POSIX uses owned
process groups. Windows uses a native Job Object for each command: the operating
system assigns the suspended command to its job during creation, before the
helper resumes it. This also contains a command whose helper dies during startup.
The job owns descendants even after the original command exits. A held launcher handle
also ends the job if the JavaScript owner disappears. The helper's non-inherited
job handle makes abrupt helper termination end its descendants too. Do not
match process names across the machine: another worktree may use the same tools.
`make kill-dev` now explains this safe shutdown instead of killing every Bun,
Air, Vite or Panel process. Inspect an orphan's exact PID before stopping it.

On Windows, the launcher first builds the small `cmd/carbon-dev-supervisor`
developer tool when its source/dependency key is missing from `tmp`. This is a
nonprivileged tooling bootstrap, not a controller installation or firewall setup.
The content-keyed executable is reused rather than replacing a helper used by
another session. All subsequent command phases, including a fallback backend
build, run inside jobs. A failed job assignment refuses startup before the
command executes.

The helper preserves an existing terminal without opening a new console window.
Interactive stdin/stdout remain terminal handles. Ctrl+C reaches the JavaScript
owner, which stops the session's jobs together.

The initial compiler runs before that native helper is available. Normal stop
terminates its live compiler tree and starts no services. Abruptly killing the
JavaScript launcher during this first compilation is outside the job ownership
guarantee; the guarantee applies once the helper has been prepared. No claim of
durable arbitrary descendant ownership is made for that one bootstrap window.

Start, stop and build preserve worlds, databases and backups. The launcher only
creates missing `data` and `tmp` directories; it does not reset them.

## Verification

```sh
bun test scripts/dev.test.ts
# Also runnable with Node 24+ TypeScript support:
node --test scripts/dev.test.ts
```

These tests run real temporary child processes and descendants, without opening
network listeners. They cover startup failure, peer shutdown, explicit stop,
native service-root exit/crash, abrupt Windows launcher/helper death, command
stdin/stdout, a real hidden Windows terminal with keyboard input and Ctrl+C,
initial bootstrap stop, path arguments, tool selection and
preservation of unrelated processes/data. Native fixtures compile with the
repository's Go toolchain, so Go must be on `PATH` for the launcher CI tests too.
Run the complete contributor checks for the affected Go/frontend surfaces too.

Module Dockerfiles are built by the `Developer and module build inputs` workflow
for affected PRs. These jobs build Geyser and status images for Linux amd64/arm64
without registry login or publication. Module-tag publication stays separate.
