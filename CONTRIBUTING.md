# Contributing to Bits CLI

Thanks for your interest in contributing to Bits CLI! This document covers the basics for getting a development environment running.

## Prerequisites

- Go 1.27.5 or later

## Getting started

Clone the repository:

```sh
git clone git@github.com:datadog-labs/bits-cli.git
cd bits-cli
```

Build and test:

```sh
go build ./...
./scripts/test.sh
```

`go build ./...` covers only the root module. `./scripts/test.sh` runs the
unit tests of the root module and of the nested `tools/licenses` module,
which `go test ./...` from the repository root does not reach.

`./scripts/build.sh` builds bits and its [libexec helpers](libexec/README.md)
into an install prefix and prints it:

```sh
$ ./scripts/build.sh
/path/to/bits-cli/build/darwin-arm64
$ build/darwin-arm64/bin/bits --version
```

Pass `<os>/<arch>` targets to build others, such as
`./scripts/build.sh linux/amd64 linux/arm64`. `BUILD_LIBEXEC=0` skips the helpers.
`go build` builds bits alone; point it at built helpers with
`BITS_LIBEXEC_DIR=build/darwin-arm64/libexec/bits`.

Lint with the pinned golangci-lint configuration:

```sh
./scripts/lint.sh
```

`./scripts/lint.sh` lints both modules, checks the shell scripts with
shellcheck when it is installed (CI always does), and verifies that
`LICENSE-3rdparty.csv` matches the dependency tree.

## Authentication for development

Run `bits login` to sign in through your browser. To save additional logins
without replacing the default session (for example another org, site, staging
environment, or user identity in the same org), pass `--org <name>` to
`bits login` and select it later with `--org <name>` or `BITS_ORG=<name>`
(`--org default` overrides `BITS_ORG`). Use `bits auth status [--org <name>]`
and `bits logout [--org <name>]` to inspect or remove a saved login; when the
OAuth callback included Datadog org metadata, `bits auth status` also prints a
`Datadog org:` line alongside the local `Org:` alias. Deep links with an
optional `org_uuid` query parameter resolve the matching saved alias (breaking
ties with `BITS_ORG`, then `default`, and failing fast instead of opening the
sign-in picker when re-authentication is required); an optional `site`
parameter is used in the login hint when no saved login matches.

For API-key authentication, set both `DD_API_KEY` and `DD_APP_KEY`, then select
the mode and API site explicitly:

```sh
bits --auth api-key --site https://api.datadoghq.com
```

This uses the keys for the current invocation without changing your saved OAuth
sessions. Plain `bits` uses OAuth even when those environment variables are set,
and explicit `--auth api-key` ignores `BITS_ORG` (passing `--org` with
`--auth api-key` is an error).

Running Bits instances share token refreshes for the same OAuth login slot.
Running `bits login` (or `bits login --org <name>`) again replaces only that
slot, even when you choose the same account and org; instances using other named
logins are unaffected. Restart existing instances bound to the replaced slot to
use the replacement; they stop using credentials at their next check rather
than switch a running conversation to a new login. Requests already in flight
may finish or fail with their original credentials.

A login saved by an older version gets a login identifier the first time a
current version starts, so you do not need to sign in again. Instances started
before then stop using credentials at their next check and need one restart. If
an older version refreshes a login and drops its identifier, current instances
also require a restart.

For an Assistant endpoint that acknowledges a request policy in a streaming
response header, set `BITS_REQUIRED_RESPONSE_HEADER=Name=value`. Bits checks
the exact header value before delivering streamed output and rejects redirects
for these requests, including multi-agent starts and conversation continuations. Leave it unset when no acknowledgment is required.

### Staging

Configure the staging login origin and callback domain before signing in:

```sh
export BITS_STAGING_SITE=https://login.staging.test
export BITS_STAGING_DOMAIN=staging.test
export BITS_STAGING_CLIENT_ID=staging-test-client
bits login --site "$BITS_STAGING_SITE"
```

Use your environment's actual values. `BITS_STAGING_SITE` and
`BITS_STAGING_DOMAIN` are required; `BITS_STAGING_CLIENT_ID` supplies an optional
default that `bits login --client-id` can override. The login origin must use
HTTPS and belong to the callback domain. API and token requests go to
`api.<domain>`.

