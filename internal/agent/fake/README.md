# Fake backend

An offline `agent.Backend`: the real engine, tools, transcript, and rendering
run unchanged; only the network is faked. Every user message is a
[Starlark](https://github.com/bazelbuild/starlark) script whose built-ins emit
exactly the wire output asked for.

```sh
BITS_FAKE_BACKEND=1 bits                                   # TUI
BITS_FAKE_BACKEND=1 bits run --delivery adeep --prompt 'say("hi")'
```

Conversations live in memory for the process: `/resume` and `/fork` work within
a session, but an id from a previous run is not found.
Each is titled by its first message until its first turn ends, which then
saves and streams `Fake generated title N`, N counting the session's
conversations, as the server does with the title it generates.

The welcome screen lists a fixed demo incident and two demo alerting monitors
under **Jump to**, matching the entities `LookupIncident` and `LookupMonitor`
know.

## Scripts

```text
say("# Title\n\n| a | b |\n| --- | --- |\n| 1 | 2 |")
think("checking"); r = call("read_file", {"path": "go.mod"}); say(r.output.splitlines()[0])
a, b = call([("list_files", {"path": "."}), ("grep_files", {"pattern": "TODO"})])
g = call("approval_request", {"tool_name": "delete_dashboard", "tool_args": {}}); say("deleted" if g.ok else "kept")
load("questions.star", "ask_user_question"); ask_user_question()
load("disclosure.star", "all"); all()
load("grouping.star", "investigation"); investigation()
```

Reusable scripts for tests and manual TUI previews live together in
[`testdata/`](testdata/). With `BITS_FAKE_BACKEND=1`, load a scenario such as
`load("notices.star", "rate_limit"); rate_limit()` from any working directory.
The runner bundles these scripts; a file with the same name in the working
directory takes precedence. Full paths below the working directory also work.
The files cover approvals, command wrapping and background commands, links,
notices, disclosure, tool grouping, questions, follow-up suggestions
(`load("follow_ups.star", "suggest"); suggest()`), code execution
(`load("code_exec.star", "all"); all()`), background tasks
(`load("tasks.star", "investigation"); investigation()`), and injected memories
(`load("memories.star", "injected"); injected()`).

For visualizations, run `BITS_FAKE_BACKEND=1 BITS_VIZ=snapshot` and load
`widgets.star`. Only assistant messages are faked: rendering still requires a
stored Bits login with snapshot access. ddviz can render legacy charts with
a Bits login that has read-only MCP access. The fake opens no app relay session.

To see a real app in ddviz, pass a real conversation to `--conversation`: the
fake opens it empty, and `saved()` shows the app saved at one of its messages.
Opening the app restores it from Datadog with a live relay session, so its
tool calls and data are real. The ids come from a conversation where the
assistant answered with an app (`BITS_PROFILE=web_ui`).

```sh
BITS_FAKE_BACKEND=1 bits --conversation CONVERSATION_ID
```

```text
load("widgets.star", "saved"); saved("MESSAGE_ID")
```

```text
load("widgets.star", "gallery"); gallery()
load("widgets.star", "timing"); timing(1700000000, 1700003600)
load("widgets.star", "burst"); burst()
load("widgets.star", "revision"); revision()
load("widgets.star", "failures"); failures()
```

Replace the timing example with a historical interval within your account's
metric retention, in Unix seconds. The fixture sends the same interval for an
app and a legacy chart so their previews and links can be compared. The gallery exercises scrolling, resizing, and reopening;
the burst exercises queued previews and conversation changes. `revision()`
replaces a widget after two seconds (`delay="10s"` gives more time to open it).
Failures include invalid definitions and a legacy tile without a definition;
they do not simulate retryable MCP failures. Missing CPU metrics can produce
empty charts. Other terminals can exercise the interactive action without an
inline preview.

| Built-in | Emits |
| --- | --- |
| `say(text)`, `think(text)` | streamed answer text or reasoning |
| `random(seed=None, size=None)` | a pseudo-random answer, at least `size` Markdown bytes |
| `tool(name, input, out=, err=, ns=, title=, detail=, stream=, delay=)` or `tool([(name, input, out), …])` | server tool calls, then their results; `delay="3s"` keeps the calls running that long |
| `call(name, input, stream=)` or `call([(name, input), …])` | one round of client tool calls, run by the real engine; returns results with `ok`, `status`, `title`, `output` |
| `raw(content, results=, id=, is_error=)` | any other wire content, through the real decoder; `is_error=True` marks a turn error, as the server does for rate and context limits |
| `task(name, updates, agent=, every=, status=, follow_ups=)` | a started background task, then one update every `every` (`2s`) and a final one with `status` (`succeeded`); a succeeded final update carries `follow_ups` as a `suggest_follow_ups` call, as an investigation's does; returns its id |
| `fail(status)`, `fail("net")`, `fail("timeout")` | a backend failure after the output so far, which ends the turn |
| `drop(outage=, refuse=)` | nothing; the response stream breaks after the output so far while the turn runs on, seen only by subscribing; `outage="12s"` fails subscriptions as if offline for that long, `refuse=403` then refuses them ([Dropped connections](#dropped-connections)) |
| `remote_turn(fn, delay=, prompt=)` | nothing; schedules `fn` to run as a turn started from another session on the current conversation after `delay` (reflected prompt, `started`, streamed output, `ended`) |
| `sleep("2s")` | a stall |
| `breakpoint(name)` | nothing; stops until continued ([Breakpoints](#breakpoints)) |
| `shared_by(user)` | nothing; the conversation now belongs to `user`, who shared it with you ([Shared conversations](#shared-conversations)) |
| `stops()` | nothing; returns how many times Esc asked to stop one of the conversation's turns |
| `fail_stop()` | nothing; later stop requests fail, so Esc cannot confirm the stop |
| `push_conversation(fn, …, title=)` | nothing; records a new conversation, returns its id ([Pushed conversations](#pushed-conversations)) |
| `load("file.star", "name", …)` | imports definitions from a module below the script root (the working directory), or a bundled fixture by filename |
| `help()` | the built-ins and the client tools' input schemas |
| `kitchen()` | every output type once, read-only |

- `;` separates statements, but `if`/`for` start a new line (Shift+Enter or
  Ctrl+J in the TUI).
- A script error, prose included, is answered as text instead of failing the
  turn.
- `call` really runs local tools: in `manual` mode writes and commands wait on
  the permission panel; in `skip-permissions` they run.
- Client tool input streams only when its available definition has
  `stream_input: true`; `stream=False` disables it for one call. Server tools
  opt in through `tool(..., stream=True)`. `approval_request` gets its
  `tool_call_id` filled in.
- `random("x")` or `random(42)` always gives the same answer. Unseeded, it
  depends on the turn and call position, so a fresh conversation replays the
  same sequence.
- Modules define functions and data; wire built-ins fail while a module
  loads but work when its functions run.
- Built-ins know the wire protocol, never tool schemas: those live in
  `internal/tools/spec` and are listed by `help()`.

## Rounds and replay

A `call` ends the `Send`, as a real client tool call pauses the stream. When
the engine sends the results back, the script runs again from the top:
earlier `call`s return their recorded results, earlier output is not
re-emitted, and execution stops at the next `call`. Starlark here has no
clock, I/O, or ambient randomness, and loaded files are snapshotted for the
turn, so every run is deterministic and nothing stays alive between `Send`s,
except a round whose response `drop()` broke, which runs on.

## Dropped connections

`drop()` breaks the response stream the way a lost network does: `Send`
returns a broken-stream error after the output so far, and the round keeps
running and recording. Unlike `fail("net")`, which ends the turn, the rest
is seen by subscribing to the conversation: the replay holds the saved
messages, then the running round after a `turn_status` started marker, then
the replay marker, and live messages follow until the round's ended marker.
`testdata/connection.star` has ready-made scenarios.

## Turns from another session

`remote_turn(fn, delay=, prompt=)` runs `fn` as a turn sent from another
session on the current conversation: it records and broadcasts the reflected
user prompt, a `turn_status` started marker, `fn`'s streamed output, and an
ended marker on subscriptions. Use `delay="1s"` when following an open
conversation so a subscriber can attach after the current turn ends.
`testdata/remote.star` has ready-made scenarios:

```text
load("remote.star", "stream_answer"); stream_answer()
load("remote.star", "remote_client_call"); remote_client_call()
```

## Breakpoints

`breakpoint(name)` stops the stream until `$TMPDIR/bits-fake/continue/<name>`
exists (`help()` prints the path); Esc cancels instead.

```text
say("| web | 42ms |"); breakpoint("table"); say("All services healthy.")
call("write_file", {"path": "a.txt", "content": "alpha\nbravo\n"}, break_input="diff", at="bravo")
tool("search_logs", {"query": "status:error"}, out="12 results", break_before_results="search")
```

```sh
touch "${TMPDIR:-/tmp}/bits-fake/continue/table"
```

- `break_input=name` on `call`/`tool` stops while input streams: halfway by
  default, or `at=START`, `at=END`, or right after `at="text"` (which must
  occur in every call's input).
- `break_before_results=name` on `tool` stops after the calls, before any
  result.
- A continue file is consumed by one stop; one created early continues on
  arrival. Replayed rounds never stop again.
- Names match `[a-z0-9_-]+`. The directory is shared by every fake process,
  so concurrent sessions need distinct names.

## Pushed conversations

A pushed conversation is one an earlier session left behind. Its turns ran
without an engine, so a `call()` left its round unanswered, as when the user
quit while a tool waited. Opening it restores the history, and resumable
tools such as `ask_user_question` continue.

At startup, `--conversation` takes a script instead of an id; the script is
the only turn of the conversation that opens:

```sh
BITS_FAKE_BACKEND=1 bits --conversation 'load("questions.star", "ask_user_question"); ask_user_question()'
```

An id opens an empty conversation under it instead, as `saved()` needs.

In a session, `push_conversation` takes functions as the turns, in order,
and returns the id to open with `/resume`:

```text
load("questions.star", "ask_user_question"); say(push_conversation(ask_user_question, title="Pending question"))
load("questions.star", "ask_user_question"); say(push_conversation(lambda: say("hi"), ask_user_question))
```

- Several turns script other histories, e.g. a pending call then a new user
  turn, which must not resume.
- The title defaults to the first turn, `name()`; a lambda shows as
  `lambda()`, so prefer a `def`.
- A turn is called again when it resumes, so its function and the globals it
  reaches are frozen when pushed.
- A replayed round returns its earlier id instead of pushing again.

## Shared conversations

`shared_by(user)` gives the conversation it runs in to `user`, who shares it
with you for the server's default 456 days. As on the server, its history
names `user` as the owner, it leaves your `/resume` list, `/share` and
`/rename` get 403, and a turn gets 404. Open one at startup to see the
read-only view:

```sh
BITS_FAKE_BACKEND=1 bits --conversation 'say("Findings"); shared_by("coworker")'
```

`/fork` copies it into a conversation you own.

## Tests

- `Fake{}` streams instantly; `New()` adds a 10 ms delay for interactive use.
- `Fake.PushConversation(ctx, title, scripts...)` pushes from Go.
- Set `Fake.ContinueDir` to a `t.TempDir()`. A breakpoint stops right after
  its last output, so a test that sees that output acts, then writes the
  continue file.
