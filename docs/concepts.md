# Concepts

This page explains the ideas the rest of the documentation relies on: the service and the other
ways the browser engine runs, sessions, tabs, profiles, snapshots and refs, the result every tool
returns, the split between the operator and agents, and events.

## Service

The browser engine (the part that starts browsers and runs tools) runs in one of three places.

| How | Started by | Sessions live | Who can use them |
|---|---|---|---|
| The background service | `reya-browser start`, `reya-browser daemon`, or a service manager ([service.md](service.md)) | until closed, idle or the service stops | any number of agents over the HTTP API and the SDKs, and the operator through the CLI and dashboard |
| An MCP process | the MCP client, as `reya-browser mcp` | as long as the client stays connected | the one MCP client that started it |
| A one-shot command | `reya-browser open …` and the other tool commands | as long as the command runs | that command |

The background service (also called the daemon) is the only one that serves the HTTP API, the
dashboard, metrics, webhooks, the warm pool and multi-node routing. One service runs per data
directory; `reya-browser status` says whether it runs and where it listens.

An MCP process and a one-shot command never talk to the background service: each runs its own
engine in its own process, with the same configuration, vault and profiles on disk. They can run
beside the service. A persistent profile can still be open in only one browser at a time, so a
profile in use by one of them is refused to the others with `PROFILE_IN_USE`.

## Sessions

A session is one browser (its own Chrome process) with its own profile directory, tabs, network
log, console and event log. Sessions are created by `session` with `action: "create"`, or
implicitly: a tool call that names no session uses the caller's current session and starts one
when there is none.

- **Names.** A session has an id (`s_` and six characters, such as `s_jg3nqn`) and a name: the
  one you gave, or its id. Names are 1 to 64 letters, digits, `_` or `-`. Pass `session` on every
  call to work with several sessions at once.
- **Leases.** A session is leased to the agent that created it. Other agents' driving calls are
  refused with `SESSION_LEASED` while the owner is alive. With `sessions.private_reads` reads are
  refused too. `session` with `action: "release"` gives the lease up and keeps the session open
  for another agent; `action: "renew"` extends it. A lease lapses after `sessions.lease_ttl`
  without a call.
- **Ending.** An MCP connection that closes, or an HTTP client that is ended or expires, closes
  the sessions it still holds; released sessions stay. A session idle for
  `sessions.idle_timeout` is closed. At the limit of `sessions.max` running sessions, a session
  idle for at least `sessions.evict_after` may be closed to make room; otherwise creation fails
  with `SESSION_LIMIT`.
- **Window.** A session is headless or headed (with a window). `browser.headless` sets the
  default (`auto`: a window when a display exists); a session may choose when it is created.