Keep the staging configuration set while using the saved session. If it is
missing or names a different domain, Bits reports an error. To keep staging
alongside production, sign into staging under a named login such as
`bits login --org dd-staging --site "$BITS_STAGING_SITE"`. To switch back on the
default slot, run `bits logout --org default` with the staging configuration
still set, unset the staging variables, and run `bits login --org default`.

To omit selected variables from local shell commands run by Bits, set
`BITS_EXEC_EXCLUDE_ENV` to a comma-separated list of exact environment variable
names, such as `PRIVATE_TOKEN,SESSION_KEY`. Bits also omits this setting from
those commands. When unset, shell commands inherit the normal environment.

### Integration tests

Tests that contact Datadog are opt-in:

- `BITS_OAUTH_E2E=1` reuses your stored OAuth login.
- `BITS_VIZ_E2E=1` renders a CPU chart through the Datadog snapshot API, and
  a legacy chart through direct MCP in a local Chromium browser. Set
  `BITS_VIZ_E2E_APP=conversation/message` to also restore and render that
  saved app. These tests use your stored Bits login.
- `BITS_VIZ_CHROME_TEST=1` runs the visualization browser tests against a
  local fixture, with the browser `BITS_BROWSER` names or the first one found.
  They need no login.
- `BITS_ASSISTANT_E2E=1` requires `DD_API_KEY`, `DD_APP_KEY`, and an explicit
  `BITS_E2E_SITE` naming the Datadog API site.

For noninteractive runs, see the [ADEEP delivery documentation](internal/headless/adeep/README.md).

## Terminal session restore

Terminals supporting the Program Resume Protocol (OSC 7577) can reopen the saved
conversation in the same directory after a terminal restart. Bits advertises the
restart command automatically when the terminal supplies `OSC7577_TOKEN` and a
valid conversation ID exists. The terminal decides whether to restore it;
explicitly quitting Bits clears the command.
The command preserves authentication flags, extra skill directories, and the
local-access setting. Drafts, permission grants and mode, Turbo changes, and
running local commands are not restored. The executable and required environment
settings must remain available, including API keys when using API-key authentication.

## Widget previews

Bits shows the Datadog views the assistant attaches to its answers, such as
charts, incident cards, and monitor lists. Legacy chart definitions still
render in new turns and saved conversations. The assistant sends MCP apps only
to the `web_ui` profile for now. To try them, run with the development
override `BITS_PROFILE=web_ui`; your organization also needs the assistant's
MCP app feature.

`BITS_VIZ=auto` is the default. It draws views in a pre-installed Chromium
browser (Chrome, Chromium, Edge, or Brave) run headless, and charts it cannot
host as Datadog snapshots. Without such a browser, or on a site outside
Datadog's catalog, it uses snapshots, which preview charts only and require a
Datadog site and login that support the snapshot API. Set
`BITS_BROWSER` to an executable path or a command name to use that browser
instead of searching for one. Set `BITS_VIZ=snapshot` to use snapshots on any
system, or `BITS_VIZ=off` to use browser links only.

Views need terminal image support. Without it, known charts open in the web
sandbox and saved apps open their conversation in Datadog; a view only the
browser can show says it requires a terminal with inline graphics. Bits omits
a view when it has no supported renderer or destination.

When a chart has no time range, snapshots and chart links default to the last
hour. The browser loads legacy charts through Datadog MCP and restores saved
apps through the Assistant API; no credentials reach it. Switching the terminal
theme updates warm charts in place without reloading them. Opening the
conversation link goes directly to the browser.

With the local browser and inline images, a chart goes live in place when the
pointer rests on it or clicks it: the pointer hovers, clicks, and drags in the
chart, while the wheel still scrolls the transcript and keys still go to the
composer. Moving off the chart, scrolling it, or losing terminal focus ends the
live session, and the chart stays as you left it, without the pointer's hover.
Bits keeps only a few charts' browser tabs: a chart whose tab closed starts
over from its original view. A link the chart opens after a click goes to the
browser only if it is a Datadog page. Datadog snapshots do not go live.

