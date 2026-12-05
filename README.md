# Reya Browser

**A lightweight, stealthy, multi-session browser that AI agents can drive.**
One Go binary. Uses the Chrome you already have. Secrets never reach the model.

> ⚠️ **Pre-alpha.** Under active development; nothing below is usable yet.

## What it will do

- **Agent-first interface:** an MCP server with a small set of tools (`open`, `snapshot`, `click`, `fill`, `batch` …),
  compact accessibility snapshots with stable `@eN` refs, and one round trip per action → observation.
- **Multi-session:** isolated sessions and persistent named profiles that stay logged in across runs, with leases so
  agents never take over each other's browsers.
- **Single point of contact:** each session's network traffic, console, downloads and events, queryable live or exported as HAR.
- **Secrets stay out of context:** agents type `<secret>NAME</secret>`. The real value comes from an encrypted local
  vault, is typed only on allowed sites, and is masked in every output, including screenshots. In a screenshot,
  text the page draws into a canvas, an image or a video cannot be recognised and is not masked.
- **Popups, Google sign-in (FedCM), uploads, downloads and dialogs** handled through CDP, with no OS screen automation.
- **Stealthy by design:** real Chrome, clean CDP usage, consistent identity, human-like input, per-session proxies
  whose exit country sets the session's time zone and language.
- **Polite by default:** requests are paced per site and back off when a site answers 429 or 503. Bot checks,
  CAPTCHAs and login walls are recognised and handed to a human, never bypassed.
- **Human in the loop:** pause, live view, takeover and resume for CAPTCHAs, 2FA and logins.
- **macOS and Linux** (Apple Silicon, Intel, x86_64, ARM64).

## Install (planned)

```bash
curl -fsSL https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.sh | sh
claude mcp add reya-browser -- reya-browser mcp
```

## Build from source

```bash
go build ./cmd/reya-browser
go test ./...
./reya-browser doctor            # check the browser, caches, configuration and vault
./reya-browser doctor --stealth  # can pages tell the browser is automated? (about half a minute)
./reya-browser browser install   # only on hosts without Chrome: cache Chrome for Testing
```

`doctor --stealth` starts the browser your configuration would give a session (the same binary, launch flags,
persona, identity hook, input driver and protocol policy) in a temporary profile it removes afterwards, and runs the
built-in detection suite against it. The probe pages are served by a local test site inside the command; nothing
is fetched from other sites, and your profiles are not touched. It runs headless unless you pass `--headed`,
which opens a window instead (on Linux without a display, on a virtual display as configured under `display.*`,
or it says why it cannot). It prints a line per check group with its counts, then every failed check with what the
page observed and whether it is a known limitation; `--json` prints the full report. Exit status: 0 when no check
fails apart from known limitations, 1 when one does, 2 when the browser cannot be started or the run does not
finish within `--timeout` (5 minutes by default). A configured `proxy.default` is not used for the run.

### Headed browsers on Linux servers

A headed (windowed) browser is harder for sites to tell from a person's than a headless one. On a Linux machine
without a display, a headed session gets a virtual X display: Reya Browser starts Xvfb itself (install it with
`apt-get install xvfb`, `dnf install xorg-x11-server-Xvfb`, `pacman -S xorg-server-xvfb` or `apk add xvfb`), sized
like the session's persona screen, and stops it when the last session using it ends. Ask for headed sessions with
`browser.headless = "false"`, or set `display.mode = "virtual"`. Without Xvfb a headed session fails to start with
`DISPLAY_XVFB_NOT_FOUND`; it never falls back to headless. `display.size` (`auto` or e.g. `1920x1080`),
`display.depth` (24) and `display.share` (true) tune it; `reya-browser doctor` shows what headed sessions would use
and `reya-browser status` lists running virtual displays. No window manager is run.

### Dashboard and live view

