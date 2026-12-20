# Human in the loop

This page covers how a person steps into a session an agent is driving: pauses, takeover and the live view in the
dashboard, sign-in flows, and what happens when a page shows a CAPTCHA, a bot check or a login wall.

Reya Browser has no CAPTCHA solver and does not try to get around bot checks or login walls. When a page needs a
person, the session is handed to a person.

## Pauses

A paused session refuses an agent's driving calls (`SESSION_PAUSED`) until the pause ends. By default the agent can
still read the page (snapshots, reads, screenshots) while paused; `hitl.agent_reads_while_paused = false` refuses
reads too. A pause can be started by the agent, by the operator, or automatically (a wall with
`walls.on_detect = "pause"`).

### From the agent: the human tool

An agent hands the browser to a person with the [`human` tool](tools.md#human):

| action | what it does |
|---|---|
| `pause` | pause the session for a person, with a `reason` telling them what to do |
| `wait` | pause, then block until the person hands it back (or `timeout_ms`, default 300000, passes: `HUMAN_TIMEOUT`) |
| `resume` | end the agent's own pause when it no longer needs the person |
| `cancel` | end the agent's own pause, saying it gave up on the person (`session.resumed` carries `cancelled: true`) |
| `status` | say whether the session is paused, by whom and why |
| `login` | open `url` and wait until the person has signed in (see [Signing in](#signing-in)) |

```bash
reya-browser human wait --reason 'Solve the CAPTCHA, then hand the session back' --timeout-ms 600000
```

An agent may resume or cancel only a pause it started. A session that was paused already is not paused twice: the
agent waits for that pause like everyone else.

### From the operator

The person at the machine controls pauses with the operator token, from the terminal or the dashboard:

```bash
reya-browser session pause work --reason 'Checking the order before it is sent'
reya-browser session pause work --private     # also hide the page from the agent
reya-browser session resume work
reya-browser session takeover work            # pause and bring the window to the front
reya-browser session handback work            # end the takeover; the agent carries on
```

`pause` stops the agent's running call and refuses its next ones; `resume` ends any pause (yours, an automatic one
or the agent's). `takeover` needs a session with a window: a headless session answers `SESSION_HEADLESS` (use the
live view in the dashboard instead). These commands need the background service and exit 3 when it is not running.

The same actions are operator routes of the HTTP API: `POST /v1/sessions/{id}/pause` and
`POST /v1/sessions/{id}/takeover` (optional body `{"reason": "...", "private": true}`),
`POST /v1/sessions/{id}/resume` and `POST /v1/sessions/{id}/handback`. See
[HTTP API](http-api.md#operator-routes).

### Sessions of an MCP agent

The operator commands and the dashboard reach the sessions of the background service. An MCP client
that starts `reya-browser mcp` with its default settings runs its own browsers in that process instead,
which nothing else reaches: a person cannot take those sessions over or hand them back, and a `human`
`wait` there ends only at its timeout. To let a person in, register the server in its background-service
mode and run the service:

```bash
reya-browser start
reya-browser setup --service          # the clients' entry becomes: reya-browser mcp --service
```

Every tool call then runs on the service, and the agent's sessions are its own (see
[MCP server](mcp.md#using-the-background-service)). When the agent calls `human` with `wait` or `login`:

1. Run `reya-browser dashboard --open`. The session is listed with the MCP client as its holder
   (`api:mcp-<client name>:…`) and its pause and reason.
2. Open its live view, which works for headless sessions too, and use **Take over**. Do what the reason
   asks.
3. Use **Hand back**. The agent's `human` call returns and it carries on.

From a terminal, `reya-browser session resume NAME` ends the pause without taking over, and
`reya-browser session takeover NAME` / `reya-browser session handback NAME` work for a session with a
window. A secret the agent asks for is answered in the dashboard or with `reya-browser secret provide`.

### Private pauses

A private pause hides the page from agents until it ends: no snapshots, reads or screenshots, and events captured
during it are kept from agents' event streams and from webhooks. The action log records only the tool and that
the page was private. Pauses are private when:

- the operator asks for it (`--private`, or `"private": true`);
- a person signs in through the human `login` action or `reya-browser login`, with `hitl.login_private = true`
  (the default): the agent learns only that the sign-in ended;
- a person takes a session over in the live view, with `live.private_takeover = true` (the default).

### How long a pause lasts

`hitl.max_pause` (default `2h`; `0` for no bound) bounds a pause. When it passes, a pause the agent started is lifted
(`session.pause_expired`); any other pause stays, and the session may then be closed by the idle policy once nobody
uses it. A pause never expires while a person is in control of it.

## Dashboard

The background service serves a small web dashboard on its loopback listener, at `/ui` on the service's TCP port.
It is plain HTML, CSS and JavaScript built into the binary; it loads nothing from other hosts. It is the
operator's side of the service, and agents cannot open it.

```bash
reya-browser dashboard --open          # open the dashboard in your default browser
reya-browser dashboard work --open     # open it on the session "work"
reya-browser dashboard                 # print the sign-in link (only to a terminal)
reya-browser dashboard --signout       # sign every browser out
```

It shows:

- **Sessions:** each session with its profile, engine, proxy, state, pause and reason, the agent that holds it, and
  a small picture of its tab.
- **Live view:** the session's tab as it happens, in a headless session too, with **Take over** and **Hand back**.
- **Secret requests:** answer an agent's request for a secret. The value goes from the form to the vault (or the
  session's in-memory secrets) and is never shown again. See [Secrets](secrets.md#secret-requests).
- **Vault:** add, change and delete secrets and the sites each may be typed on. No page shows a stored value.
- **Recordings:** a session's action log as it grows, and the replay of a DOM recording
  (see [Recording](recording.md)).

### Live view and takeover

**Take over** pauses the session for you, so agents are refused while you work. Your mouse, wheel, keys and pasted
text then go to the page. **Hand back** resumes the session.

- Taking control of a session that is already paused (a sign-in the agent asked you to finish, say) keeps that
  pause, and the waiting agent carries on once you hand it back. From then on the pause is yours: the agent cannot
  resume it, cancel it or close the session under you.
- If you release control, or close the dashboard, without handing back, the session stays paused with nobody in
  control until someone resumes it. The dashboard, `reya-browser session pause` and the agent's `human` status
  all say so.
- What you do in the live view during a takeover is not logged.

The live view uses the browser's own screencast, with each frame acknowledged at the configured rate. It does not
resize the page, focus the window or run any script in the page. Frames go only to the dashboard's WebSocket: they
are not events, are not stored, and no tool or agent route returns them. Settings (see
[Configuration](configuration.md#live)):

```toml
[dashboard]
enabled = true          # serve /ui on the service's TCP listener
allow_remote = false    # serve it on listeners that are not loopback too
login_same_site = false # accept the sign-in link clicked on a page of the dashboard's own site

[live]
fps = 10                # frames per second at most (1-30)
quality = 60            # JPEG quality (10-95)
max_width = 1280        # frame size bound, in pixels
max_height = 800
max_viewers = 5         # viewers of one session (1-20)
private_takeover = true # hide the page from agents while you have a session
```

### How the dashboard is kept from agents

- **Sign-in:** a browser signs in with a link that works once, within two minutes. Only the operator token makes
  that link, and agents never hold it. The link is printed only to a terminal, or opened with `--open`.
  It must be opened directly: followed from a web page it is refused, except from a page of the dashboard's own
  site when `dashboard.login_same_site = true` (see [Remote access](remote-access.md#the-dashboard)).
- **Cookie:** the sign-in sets an HttpOnly, SameSite=Strict cookie for `/ui`. The service keeps its digest in memory
  only, so restarting the service signs every browser out.
- **No tokens:** dashboard routes refuse bearer tokens, the agent token and the operator token alike.
- **Other web pages:** requests from other pages are refused, using `Origin`, `Sec-Fetch-Site` and a custom header.
- **Connections:** the dashboard answers only connections to the loopback listener, unless
  `dashboard.allow_remote = true` (which then needs TLS; see [Remote access](remote-access.md)).

## Signing in

Sessions that use a kept profile stay signed in across runs. There are three ways to sign a profile in:

**Yourself, before the agent starts.** `reya-browser login` opens a browser window on the profile (made when
missing) for you to sign in, and ends when the condition holds, leaving the profile signed in:

```bash
reya-browser login work https://app.example.com/login --until cookie:session_id
```

`--until` takes `url_contains:TEXT`, `url_matches:REGEXP`, `title_contains:TEXT` or `cookie:NAME[@SITE]`; without
it the command ends when the window leaves the sign-in page. `--timeout` defaults to 10 minutes. The command runs
its own browser, so the profile must not be in use. Exit codes: 0 signed in, 1 failed, 2 usage error, 4 the time
ran out.

**When the agent asks.** The human tool's `login` action opens `url` in the session and waits for a person to sign
in, with the same `until` conditions (`LOGIN_TIMEOUT` when the time runs out, `CONDITION_INVALID` for a bad
condition). The agent's address and title conditions are matched against what `tabs` lists, with secrets masked
(see [Secrets](secrets.md#questions-about-the-page)). With `hitl.login_private` on, the page is private while the
person signs in.

```bash
reya-browser human login --url https://app.example.com/login --until cookie:session_id
```

**Check whether a profile is still signed in,** offline, without starting a browser or reading any cookie value:

```bash
reya-browser profile check work app.example.com --cookie session_id
```

With `--cookie` (or sign-in cookies kept in the profile's metadata) the answer is exact; without it, it is a guess
and says "probably". Exit codes: 0 live, 1 could not check, 2 usage error, 3 expired or absent. The operator route
`GET /v1/profiles/{name}/check?site=SITE` answers the same.

## CAPTCHAs, bot checks and login walls

After navigations and actions, the service looks at the page for walls: a CAPTCHA, an interstitial bot check, a
page that wants a signed-in user, a site that blocks the visitor, or a request to slow down. It never solves,
clicks through or otherwise gets around one. What it does:

- An interstitial check that may clear by itself is given a short grace period and looked at again.
- A CAPTCHA, or a check that did not clear, is reported to the agent in its result, and a `stealth.wall` event is
  published (it can be sent to a [webhook](observability.md#webhooks) to page someone).
- With `walls.on_detect = "pause"` the session is also paused for a person: driving calls are refused until the
  operator resumes it with `reya-browser session resume`. The default, `notice`, only reports it.
- A login wall tells the agent to ask a person to sign in (the human `login` action, or a kept profile signed in
  with `reya-browser login`).
- A site that answers 429 or 503 is backed off (see [Stealth](stealth.md#pacing)); a site that blocks the visitor is
  reported, and the agent is told not to retry.

A replay that meets a wall stops with `REPLAY_WALL`.

The agent's usual response is to call `human` with `action: "wait"` and a reason, and carry on once the person hands
the session back. See [Acceptable use](../ACCEPTABLE_USE.md).