`BITS_GRAPHICS=auto` (the default) detects inline images, including the startup logo.
Use `BITS_GRAPHICS=on bits` to bypass terminal identity checks, or
`BITS_GRAPHICS=off bits` to disable images and probes. Graphics still require
truecolor and a successful protocol probe; tmux, screen, and Zellij remain
disabled. Values are case-sensitive; unset, empty, or invalid values use `auto`.
The setting is read at startup and is not persisted.

## Development workflow

1. Create a branch for your change.
2. Make your change, keeping commits focused.
3. Make sure `./scripts/test.sh` and `./scripts/lint.sh` — the same scripts CI
   runs — both pass.
4. Open a pull request against `main` with a clear description of the change
   and how it was tested. GitHub Actions runs lint, tests, and builds for
   every pull request.

## Continuous integration

`.github/workflows/ci.yml` runs on pull requests (forks included), pushes to
`main`, and queued merges. It is unprivileged (read-only token, no secrets,
SHA-pinned actions):

```
lint
build linux   (ubuntu)  ─┐  build.sh <os>/amd64 <os>/arm64, then test.sh
build darwin  (macOS)   ─┼─→ package (ubuntu): package.sh --sbom → dist artifact
build windows (Windows) ─┘
```

Each build job tests natively with `BITS_LIBEXEC_DIR` set to the helpers it
built for its host, then uploads its install prefixes. Release runs the same
workflow for its tag and publishes the `dist` artifact.
Releases are described in RELEASE.md.

## Third-party licenses

`LICENSE-3rdparty.csv` is generated output: never hand-edit it. It covers every
external Go module whose source is part of the build/test closure of the
shipped root module (its `go.sum` entries with a zip hash), with the SPDX
license identifier and copyright holder of each module.

- After any dependency change, run `./scripts/generate-licenses.sh` and commit
  the regenerated CSV. This includes the weekly Dependabot pull requests.
- The drift check runs as part of `./scripts/lint.sh` and compares the committed
  CSV byte for byte with the freshly generated one.
- If a module cannot be resolved (unknown license, no copyright statement, or
  an underivable upstream origin), the generator fails listing the module.
  Fix it with an entry in `tools/licenses/overrides.json`, which requires a
  one-line `reason` for each entry. Stale override keys and license overrides
  contradicting a confident detection fail the run, so corrections always
  stay deliberate.
- The generator also refuses any copyleft dependency (GPL, AGPL, LGPL, EPL).
  If one is ever deliberate, acknowledge it with `"copyleft": true` and a
  reason in the same overrides file.
- The generator's own dependencies (including the license detector) are
  excluded from the inventory by design: `tools/licenses` is a nested module,
  so its dependency tree never enters the root module's `go.sum`.

## License

By contributing to Bits CLI, you agree that your contributions will be licensed under the [Apache-2.0 License](LICENSE).

## Multi-agent Assistant transport

The regular Assistant endpoint is the default.
Opt into experimental subagents with `BITS_USE_EXPERIMENTAL_SUBAGENTS=1 bits`, or with
`BITS_USE_EXPERIMENTAL_SUBAGENTS=1 bits run --prompt '…' --delivery adeep`.
Unset, empty, `0`, or other values keep the regular endpoint. MCP apps
require that endpoint because the multi-agent endpoint does not stream them.
The setting is not persisted.

When subagents are enabled, eligible turns use multi-agent run
endpoints with the `cli` profile. The server must support these endpoints and enable
`command-assistant-multi-agent-runs` for the organization. Each turn creates a new
run while keeping the conversation ID; history and conversation management use
the existing APIs. Child answers stay out of the final root answer, and local
tools from different agents can run concurrently, subject to the same permission
checks and a limit of 16 executions.

Turns using `--turbo`, `--reasoning`, `/turbo`, explicit raw history, or
payloads exceeding the bounded run API's limits use the regular Assistant
endpoint, including its tool-result continuations. This preserves existing image
and instruction capabilities. Tests verify that the shipped tool definitions fit
the run API limits. There is no retry through another endpoint after a run has
started.

For a test drive, set `BITS_CUSTOM_HEADERS='test-drive-NAME=1'`. The shared
request builder forwards these headers on start, conversation continuation,
tool-result submission, cancellation, and regular API requests.