The background service serves a small web dashboard on its loopback listener (`/ui` on the service's TCP port).
It is plain HTML, CSS and JavaScript built into the binary. It loads nothing from other hosts and needs no build step.
It is the operator's side of the service, for the person at the machine. Agents cannot open it.

```bash
reya-browser dashboard --open          # open the dashboard in your default browser
reya-browser dashboard work --open     # open it on the session "work"
reya-browser dashboard                 # print the sign-in link (only to a terminal)
reya-browser dashboard --signout       # sign every browser out
```

- **Sessions:** every session with its profile, engine, proxy, state, pause and its reason, the agent that holds it,
  and a small picture of its tab.
- **Live view:** watch a session's tab as it happens, in a headless session too. **Take over** pauses the session
  for you, so agents are refused while you work. Your mouse, wheel, keys and pasted text then go to the page.
  **Hand back** resumes the session.
  - **A session that is already paused:** taking control (of a sign-in an agent asked you to finish, say) keeps
    that pause, and its waiting agent carries on once you hand it back. From then on the pause is yours: the
    agent cannot resume it, cancel it or close the session under you.
  - **Privacy:** with `live.private_takeover` the pause also hides the page from agents until it ends.
  - **Letting go without handing back:** if you release control, or close the dashboard, the session stays
    paused, with nobody in control, until someone resumes it. The dashboard, the `session pause` command and the
    agent's `human` status all say so.
  - **`hitl.max_pause`:** when it is set, it bounds such a pause as it bounds others. An expired pause that the
    agent started is lifted; an expired takeover lets the session close once it is idle. A pause never expires
    while a person is in control of it.
- **Secret requests:** answer an agent's request for a secret. The value goes from the form straight to the vault
  (or the session's in-memory secrets) and is never shown again.
- **Vault:** add, change and delete secrets and the sites each may be typed on. No page shows a stored value.

How it is kept from agents:

- **Sign-in:** a browser signs in with a link that works once, within two minutes. Only the operator token makes
  that link, and agents never hold it. The link is printed only to a terminal, or opened in your browser with `--open`.
- **Cookie:** the sign-in sets an HttpOnly, SameSite=Strict cookie for `/ui`. The service keeps its digest in memory
  only, so restarting the service signs every browser out.
- **No tokens:** every dashboard route refuses bearer tokens, the agent token and the operator token alike.
- **Other web pages:** requests from other pages are refused, using `Origin`, `Sec-Fetch-Site` and a custom header.
- **Connections:** the dashboard answers only connections to the loopback listener, unless
  `dashboard.allow_remote = true`.
- **Frames:** live frames go only to the dashboard's WebSocket. They are not events, they are not stored, and no
  tool or agent route returns them.

The live view uses the browser's own screencast, with each frame acknowledged at the configured rate. It does not
resize the page, focus the window or run any script in the page. Configuration:

```toml
[dashboard]
enabled = true          # serve /ui on the service's TCP listener
allow_remote = false    # serve it on non-loopback listeners too

[live]
fps = 10                # frames per second at most (1-30)
quality = 60            # JPEG quality (10-95)
max_width = 1280        # frame size bound, in pixels
max_height = 800
max_viewers = 5         # viewers of one session
private_takeover = true # events captured while you have a session are kept from agents
```

### Webhooks

The service can send selected events to HTTP endpoints you configure, for example to page you when an agent is
waiting for a person. Endpoints are configuration only: no agent tool, agent route or agent command can add,
change, list or test them, and the service has no route that changes them.

```toml
[webhooks]
urls = ["https://hooks.example.com/reya"]   # https (http only to loopback unless allow_http); no user:pass@
events = ["session.*", "stealth.wall"]       # names or globs; empty means the default set
allow_http = false
timeout = "10s"          # one attempt, answer included (1s-60s)
max_attempts = 8         # tries per event (1-20)
queue_size = 1000        # events waiting per endpoint (1-100000)
```

Events that can be sent: `session.created`, `session.ready`, `session.closed`, `session.crashed`, `session.paused`,
`session.resumed`, `session.pause_expired`, `stealth.wall` (a CAPTCHA, bot check or sign-in wall), `download.done`,
`download.failed`, `secret.requested`, `secret.provided`, `display.failed`, `browser.crashed`, `browser.restarted`,
`browser.unresponsive`, `tab.crashed`, `profile.force_closed`. The default set is `session.ready`,
`session.closed`, `session.crashed`, `session.paused`, `session.resumed`, `session.pause_expired`,
`stealth.wall`, `download.done`, `secret.requested`, `display.failed` and `browser.crashed`. High-volume events
(network, console, tabs, leases) cannot be chosen; a pattern that selects nothing that can be sent is refused.

Each delivery is a `POST` whose body is the event exactly as the event bus stored it
(`{"seq","session","tab","type","ts","data"}`), with every secret value already replaced by `[secret:NAME]`; it is
masked once more just before it is sent. Events captured while a person had a session under a private pause are
never sent. Headers:

| header | value |
|---|---|
| `Reya-Signature` | `t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>." + body)>` |
| `Reya-Event-Type` | the event type, or `webhook.test` |
| `Reya-Event-Id` | `<run>-<seq>`, unique across restarts of the service |
| `Reya-Delivery` | random id of the delivery, the same on every retry of it |
| `Reya-Attempt` | attempt number, from 1 |
| `Reya-Webhook-Id` | the endpoint's id (`wh_…`, derived from its URL) |

To verify, compute the HMAC over the exact body bytes with the endpoint's secret, compare it in constant time with
every `v1` value, and refuse times more than five minutes from your clock. Every endpoint has its own secret,
derived from a random key the service keeps in `webhook-key` (mode 0600) in its data directory:

```bash
reya-browser webhook list          # endpoint ids, scheme and host, events
reya-browser webhook secret ID     # the endpoint's secret (whsec_…), for its receiver
reya-browser webhook rotate        # new key: every endpoint's secret changes from its next delivery
reya-browser webhook test ID       # send a signed webhook.test through the running service
```

Secrets are printed only by `webhook secret`; they never appear in logs, errors, `doctor` output or any API answer.
The service shows an endpoint's URL as scheme and host only, since paths and queries often hold tokens;
`config show` hides a URL's user info and query string.

Delivery:

- **Never in the way:** events go into a bounded queue per endpoint and are sent by one worker per endpoint, in
  order. A full queue drops the event and counts it; publishing events and agents' calls never wait for a webhook.
- **Retries:** network errors, timeouts, `408`, `425`, `429` and `5xx` are retried after `1s, 2s, 4s, …` (doubling,
  at most 5 minutes, ±20%), or after `Retry-After` when the endpoint sends one (also at most 5 minutes), until
  `max_attempts`. Other answers are final: `2xx` is delivered, any other `4xx` is refused.
- **Redirects** are never followed: a `3xx` answer is a failed delivery, so an endpoint cannot send deliveries on
  to another host.
- **Answers:** at most 64 KiB of an answer is read, then the connection is dropped; `timeout` bounds the whole
  attempt, so a slow or endless answer cannot hold a worker.
- **Stopping:** a stopping service stops reading events, sends what is queued for up to five seconds without
  further retries, then cancels what is in flight and counts the rest as abandoned. Queues live in memory: events
  not delivered when the service stops are not sent after a restart.
- **Proxies:** deliveries honour the standard `HTTPS_PROXY`/`HTTP_PROXY`/`NO_PROXY` variables of the service.

An operator can see each endpoint's counts and last error with `GET /v1/webhooks`, and send a test with
`POST /v1/webhooks/{id}/test`; both take the operator token.

### Metrics

`GET /metrics` (also `/v1/metrics`) on the service's listener returns Prometheus text format 0.0.4. It takes the
**operator token**, like the other operator routes: the agent token is refused, and so are requests without a
token. Metrics say nothing an agent needs, and the loopback port can also be reached by other local users and by
pages in the browser. A Prometheus job on this machine can read the token from the token file (`reya-browser paths`
shows the data directory):

```yaml
scrape_configs:
  - job_name: reya-browser
    static_configs: [{ targets: ["127.0.0.1:9333"] }]
    authorization: { credentials_file: /path/to/data/operator-token }
```

Families (label values come only from fixed sets; anything else is counted as `other`, and no label ever holds a
URL, a session or profile name, or a secret):

| metric | type | labels |
|---|---|---|
| `reya_build_info` | gauge | `version`, `goos`, `goarch` |
| `reya_start_time_seconds` | gauge | |
| `reya_sessions` | gauge | `state` (`starting`, `ready`, `crashed`, …) |
| `reya_sessions_paused`, `reya_session_limit`, `reya_browser_processes` | gauge | |
| `reya_sessions_started_total`, `reya_sessions_crashed_total` | counter | |
| `reya_sessions_closed_total` | counter | `reason` (`requested`, `idle`, `evicted`, `crashed`, `owner_gone`, `daemon_stop`, `killed`) |
| `reya_pauses_total` | counter | `by` (`agent`, `operator`, `auto`) |
| `reya_pauses_expired_total`, `reya_secret_requests_total`, `reya_display_failures_total` | counter | |
| `reya_walls_total` | counter | `kind` |
| `reya_downloads_total` | counter | `outcome` (`done`, `failed`) |
| `reya_browser_crashes_total`, `reya_browser_restarts_total`, `reya_tab_crashes_total` | counter | |
| `reya_tool_calls_total` | counter | `tool`, `outcome` (`ok`, `error`) |
| `reya_tool_call_duration_seconds` | histogram (5 ms to 30 s) | `tool` |
| `reya_errors_total` | counter | `code` (error codes such as `TIMEOUT`) |
| `reya_webhook_deliveries_total` | counter | `outcome` (`ok`, `retry`, `failed`, `dropped`, `abandoned`) |
| `reya_webhook_endpoints`, `reya_webhook_queue_depth` | gauge | |
| `reya_events_total`, `reya_metrics_events_missed_total`, `reya_webhook_events_missed_total` | counter | |
| `reya_go_goroutines`, `reya_go_heap_bytes` | gauge | |

Tool calls are counted for calls served by the background service's HTTP API; a `reya-browser mcp` process runs its
own browser service and has no metrics endpoint.

### Action log and traces

Every command an agent sends to a session is written to that session's action log. Each entry holds the tool and
action, the arguments as sent, a short summary of the result (its notices, the snapshot's size, a little text),
the time taken, the tab, the address before and after, and how each element it acted on can be found again (test
id, label, placeholder, name, text, a CSS path, an XPath, its frame and shadow hosts, and its place on the screen).
Small screenshots before and after each action that changes the page are optional.

Everything in the log goes through the same masking as what agents see, before it is written. A secret typed as
`<secret>NAME</secret>` is stored as that placeholder, never as its value. Screenshots are taken through the masked
screenshot path; when it cannot mask a page, the entry says the picture was skipped. While a person has a session
under a private pause (signing in, or holding a takeover), entries record only the tool, its arguments and that
the page was private: no address, title, target or picture.

```toml
[record]
enabled = true          # write the action log
thumbs = "off"          # off | after | both: screenshots after (and before) page-changing actions
locators = true         # find-again data for each element an action targets
retention_days = 7      # recordings older than this are deleted (0 keeps them)
max_session_mb = 256    # a session's log stops growing past this; a record.limit event says so
export_max_mb = 1024    # largest trace archive
keep_network = "meta"   # off | meta | bodies: the network log saved beside the recording when a session ends
```

Recordings live under `<data>/recordings/<session-id>/`: `meta.json`, `actions.jsonl` (one entry per line),
`thumbs/` and, after the session ends, `network.har`. Folders are `0700` and files `0600`.

A trace is one zip of a session's action log, screenshots, network log (HAR, masked) and events, with a
`manifest.json`:

```bash
reya-browser trace list
reya-browser trace log work --last 20
reya-browser trace export work --out run.reyatrace.zip   # --bodies adds text response bodies; --no-thumbs
```

With the background service running, `trace export` asks it, so a live session's network log and events are
included, and every entry is masked again on the way out (a secret added since the entry was written is hidden
too). Otherwise it reads the files on disk as they are: they were masked when they were written, but without the
service nothing masks them again. The operator API has the same:
`GET /v1/recordings`, `GET /v1/sessions/{id}/actions?last=N` (or `?after=SEQ&limit=N`),
`GET /v1/sessions/{id}/thumbs/{file}` and `POST /v1/sessions/{id}/export` (a zip; `?bodies=true`, `?thumbs=false`).
All take the operator token. The dashboard's session page shows the log as it grows.

Agents get two actions of the `record` tool: `record` (or `action: "log"`) returns the last entries of their
session, and `action: "export"` writes a trace into the session's export folder and returns its path. Each logged
command is also published as an `action.done` event, kept apart from the session's other events: event
streams carry it only when it is asked for by name (`types: ["action.done"]`). Error codes:
`RECORDING_UNAVAILABLE` (the log is off or there is no recording), `RECORDING_LIMIT`, `TRACE_TOO_LARGE`,
`EXPORT_PATH_DENIED`, `EXPORT_FAILED`.

What a person does in the live view during a takeover is not logged.

## Responsible use

Reya Browser is for automating your own accounts and workflows, testing, research and accessibility. Read the
[acceptable use policy](ACCEPTABLE_USE.md) before you use it.

## License

[Apache-2.0](LICENSE)

IP Geolocation by DB-IP (https://db-ip.com): the country database used to match a proxied session's time zone and
language to its exit country is DB-IP's IP to Country Lite (CC BY 4.0); `reya-browser licenses` prints the notices.
A proxied session learns its exit address from the proxy check (`proxy.check_url`, by default https://api.ipify.org).
When that gives none, it asks your own `proxy.check_url` if you set one; otherwise, only with `geo.mode = "auto"` and
`proxy.check` not off, it asks the public echo services https://api.ipify.org and https://checkip.amazonaws.com
through the proxy. With `geo.mode = "offline"`, or `proxy.check = "off"` and no `proxy.check_url`, nothing is asked.
