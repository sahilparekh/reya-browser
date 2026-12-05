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
