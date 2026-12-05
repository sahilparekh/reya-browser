# Tools

This page lists every tool the service serves to agents: what it does, its arguments, its command-line form and examples, and the result envelope every tool answers with. The same tools are served over MCP, over the HTTP API (`POST /v1/{tool}`) and as `reya-browser <tool>` commands, from one registry.

The reference below is generated from that registry by `go run ./docs/gen` and checked in CI, so it matches the code. The machine-readable form, with the full JSON schemas, is [api/surface.json](api/surface.json) (and [../sdk/catalog.json](../sdk/catalog.json) for the SDKs).

How to read it:

- **Arguments** are the tool's JSON input. Unknown arguments are refused with `INVALID_PARAMS`. Nested members are shown as `name.member`, members of array items as `name[].member`.
- **Hints** map onto MCP tool annotations. A read-only tool changes nothing; for tools with an `action` argument, some actions may be read-only while the tool as a whole is not. The SDKs repeat a call refused with `RATE_LIMITED` only for read-only or idempotent tools.
- **Command line:** every argument is also a flag (`--snake_case` or `--kebab-case`); objects and arrays take inline JSON, `@file.json` or `-` for standard input, and `--args` passes the whole argument object as JSON. See [cli.md](cli.md#tool-commands).
- **Results:** every tool returns the envelope described at the end of this page. The tool-specific `data` member is not described by a schema and is experimental: see [versioning.md](versioning.md).
- **Errors:** a failed call carries an error `code`, a `message` and a `hint`. Every code is listed in [errors.md](errors.md).
- **Batch step numbers:** a `batch` result lists its steps in `data.steps`, each with a `step` number that counts from 0 (the first step is `"step": 0`), and the `BATCH_ABORTED` message names the failed step with the same zero-based number ("Step 0 (click) failed: …"). The progress messages sent while a batch runs count from 1 ("step 1/3: click"). So `"step": 2` in the data and "Step 2" in the error are the third step, shown as "step 3/3" in progress.

<!-- BEGIN GENERATED: tools (docs/gen; do not edit by hand) -->

| Tool | Title | Read-only | Destructive | Idempotent |
|---|---|---|---|---|
| [`open`](#open) | Open URL | no | no | no |
| [`snapshot`](#snapshot) | Page snapshot | yes | no | no |
| [`click`](#click) | Click | no | no | no |
| [`fill`](#fill) | Fill form fields | no | no | no |
| [`act`](#act) | Other input | no | no | no |
| [`batch`](#batch) | Run steps | no | no | no |
| [`wait`](#wait) | Wait for condition | yes | no | no |
| [`screenshot`](#screenshot) | Screenshot | yes | no | no |
| [`read`](#read) | Read page content | yes | no | no |
| [`eval`](#eval) | Run JavaScript | no | no | no |
| [`tabs`](#tabs) | Tabs and popups | no | no | no |
| [`dialog`](#dialog) | Answer browser dialog | no | no | no |
| [`downloads`](#downloads) | Downloads | yes | no | no |
| [`network`](#network) | Network traffic | no | no | no |
| [`console`](#console) | Console messages | yes | no | no |
| [`events`](#events) | Event log | yes | no | no |
| [`session`](#session) | Browser sessions | no | no | no |
| [`profile`](#profile) | Login profiles | no | yes | no |
| [`secret`](#secret) | Vault secrets | no | no | no |
| [`human`](#human) | Hand off to a human | no | no | no |
| [`record`](#record) | Record and replay | no | yes | no |

## open

**Open URL.** Open a URL (or go back, forward, reload) and return the page snapshot. Starts a session if none runs.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `go` | string | no | History step instead of a URL. One of `back`, `forward`, `reload`. |
| `headless` | boolean | no | No window; only when this call starts the session |
| `max_tokens` | integer | no | Max output tokens (default 3000). From 1 to 20000. |
| `new_tab` | boolean | no | Open in a new tab |
| `observe` | string | no | What to return. One of `diff`, `snapshot`, `none`. |
| `pace` | string | no | Slower pacing for this call. One of `standard`, `strict`. |
| `profile` | string | no | Saved login profile to use |
| `session` | string | no | Session name |
| `url` | string | no | URL to load |
| `wait_until` | string | no | Load state to wait for (default load). One of `load`, `domcontentloaded`, `networkidle`, `none`. |

Command line: `reya-browser open [url] [--flag value …] [--json]` (also `navigate`).

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser open https://example.com` | `{"url":"https://example.com"}` |
| `reya-browser open https://app.test/login --profile acme` | `{"url":"https://app.test/login","profile":"acme"}` |
| `reya-browser open --go back` | `{"go":"back"}` |

## snapshot

**Page snapshot.** Read the page as an accessibility tree with @e refs for interactive elements. Cheap text, no pixels.

Hints: read-only, reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `max_tokens` | integer | no | Max output tokens (default 3000). From 1 to 20000. |
| `mode` | string | no | interactive (default) or full (all text). One of `interactive`, `full`. |
| `query` | string | no | Only nodes matching this text |
| `scope` | string | no | Only this element's subtree |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |

Command line: `reya-browser snapshot [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser snapshot` | `{}` |
| `reya-browser snapshot --query Invoice --mode full` | `{"query":"Invoice","mode":"full"}` |

## click

**Click.** Click an element by @ref (or CSS/text selector) and return what changed.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `button` | string | no | Mouse button (default left). One of `left`, `right`, `middle`. |
| `count` | integer | no | 2 for a double click. From 1 to 3. |
| `humanize` | string | no | Input style. One of `off`, `fast`, `careful`. |
| `modifiers` | array of string | no | Keys held down |
| `new_tab` | boolean | no | Open the link in a new tab |
| `observe` | string | no | What to return. One of `diff`, `snapshot`, `none`. |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `target` | string | yes | Element: @ref, CSS selector or text=Label |

Command line: `reya-browser click [target] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser click @e5` | `{"target":"@e5"}` |
| `reya-browser click 'text=Sign in' --button right` | `{"target":"text=Sign in","button":"right"}` |

## fill

**Fill form fields.** Set one or many form fields in one call (text, select, checkbox, radio, date, file) and optionally submit. Type secrets as &lt;secret&gt;NAME&lt;/secret&gt;.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `append` | boolean | no | Add to existing text, don't replace |
| `fields` | object of string or number or boolean or array | no | Many at once, filled in order: {@ref: value} |
| `humanize` | string | no | Input style. One of `off`, `fast`, `careful`. |
| `observe` | string | no | What to return. One of `diff`, `snapshot`, `none`. |
| `session` | string | no | Session name |
| `submit` | string | no | Then click this @ref, or enter |
| `tab` | string | no | Tab id |
| `target` | string | no | One field to set (@ref or selector) |
| `value` | string or number or boolean or array of string | no | For target: text, true/false (checkbox), or list (options, file paths). A &lt;secret&gt; goes in whole; only a 4-8 character one-time code goes into single-character boxes, where the page may show it a character at a time (codes are short-lived) |

Command line: `reya-browser fill [target] [value] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser fill @e3 'Acme Ltd'` | `{"target":"@e3","value":"Acme Ltd"}` |
| `reya-browser fill --fields '{"@e3":"ops@acme.test","@e4":"<secret>ACME_PASS</secret>","@e6":true}' --submit @e5` | `{"fields":{"@e3":"ops@acme.test","@e4":"<secret>ACME_PASS</secret>","@e6":true},"submit":"@e5"}` |

## act

**Other input.** Other input: press keys, type raw keystrokes, hover, scroll, drag-and-drop, focus, or move/click the mouse at x,y.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | Input to perform. One of `press`, `type`, `hover`, `scroll`, `drag`, `focus`, `mouse`. |
| `amount` | integer | no | scroll: pixels (default one screen). At least 1. |
| `direction` | string | no | scroll direction (default down). One of `up`, `down`, `left`, `right`. |
| `humanize` | string | no | Input style. One of `off`, `fast`, `careful`. |
| `keys` | string | no | press: e.g. Enter, Control+A |
| `mouse` | string | no | mouse: event (default move). One of `move`, `down`, `up`, `click`. |
| `observe` | string | no | What to return. One of `diff`, `snapshot`, `none`. |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `target` | string | no | Element (default: focused) |
| `text` | string | no | type: text; &lt;secret&gt;NAME&lt;/secret&gt; allowed |
| `to` | string | no | drag: drop target |
| `x` | number | no | mouse: viewport x. At least 0. |
| `y` | number | no | mouse: viewport y. At least 0. |

Command line: `reya-browser act [action] [target] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser act press --keys Enter` | `{"action":"press","keys":"Enter"}` |
| `reya-browser act type @e4 --text hello` | `{"action":"type","target":"@e4","text":"hello"}` |
| `reya-browser act hover @e9` | `{"action":"hover","target":"@e9"}` |
| `reya-browser act scroll --direction down` | `{"action":"scroll","direction":"down"}` |
| `reya-browser act drag @e3 --to @e8` | `{"action":"drag","target":"@e3","to":"@e8"}` |
| `reya-browser act focus @e4` | `{"action":"focus","target":"@e4"}` |
| `reya-browser act mouse --x 200 --y 140 --mouse click` | `{"action":"mouse","x":200,"y":140,"mouse":"click"}` |

## batch

**Run steps.** Run open/snapshot/click/fill/act/wait/tabs/dialog steps in order in one call, observing once at the end; stops at the first error.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `continue_on_error` | boolean | no | Keep going after a failed step (a refused secret still stops) |
| `humanize` | string | no | Input style. One of `off`, `fast`, `careful`. |
| `session` | string | no | Session name |
| `steps` | array of object | yes | Steps to run. 1 to 50 items. |
| `steps[].args` | object | no | That tool's arguments |
| `steps[].tool` | string | yes | Tool to run. One of `open`, `snapshot`, `click`, `fill`, `act`, `wait`, `tabs`, `dialog`. |

Command line: `reya-browser batch [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser batch --steps '[{"tool":"click","args":{"target":"@e5"}},{"tool":"fill","args":{"fields":{"@e7":"Acme"}}}]'` | `{"steps":[{"tool":"click","args":{"target":"@e5"}},{"tool":"fill","args":{"fields":{"@e7":"Acme"}}}]}` |

## wait

**Wait for condition.** Wait for a URL/title/text/element condition, a request, network idle, a download, a popup, or a fixed time.

Hints: read-only, reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `for` | string | yes | Condition to wait for. One of `url`, `title`, `text`, `element`, `gone`, `request`, `network_idle`, `download`, `popup`, `time`. |
| `match` | string | no | Comparison (default contains). One of `contains`, `equals`, `not_contains`, `not_equals`, `glob`, `regex`. |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `timeout_ms` | integer | no | Max wait in ms (default 30000). From 0 to 3.6e+06. |
| `value` | string | no | Pattern, @ref, download id, or ms |

Command line: `reya-browser wait [for] [value] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser wait url /dashboard` | `{"for":"url","value":"/dashboard"}` |
| `reya-browser wait download dl1` | `{"for":"download","value":"dl1"}` |

## screenshot

**Screenshot.** Image of the viewport, full page or an element. Secret text is masked, but not text in canvas, images or video. Prefer snapshot.

Hints: read-only, reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `format` | string | no | Default jpeg (png for an element). One of `png`, `jpeg`, `webp`. |
| `full_page` | boolean | no | Whole page, not just the viewport |
| `marks` | boolean | no | Draw @ref labels on elements |
| `quality` | integer | no | jpeg/webp quality. From 1 to 100. |
| `save` | boolean | no | Also save to a file |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `target` | string | no | Capture only this element |

Command line: `reya-browser screenshot [target] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser screenshot` | `{}` |
| `reya-browser screenshot --full-page --marks` | `{"full_page":true,"marks":true}` |
| `reya-browser screenshot @e4 --format png --save` | `{"target":"@e4","format":"png","save":true}` |

## read

**Read page content.** Get the page or an element as markdown, text, links or HTML to read content. Not for finding things to click.

Hints: read-only, reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `format` | string | no | Output format (default markdown). One of `markdown`, `text`, `links`, `html`. |
| `max_tokens` | integer | no | Max output tokens (default 3000). From 1 to 20000. |
| `save` | boolean | no | Save all to a file, return the path |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `target` | string | no | Read only this element |

Command line: `reya-browser read [format] [--flag value …] [--json]` (also `extract`).

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser read` | `{}` |
| `reya-browser read links --target @e12` | `{"format":"links","target":"@e12"}` |

## eval

**Run JavaScript.** Run JavaScript in the page and return its JSON result. Escape hatch; prefer snapshot, read and click. It taints the page's sites: no secret is typed there for the rest of the session.

Hints: reaches the open web.

| Argument | Type | Required | Description |
|---|---|---|---|
| `expression` | string | yes | JavaScript expression; may await; el is the target element |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id |
| `target` | string | no | Element bound to el |
| `timeout_ms` | integer | no | Abort after this many ms (default 5000). From 1 to 60000. |
| `world` | string | no | Default isolated; main sees page globals, detectable. One of `isolated`, `main`. |

Command line: `reya-browser eval [expression] [--flag value …] [--json]` (also `evaluate`).

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser eval 'document.title'` | `{"expression":"document.title"}` |
| `reya-browser eval el.value --target @e4` | `{"expression":"el.value","target":"@e4"}` |

## tabs

**Tabs and popups.** List, switch, open or close tabs and popups, or set popup follow mode. switch shows the tab and brings its window to the front.

Hints: reaches the open web. Read-only actions: `list`. Destructive actions: `close`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | What to do. One of `list`, `switch`, `new`, `close`, `follow`. |
| `follow` | string | no | follow: auto switches to new popups. One of `auto`, `off`. |
| `session` | string | no | Session name |
| `tab` | string | no | Tab id such as t2 (switch, close) |
| `url` | string | no | new: URL to open |

Command line: `reya-browser tabs [action] [tab] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser tabs list` | `{"action":"list"}` |
| `reya-browser tabs switch t2` | `{"action":"switch","tab":"t2"}` |
| `reya-browser tabs new --url https://example.com` | `{"action":"new","url":"https://example.com"}` |
| `reya-browser tabs close t2` | `{"action":"close","tab":"t2"}` |
| `reya-browser tabs follow --follow off` | `{"action":"follow","follow":"off"}` |

## dialog

**Answer browser dialog.** Answer a browser prompt: JS alert/confirm/prompt or a "Sign in with Google" (FedCM) account chooser.

Hints: reaches the open web. Read-only actions: `list`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `account` | string | no | choose: account email or index |
| `action` | string | yes | choose: pick a FedCM account. One of `list`, `accept`, `dismiss`, `choose`. |
| `id` | string | no | Dialog id from the notice (j1, d1) |
| `kind` | string | no | Which dialog (default: the pending one). One of `js`, `fedcm`, `chooser`. |
| `session` | string | no | Session name |
| `text` | string | no | prompt() reply |

Command line: `reya-browser dialog [action] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser dialog list` | `{"action":"list"}` |
| `reya-browser dialog accept` | `{"action":"accept"}` |
| `reya-browser dialog dismiss --id j2` | `{"action":"dismiss","id":"j2"}` |
| `reya-browser dialog choose --kind fedcm --account ops@acme.test` | `{"action":"choose","kind":"fedcm","account":"ops@acme.test"}` |

## downloads

**Downloads.** List finished and in-progress downloads, or get one file's path and content link.

Hints: read-only.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | no | Default list; wait: until it finishes. One of `list`, `get`, `wait`. |
| `id` | string | no | Download id such as dl1 |
| `session` | string | no | Session name |
| `timeout_ms` | integer | no | wait: max ms (default 30000). From 0 to 600000. |

Command line: `reya-browser downloads [action] [id] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser downloads list` | `{"action":"list"}` |
| `reya-browser downloads get dl1` | `{"action":"get","id":"dl1"}` |
| `reya-browser downloads wait dl1` | `{"action":"wait","id":"dl1"}` |

## network

**Network traffic.** Inspect traffic: list/filter requests, get one with headers and body, stats, export HAR, or block/mock/modify requests (route).

Hints: none (it may change the page, the session or stored state). Read-only actions: `list`, `get`, `har`, `stats`, `routes`. Destructive actions: `clear`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | What to do. One of `list`, `get`, `har`, `stats`, `clear`, `route`, `unroute`, `routes`. |
| `body` | boolean | no | get: include the body |
| `filter` | object | no | list: which requests |
| `filter.internal` | boolean | no | Include the browser's own traffic |
| `filter.method` | string | no | HTTP method |
| `filter.scope` | string | no | nav: active tab since its last page load (default); session: all. One of `nav`, `session`. |
| `filter.status` | string | no | 404, 4xx, 2xx-3xx, failed, aborted, download or pending |
| `filter.type` | array of string | no | Resource types, e.g. document, fetch, xhr, script, image |
| `filter.url` | string | no | URL glob or /regex/ |
| `id` | string | no | get: request id such as r14 |
| `max_tokens` | integer | no | Max output tokens (default 3000). From 1 to 20000. |
| `route` | object | no | route: rule to add |
| `route.action` | string | yes | What to do with matches. mock and modify taint the sites they touch: no secret is typed there for the rest of the session. One of `block`, `mock`, `modify`. |
| `route.body` | string | no | mock: response body |
| `route.headers` | object of string | no | mock/modify: headers to set |
| `route.match` | string | yes | URL glob or /regex/ |
| `route.status` | integer | no | mock: HTTP status. From 100 to 599. |
| `route_id` | string | no | unroute: rule id |
| `session` | string | no | Session name |

Command line: `reya-browser network [action] [id] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser network list --filter '{"type":["fetch","xhr"]}'` | `{"action":"list","filter":{"type":["fetch","xhr"]}}` |
| `reya-browser network get r14 --body` | `{"action":"get","id":"r14","body":true}` |
| `reya-browser network har` | `{"action":"har"}` |
| `reya-browser network stats` | `{"action":"stats"}` |
| `reya-browser network clear` | `{"action":"clear"}` |
| `reya-browser network route --route '{"match":"**/analytics/**","action":"block"}'` | `{"action":"route","route":{"match":"**/analytics/**","action":"block"}}` |
| `reya-browser network unroute --route-id q1` | `{"action":"unroute","route_id":"q1"}` |
| `reya-browser network routes` | `{"action":"routes"}` |

## console

**Console messages.** Read console messages and uncaught JavaScript errors from the page.

Hints: read-only.

| Argument | Type | Required | Description |
|---|---|---|---|
| `level` | string | no | Minimum level (default warning). One of `error`, `warning`, `info`, `debug`. |
| `session` | string | no | Session name |
| `since` | integer or string | no | Cursor, or nav: since the last navigation. At least 0. |

Command line: `reya-browser console [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser console --level error` | `{"level":"error"}` |

## events

**Event log.** Read the session's event log after a cursor (navigations, tabs, dialogs, downloads, pauses …) to catch up on missed notices.

Hints: read-only.

| Argument | Type | Required | Description |
|---|---|---|---|
| `session` | string | no | Session name |
| `since` | integer | no | Cursor from an earlier result. At least 0. |
| `types` | array of string | no | Type globs such as tab.* or download.done |
| `wait_ms` | integer | no | Wait up to this many ms for new events. From 0 to 60000. |

Command line: `reya-browser events [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser events --since 1830` | `{"since":1830}` |
| `reya-browser events --types 'download.*' --wait-ms 5000` | `{"types":["download.*"],"wait_ms":5000}` |

## session

**Browser sessions.** Create, list, inspect, configure or close browser sessions; each is its own Chrome with its own profile.

Hints: none (it may change the page, the session or stored state). Read-only actions: `list`, `get`. Destructive actions: `close`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | What to do; release keeps it open for others. One of `create`, `list`, `get`, `close`, `configure`, `release`, `renew`. |
| `block` | array of string | no | Resource kinds to block |
| `engine` | string | no | Browser engine (default chrome). One of `chrome`. |
| `headless` | boolean | no | Run without a window |
| `humanize` | string | no | create: input style. One of `off`, `fast`, `careful`. |
| `lease_ttl_s` | integer | no | create, renew: lease seconds. From 1 to 7200. |
| `locale` | string | no | create: e.g. de-DE |
| `name` | string | no | Session name (default: current) |
| `permissions` | object of string | no | Per permission, e.g. geolocation |
| `profile` | string | no | Saved profile (default: throwaway) |
| `proxy` | string | no | create: proxy URL, login only as &lt;secret&gt;NAME&lt;/secret&gt;; off: none |
| `proxy_secret` | string | no | create: secret with the proxy login |
| `timezone` | string | no | create: e.g. Europe/Berlin |
| `viewport` | string | no | Size such as 1280x800 |

Command line: `reya-browser session [action] [name] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser session create a --profile acme` | `{"action":"create","name":"a","profile":"acme"}` |
| `reya-browser session list` | `{"action":"list"}` |
| `reya-browser session get` | `{"action":"get"}` |
| `reya-browser session close` | `{"action":"close"}` |
| `reya-browser session configure --block images,fonts` | `{"action":"configure","block":["images","fonts"]}` |
| `reya-browser session release a` | `{"action":"release","name":"a"}` |
| `reya-browser session renew --lease-ttl-s 1800` | `{"action":"renew","lease_ttl_s":1800}` |

## profile

**Login profiles.** Manage saved login profiles: list, inspect, create, clone, rename or delete.

Hints: destructive. Read-only actions: `list`, `get`. Destructive actions: `delete`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | What to do. One of `list`, `get`, `create`, `clone`, `rename`, `delete`. |
| `confirm` | boolean | no | delete: must be true; cannot be undone |
| `name` | string | no | Profile name |
| `to` | string | no | clone, rename: new name |

Actions for a person only (not in the schema; an agent gets `HUMAN_ONLY`): `kill`.

Command line: `reya-browser profile [action] [name] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser profile list` | `{"action":"list"}` |
| `reya-browser profile get acme` | `{"action":"get","name":"acme"}` |
| `reya-browser profile create acme` | `{"action":"create","name":"acme"}` |
| `reya-browser profile clone acme --to acme2` | `{"action":"clone","name":"acme","to":"acme2"}` |
| `reya-browser profile rename acme2 --to acme3` | `{"action":"rename","name":"acme2","to":"acme3"}` |
| `reya-browser profile delete acme3 --confirm` | `{"action":"delete","name":"acme3","confirm":true}` |

## secret

**Vault secrets.** List vault secret names (never values), describe one, or ask the human for one and wait. Use as &lt;secret&gt;NAME&lt;/secret&gt; in fill/act.

Hints: none (it may change the page, the session or stored state). Read-only actions: `list`, `describe`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | What to do. One of `list`, `describe`, `request`. |
| `domains` | array of string | no | request: sites it may be used on |
| `name` | string | no | Secret name in UPPER_SNAKE |
| `purpose` | string | no | request: why, shown to the human |

Actions for a person only (not in the schema; an agent gets `HUMAN_ONLY`): `add`, `remove`, `rm`, `provide`, `log`.

Command line: `reya-browser secret [action] [name] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser secret list` | `{"action":"list"}` |
| `reya-browser secret describe ACME_PASS` | `{"action":"describe","name":"ACME_PASS"}` |
| `reya-browser secret request ACME_PASS --purpose 'Log in to app.test' --domains app.test` | `{"action":"request","name":"ACME_PASS","purpose":"Log in to app.test","domains":["app.test"]}` |

## human

**Hand off to a human.** Hand the browser to a person for a CAPTCHA, 2FA or manual step: pause, wait until handed back, resume or cancel your pause, status, or open a login page until signed in.

Hints: reaches the open web. Read-only actions: `status`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | yes | wait: pause, then block until handed back. One of `pause`, `wait`, `resume`, `status`, `cancel`, `login`. |
| `reason` | string | no | Tell the human what to do |
| `session` | string | no | Session name |
| `timeout_ms` | integer | no | Max wait in ms (default 300000). From 0 to 3.6e+06. |
| `until` | string | no | login: url_contains:X, url_matches:RE, title_contains:X or cookie:NAME (default: page left) |
| `url` | string | no | login: page to open |

Command line: `reya-browser human [action] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser human pause --reason 'Solve the CAPTCHA'` | `{"action":"pause","reason":"Solve the CAPTCHA"}` |
| `reya-browser human wait --timeout-ms 120000` | `{"action":"wait","timeout_ms":120000}` |
| `reya-browser human resume` | `{"action":"resume"}` |
| `reya-browser human status` | `{"action":"status"}` |
| `reya-browser human cancel` | `{"action":"cancel"}` |
| `reya-browser human login --url https://app.test/login --until cookie:sid` | `{"action":"login","url":"https://app.test/login","until":"cookie:sid"}` |

## record

**Record and replay.** Action log, trace zip, replay scripts.

Hints: destructive, reaches the open web. Read-only actions: `log`.

| Argument | Type | Required | Description |
|---|---|---|---|
| `action` | string | no | Default log. One of `log`, `export`, `save`, `run`. |
| `last` | integer | no | Last N |
| `name` | string | no | Script name |
| `params` | object of string | no | Values |
| `session` | string | no | Session name |

Command line: `reya-browser record [action] [name] [--flag value …] [--json]`.

Examples:

| Command line | Arguments (JSON) |
|---|---|
| `reya-browser record log` | `{"action":"log"}` |
| `reya-browser record export` | `{"action":"export"}` |
| `reya-browser record save acme/invoices --params '{"month":"2026-11"}'` | `{"action":"save","name":"acme/invoices","params":{"month":"2026-11"}}` |
| `reya-browser record run acme/invoices --params '{"month":"2026-12"}'` | `{"action":"run","name":"acme/invoices","params":{"month":"2026-12"}}` |

## Result envelope

Every tool answers with this envelope (the JSON form over HTTP and with `--json`; MCP and the command line show a text rendering of it). The `data` member is tool-specific.

### Result

| Field | Type | Always present | Description |
|---|---|---|---|
| `ok` | boolean | yes |  |
| `session` | string | no |  |
| `tab` | string | no |  |
| `url` | string | no |  |
| `title` | string | no |  |
| `changed` | boolean | yes | Changed reports whether the action changed the page. |
| `cursor` | integer | no | Cursor is the event sequence number the caller has now seen; pass it to `events` as since. |
| `notices` | array of Notice | no | Notices are events since the caller's previous call, in order. |
| `snapshot` | Snapshot | no | Snapshot is the page observation returned with the result, if any. |
| `data` | any | no | Data is tool-specific structured output. |
| `text` | string | no | Text, when set, replaces Data in the text rendering with a compact pre-rendered form (for example one line per network request). Some tools (read, network, console, events) return their content only here, so the JSON envelope carries it too. |
| `artifacts` | array of Artifact | no | Artifacts are files the call produced (downloads, HAR, screenshots, exports). |
| `error` | ErrorInfo | no | Error is set when OK is false. |
| `image` | Image | no | Inline image content (a screenshot): its MIME type and base64 data. |

### Notice

| Field | Type | Always present | Description |
|---|---|---|---|
| `seq` | integer | no | Seq is the event's sequence number in the session's event log. |
| `type` | string | yes |  |
| `tab` | string | no |  |
| `text` | string | yes |  |

### Snapshot

| Field | Type | Always present | Description |
|---|---|---|---|
| `kind` | string | yes | Kind is "interactive" or "full" from the snapshot tool, and "full" or "diff" in the observation after an action. |
| `refs` | integer | yes |  |
| `text` | string | yes |  |
| `truncated` | boolean | yes |  |

### Artifact

| Field | Type | Always present | Description |
|---|---|---|---|
| `kind` | string | yes |  |
| `id` | string | no |  |
| `path` | string | no |  |
| `uri` | string | no |  |
| `bytes` | integer | no |  |
| `mime` | string | no |  |

### ErrorInfo

| Field | Type | Always present | Description |
|---|---|---|---|
| `code` | string | yes |  |
| `message` | string | yes |  |
| `hint` | string | no | what the agent should do next |

### Image

| Field | Type | Always present | Description |
|---|---|---|---|
| `mime` | string | yes |  |
| `data` | string (base64) | yes |  |

<!-- END GENERATED: tools -->
