# Recording and replay

This page covers what Reya Browser records about a session: the action log, trace archives, screenshots, DOM
recordings that the dashboard replays, and replay scripts that run a recorded task again without a model. It also
covers what is kept out of recordings, and for how long they are kept.

## The action log

Every command an agent sends to a session is written to that session's action log. Each entry holds:

- the tool and action, and the arguments as sent;
- a short summary of the result (its notices, the snapshot's size, a little text) and the time taken;
- the tab, and the address before and after;
- how each element it acted on can be found again (test id, label, placeholder, name, text, a CSS path, an XPath,
  its frame and shadow hosts, and its place on the screen), when `record.locators` is on. This never includes what
  a field or an editor holds (a text input, a text area, an editable element, an element with a text box's role),
  nor an `aria-label` or a placeholder of the field that repeats what it holds.

Small screenshots before and after each action that changes the page are optional (see
[Screenshots or DOM](#screenshots-or-dom)).

```toml
[record]
enabled = true          # write the action log
locators = true         # find-again data for each element an action targets
retention_days = 7      # recordings older than this are deleted (0 keeps them)
max_session_mb = 256    # a session's log stops growing past this; a record.limit event says so
export_max_mb = 1024    # largest trace archive
keep_network = "meta"   # off | meta | bodies: the network log saved beside the recording when a session ends
```

Recordings live under `<data>/recordings/<session-id>/` (`reya-browser paths` prints the data directory):
`meta.json`, `actions.jsonl` (one entry per line), `thumbs/`, `dom/` and, after the session ends, the saved network
log. Folders are `0700` and files `0600`. See [Configuration](configuration.md#record) for every key.

Each logged command is also published as an `action.done` event, kept apart from the session's other events: the
`events` tool returns it only when asked for by name (`types: ["action.done"]`), and the SSE event streams never carry it.

## Privacy

- Everything in the log goes through the same masking as what agents see, before it is written. A secret typed as
  `<secret>NAME</secret>` is stored as that placeholder, never as its value. See [Secrets](secrets.md#masking).
- Text an agent types into a password field without a placeholder is stored as `[secret:typed]`, and is hidden for
  the rest of the session wherever else the log, the DOM recording, a trace or the saved network log would show it (an
  address, a title, a request). Outside the typing call's own arguments, a text under 4 characters or a word the log
  itself uses (such as `password`) is not hidden. What was written before the text was typed stays as it is, and so do
  the arguments of a call that failed before it found the field.
- Screenshots are taken through the masked screenshot path; when it cannot mask a page, the entry says the picture
  was skipped.
- While a person has a session under a private pause (signing in, or holding a takeover), entries record only the
  tool, its arguments and that the page was private: no address, title, target or picture. DOM recording stops for
  the length of the pause and shows a gap.
- What a person does in the live view during a takeover is not logged.
- Recordings are deleted `record.retention_days` days after their last write.
- Page text holding a secret the masker only learns later stays on disk as it was written until retention deletes
  it; it is masked whenever the service reads or exports it.

## Read the log and export a trace

A trace is one zip of a session's action log, screenshots, network log (HAR, masked), events and DOM recording, with
a `manifest.json`.

```bash
reya-browser trace list                               # recordings kept, newest first
reya-browser trace log work --last 20                 # a session's entries, by id or name
reya-browser trace export work --out run.reyatrace.zip
reya-browser trace export work --bodies --no-thumbs --no-dom
```

`--bodies` adds text response bodies; `--no-thumbs` and `--no-dom` leave screenshots and the DOM recording out.
With the background service running, `trace export` asks it, so a live session's network log and events are
included and every entry is masked again on the way out (a secret added since the entry was written is hidden too).
Otherwise it reads the files on disk as they are: they were masked when they were written, but without the service
nothing masks them again.

Agents get the [`record` tool](tools.md#record): `action: "log"` (the default) returns the last entries of their
session, and `action: "export"` writes a trace into the session's export folder
(`<data>/sessions/<session-id>/exports/`) and returns its path. Agents' exports leave the DOM recording out.

### Operator routes

All of these take the operator token (see [HTTP API](http-api.md#operator-routes)):

| route | what it does |
|---|---|
| `GET /v1/recordings` | the recordings kept |
| `GET /v1/sessions/{id}/actions` | a session's entries: `?last=N`, or `?after=SEQ&limit=N` (at most 1000) |
| `GET /v1/sessions/{id}/thumbs/{file}` | one stored screenshot |
| `POST /v1/sessions/{id}/export` | a trace zip: `?bodies=true`, `?thumbs=false`, `?dom=false` |
| `GET /v1/sessions/{id}/recording` | whether the session records its DOM |
| `POST /v1/sessions/{id}/recording` | turn DOM recording on or off: `{"dom": true}` |
| `GET /v1/sessions/{id}/dom` | DOM recording batches: `?after=SEQ&tab=T` |

The dashboard's session page shows the log as it grows.

## Screenshots or DOM

One setting chooses what a recording shows of the page:

```toml
[record]
visual = "dom"          # off | screenshots | dom | both
thumbs = "off"          # off | after | both: screenshots after (and before) page-changing actions
dom_rate_kb = 256       # events kept per second, per session, averaged over 16 s; the rest is dropped with a marker
dom_max_mb = 256        # a session's compressed DOM recording stops here; a record.limit event says so
```

- **Screenshots** (`visual = "screenshots"`): small masked screenshots after (or, with `thumbs = "both"`, before
  and after) each page-changing action. Each costs one masked screenshot on the action's path.
- **DOM** (`visual = "dom"`): a recording of what each tab shows, as [rrweb](https://github.com/rrweb-io/rrweb)
  events (2.3.1, vendored; MIT), which the dashboard's session page replays.
- `both` keeps both; `off` neither. Left unset, `visual` follows `thumbs`: screenshots when `thumbs` is `after` or
  `both`, otherwise off. Both are off by default.

The operator can turn DOM recording on or off for a running session; agents have no parameter for it:

```bash
reya-browser trace dom work         # show its state
reya-browser trace dom work on
reya-browser trace dom work off
```

### How DOM recording stays private and unseen

- The recorder runs in Reya Browser's isolated world of each page, never the page's own, and sends its batches
  through a binding that exists only in that world. It adds no global, attribute, node, message or request a page
  could see; `reya-browser doctor --stealth --record-dom` checks this.
- Same-origin frames are recorded with their page; cross-origin frames show empty.
- Every input value is replaced by asterisks before it leaves the page. Fields for passwords, one-time codes and
  card numbers, and every field a secret is typed into, are left out whole. Canvas, images and fonts are not copied.
  While DOM recording is on, a secret is not typed into a field that could not be left out.
- Every batch is masked like the action log before it is written, and again when it is read or exported. Text a page
  splits across elements is checked joined, with and without its spaces.
- Resource hints and `<meta http-equiv>` are taken out when batches are stored and again by the player, which runs
  its scripts by nonce only, so a replay makes the operator's browser contact no recorded site.
- A page too large to snapshot within the batch limit is not recorded until it navigates.

Batches are stored gzip-compressed under `dom/` in the recording's folder, are included in trace exports as
`dom/<tab>.jsonl`, and are read with `GET /v1/sessions/{id}/dom`. Markers in the stream (rrweb custom events) note
agent commands (`reya.action`), private pauses (`reya.gap`), dropped events (`reya.dropped`) and the size limit
(`reya.limit`). Events `record.started`, `record.stopped`, `record.dropped` and `record.limit` (with
`"kind": "dom"`) go to the operator only: agents' event streams and webhooks never carry them.

## Replay scripts

A task an agent did once can be kept as a replay script and run again without a model. A script is a small JSON
file made from a session's action log: the commands that changed the page (open, click, fill, act, wait, tabs,
dialog) and succeeded, in order. Reads, failed commands, commands made under a private pause, `eval` and the other
tools are left out. Each step holds the tool, its arguments, how to find its element again, and the address the page
reached:

```json
{
  "format": "reya-replay",
  "version": 1,
  "name": "app.test/invoices",
  "params": [{ "name": "email", "example": "ops@app.test" }],
  "secrets": ["APP_PASSWORD"],
  "steps": [
    { "id": "s1", "tool": "open", "args": { "url": "https://app.test/login" },
      "expect": { "url": "https://app.test/login" } },
    { "id": "s2", "tool": "fill", "args": { "value": "{{email}}" },
      "target": { "role": "textbox", "name": "Email",
        "locators": { "tag": "input", "testid": { "attr": "data-testid", "value": "email" },
                      "label": "Email", "css": "#email", "unique": { "css": true } } } },
    { "id": "s3", "tool": "fill", "args": { "value": "<secret>APP_PASSWORD</secret>" },
      "target": { "role": "textbox", "name": "Password", "locators": { "tag": "input", "css": "#pw" } } },
    { "id": "s4", "tool": "click", "target": { "role": "button", "name": "Sign in" },
      "expect": { "url": "https://app.test/home" } }
  ]
}
```

### Save, list and run

The operator's library is `<data>/replays/`:

```bash
reya-browser replay save work app.test/invoices --param email=ops@app.test --last 6
reya-browser replay list
reya-browser replay show app.test/invoices
reya-browser replay import ./invoices.json --name app.test/invoices   # check a file and add it
reya-browser replay run app.test/invoices --param email=ops@app.test
reya-browser replay run app.test/login --param pass='<secret>APP_PASSWORD</secret>'
reya-browser replay delete app.test/invoices
```

`save` takes `--from ID` and `--to ID` (action ids from `trace log`) or `--last N`, `--description` and `--force`.
Names are lowercase with at most one `/` (such as `site/task`); nothing is overwritten without `--force`. Files are
`0600` in `0700` folders. Save and import use the background service when it runs; `replay run` runs the script in
a new session of the command's own process.

Agents use the [`record` tool](tools.md#record): `action: "save"` with `name` (and `last`, `params`) writes a script
into the session's export folder (`<export>/replays/<name>.json`), and `action: "run"` with `name` and `params` runs
one. A run takes the library's script of that name; a script in the session's own folder is used when the library has
none, or when the name asks for it with `./` (`./app.test/invoices`), and only for the agent that holds the session.
The result's `source` says which.

Operator routes: `GET /v1/replays`, `GET|PUT|DELETE /v1/replays/{name}` (`PUT ?force=true` replaces) and
`POST /v1/sessions/{id}/replay` (body `{"name", "description", "from", "to", "last", "params", "force"}`), all with
the operator token. Running a script is a tool call, made with the agent token like any other.

### Parameters and secrets

When saving, `params` maps a name to a value as it was typed; every use of that value becomes `{{name}}`, and a run
must give a value for it (`REPLAY_PARAM_MISSING`). A value that is a secret placeholder makes a secret parameter,
which a run must fill with a secret reference too, never a value.

A script names secrets and never holds their values. A save is refused if any value in the range was hidden by the
masker (a secret typed as text), if a parameter value is a secret, or if the finished file holds anything the masker
would hide. At run time a secret is expanded only where the step itself allows it, under the secret's site rules
(`REPLAY_SECRET_DENIED` otherwise). A value given for an ordinary parameter that the masker recognises is refused
(`REPLAY_PARAM_INVALID`): a placeholder is the only way a script types a secret.

### Finding elements again

Each step's element is looked for, read-only, in the page's isolated world, with several strategies in this order:
test id, accessibility role and name, label, placeholder, `name` attribute, the selector the agent used, CSS path,
visible text, XPath. A strategy counts only when it finds exactly one visible element. Strategies vote with weights
(test id and role 3; label, placeholder, name and selector 2; the CSS path and text 2 when they were unique when
recorded, else 1; XPath 1), and strategies built from the same recorded fact count once. The element with the most
weight wins if it has enough (3, or all that was available) and a clear lead (1.5 times the next). It is `exact` when
the first strategy the step had agrees, `fallback` (healed, with a `replay.healed` event) when only others do.

The winner must still fit what was recorded about it: its role and accessible name (or its text). When nothing fits,
the step waits and looks again until `record.replay_timeout_ms`; nothing is clicked or typed until the element is
found, and no step that acts is ever repeated.

```toml
[record]
replay_timeout_ms = 10000   # how long a step looks for its element or its address (500-120000)
replay_max_steps = 200      # longest script that is saved or run (at most 1000)
```

### Running

Each step goes through the same tool dispatch as the agent's own calls, as the same caller: the tool filter, the
session lease, pacing, pauses, secret rules and wall detection all apply, and every step is written to the action
log, marked as a replay. A run stops at the first step that cannot go on and says which step and why. The result says
whether the failed step acted (`acted`, or `may_have_acted` when it was sent and failed on the way) and lists the
steps not run, so the agent can look at the page and carry on by hand.

A script file is checked strictly whenever it is read: format and version, known fields only, at most
`record.replay_max_steps` steps and 1 MiB, known step tools, each step's arguments checked by the tool's own rules,
parameters declared and used, and no key given twice in any object (`REPLAY_SCRIPT_INVALID`).

Events: `replay.started`, `replay.step`, `replay.healed`, `replay.failed`, `replay.done`.

## Error codes

| code | when |
|---|---|
| `RECORDING_UNAVAILABLE` | the action log is off, or there is no recording |
| `RECORDING_NOT_ACTIVE` | the session records no DOM, or is not running |
| `RECORDING_LIMIT` | the session's recording reached its size limit |
| `TRACE_TOO_LARGE` | a trace export grew past `record.export_max_mb` |
| `EXPORT_PATH_DENIED` | the export path cannot be used (it exists, or its folder does not), or the session has no export folder |
| `EXPORT_FAILED` | the archive could not be written |
| `REPLAY_NOT_FOUND`, `REPLAY_EXISTS` | no script of that name; a script of that name exists (use `--force`) |
| `REPLAY_SCRIPT_INVALID` | the script file fails the checks above |
| `REPLAY_PARAM_MISSING`, `REPLAY_PARAM_INVALID` | a declared parameter was not given; a parameter is unknown or its value is not allowed |
| `REPLAY_LOCATOR_NOT_FOUND`, `REPLAY_LOCATOR_AMBIGUOUS` | a step's element was not found; more than one matched |
| `REPLAY_UNEXPECTED_PAGE` | the page is not the one the script expects, before or after a step |
| `REPLAY_SECRET_DENIED` | a step's secret was refused (the step's own code says why) |
| `REPLAY_PAUSED`, `REPLAY_WALL` | the session was paused; a wall needs a person |
| `REPLAY_STEP_FAILED` | the step's own tool call failed (its error is included) |

See [Errors](errors.md) for every code.