The defaults for these keys are in [configuration.md](configuration.md#sessions).

## Tabs

Each session has tabs with short ids (`t1`, `t2`, …). Page tools work on the session's current
tab unless `tab` names another. Popups the page opens (a "Sign in with …" window, for example)
are followed automatically, and the result says when the agent moved to another tab and back.
Tabs opened outside the agent are reported but not followed. `tabs` lists, switches, opens and
closes tabs; see [tools.md](tools.md#tabs).

## Profiles

A profile is the browser's user data directory: cookies, storage and sign-ins.

- **Throwaway** (the default): a fresh profile for the session, deleted when it closes.
- **Persistent**: a named profile kept in the data directory, which stays signed in between
  sessions. Create and manage them with the `profile` tool, open one with
  `session` `{"action":"create","profile":"acme"}` or `open` with `profile`, and sign in to it
  yourself with `reya-browser login PROFILE URL`.

With `stealth.identity` on (the default), every session presents a consistent persona: language,
time zone, window and screen. A persistent profile keeps its persona in `persona.json` and shows
the same one at every start; a throwaway session gets its own, which is never stored. See
[stealth.md](stealth.md).

## Snapshots and refs

A snapshot is the page read as an accessibility tree, in compact text:

```text
# Example Domain · https://example.com/ · t2 · snap 1 · interactive
# viewport 1360×773 · scroll 0/803 (top) · 1 refs
link "Learn more" @e1
```

- The header names the title, address, tab, snapshot number and mode, then the viewport and
  scroll position.
- Each element an agent can act on gets a ref, `@e1`, `@e2` and so on. Pass a ref as `target`
  to `click`, as a key of `fill`'s `fields`, and so on. CSS selectors and `text=Label` work too.
- `snapshot` has two modes: `interactive` (the default: what can be acted on) and `full` (all
  text). `scope` and `query` narrow it; `max_tokens` caps its size.
- When several elements share a name, each gets a hint that tells them apart: the label of its
  section (`in:"Billing"`), its `id:` or `testid:`, or, for an element in a table cell, the
  header of its column (`col:"Agent Copy"`). In `full` mode every element in a table cell
  carries its column, and a row that holds elements prints its cells in order, empty ones
  included, with the elements under it:

  ```text
  row: 34567 | Acme LLC | | PDF:
    link "34567" @e3 col:"Policy No"
    link "PDF" @e4 col:"Agent Copy"
  ```
- An element that is no control but listens for clicks itself has a ref too, unless an element with a ref is
  inside or around it. A heading, a row or cell, a table, a list, a dialog or a section of the page keeps
  its role and what it holds; any other element is printed as `clickable`, with its text. `text=` still
  means the text itself inside a row or a table that listens as a whole.

  ```text
  clickable "Reports" @e2
  heading "Billing" @e5 [h3]
  row @e6: 34567 | Acme LLC | Open
  ```
- A form control that is hidden and has something drawn in its place (a styled checkbox, radio,
  select, date or file input) is listed where that stand-in is, with its own role, state and value
  (`radio "Yes" @e5 [checked]`). The stand-in is a visible label, a box around or beside the control
  that takes clicks, or what a transparent control lies over. `click`, `check` and `fill` on the ref
  go to it, as a person would; a click there adds a `clicked_stand_in` notice. A hidden control with
  nothing in its place is not listed, nor is one beside a widget that replaces it (the widget is).
- A native `<select>` lists its options on its own line, open or closed, since the browser draws their
  list outside the page. Pass the text of one to `fill`; the options have no refs. A list that is long
  is shortened, and says how many options there are: a snapshot with the select as its `scope` prints
  each on a line, whole. A select that shows its options in the page (`multiple`, `size`) and a custom
  dropdown list them as elements with refs instead.

  ```text
  combobox "Deductible" @e6 [collapsed] = "$500" options:"$250|$500|$1,000 [disabled]"
  combobox "State" @e7 [collapsed] options:"Alabama|Alaska|…|Iowa" (15 of 51; snapshot scope=@e7 for all)
  ```
- A text field shows its placeholder when its name does not say the same, and `[readonly]` when nobody can
  type in it. For a native `<input>` or `<textarea>` that is a real `readonly` attribute, whatever the field's
  role: the browser ignores `aria-readonly` there, and so do `fill` and `wait`. On an element that is not a
  native field (`role="textbox"`), `aria-readonly="true"` means locked. `fill` refuses a locked field with
  `NOT_EDITABLE`.

  ```text
  combobox "Search" @e8 placeholder:"Enter name or code"
  textbox "Reference" @e9 [readonly] = "AB-12345"
  ```
- Actions return what changed: by default a diff against the previous snapshot (`observe:
  "diff"`), or a whole snapshot (`"snapshot"`), or nothing (`"none"`). A new `snapshot` call is
  rarely needed.
- Refs belong to the tab whose snapshot listed them. A ref from a removed element, a replaced
  document or another tab is refused with `STALE_REF`; take a new snapshot.

Prefer `snapshot` (structure) and `read` (article text) to `screenshot`: text is cheaper and
works with every model.

## Results

Every tool returns the same envelope. Over HTTP and with `--json` it is JSON; MCP clients and the
CLI show a compact text rendering of the same result.

| Field | Meaning |
|---|---|
| `ok` | `true` when the call succeeded |
| `session`, `tab`, `url`, `title` | where the call ended |
| `changed` | whether the call changed the page |
| `cursor` | the newest event number the caller has seen; pass it to `events` as `since` |
| `notices` | events since the caller's previous call: each has `type`, `text` and optionally `seq` and `tab` |
| `snapshot` | the observation: `kind`, `refs` (how many), `text`, `truncated` |
| `data` | tool-specific structured output |
| `text` | pre-rendered text for tools that return content (`read`, `network`, `console`, `events`) |
| `artifacts` | files the call produced: `kind`, and some of `id`, `path`, `bytes`, `mime` |
| `image` | an inline image (`mime`, base64 `data`), for screenshots, in the HTTP API's JSON |
| `error` | when `ok` is false: `code`, `message` and optionally `hint` |

A failure carries a stable `code` that programs can branch on and a `hint` that says what to do
next:

```json
{"ok":false,"session":"s_jg3nqn","tab":"t2","url":"https://example.com/","changed":false,
 "error":{"code":"STALE_REF","message":"@e9 is not a ref of this tab",
          "hint":"Refs belong to the tab whose snapshot listed them. Take a new snapshot of this tab and use its refs."}}
```

Every code is listed in [errors.md](errors.md). Over HTTP, a failure that describes what happened
on the page (an element not found, a wait that timed out) is answered with status 200 and
`ok: false`; only problems with the request, the caller or the service get another status (see
[http-api.md](http-api.md)). The fields of `data` differ by tool and are not yet a stable
contract (see [versioning.md](versioning.md)).

## Operator and agent

Reya Browser separates the person who runs it, the operator, from the agents that drive it.

- **Agents** use the tools: over MCP, over the HTTP API with the agent token (`api-token` in the
  data directory), or with an API key from another machine. No tool gives them a secret's value
  (the limits are in [secrets.md](secrets.md#what-never-reaches-the-model)), and
  they cannot add secrets, sign in to the dashboard, read recordings, change webhooks or stop the
  service.
- **The operator** uses the CLI and the dashboard on the service's machine, with the operator
  token (`operator-token` in the data directory). Operator actions include answering secret
  requests, pausing and taking over sessions, forced closes, recordings and replays, metrics,
  webhooks and stopping the service.

Both token files are created on the service's first start, mode `0600`. The HTTP API refuses the
operator token on agent routes (`OPERATOR_ONLY` and `AGENT_ONLY` say which token a route takes),
and by default accepts each token only from this machine. API keys always have the agent role;
see [remote-access.md](remote-access.md). Secrets are covered in [secrets.md](secrets.md), pauses
and takeover in [human-in-the-loop.md](human-in-the-loop.md).

## Events

Everything notable in a session (a tab opened, a dialog waiting, a download finished, a request
failed, a pause) is published once as an event. Every event has the same envelope: `seq` (a
global, increasing sequence number), `session` (the session id, empty for service-wide events),
`tab` (when there is one), `type` (a dotted name such as `tab.opened` or `download.done`), `ts`
(when it was stored) and `data` (the type's own payload).

Agents meet events in three ways:

- **Notices** on every result: the events since the caller's previous call, as one line each.
  The text rendering shows at most eight and collapses the rest into a line that says how to
  read them.
- **The `events` tool**: read the session's events after a cursor (`since`), filtered by type
  globs such as `tab.*`, optionally waiting up to `wait_ms` for new ones.
- **A stream** over HTTP: `GET /v1/sessions/{id}/events` sends Server-Sent Events, resumable with
  `Last-Event-ID` (see [http-api.md](http-api.md)).

The cursor in each result is the newest sequence number the caller has seen, so an agent that
missed notices can catch up with `events` from that cursor. Events a person caused under a
private pause are never shown to agents. The operator can send selected events to webhooks; see
[observability.md](observability.md).
