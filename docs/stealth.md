# Stealth

This page covers how Reya Browser keeps its sessions from looking like automation, what it does not do, how to
check a setup with `reya-browser doctor --stealth`, and the project's position on acceptable use.

The goal is a browser that behaves like a person's: the real Chrome, a consistent identity, human-paced input and
polite request rates. It is not a tool for defeating bot protection. CAPTCHAs, bot checks and login walls are
recognised and handed to a person (see [Human in the loop](human-in-the-loop.md#captchas-bot-checks-and-login-walls)),
never solved or bypassed.

## What it does

### Real Chrome

Sessions run an installed Google Chrome or Chromium, or a Chrome for Testing build from the cache
(`browser.source`: `auto`, `system` or `cft`; `REYA_BROWSER_CHROME_PATH` names a binary). Nothing is patched or
rebuilt, so pages see the browser's real engine, version, GPU, fonts and core count.

```bash
reya-browser browser install    # only on hosts without Chrome: cache Chrome for Testing
reya-browser browser list
```

### Clean protocol use

The service drives Chrome over the DevTools protocol without the calls pages can notice: it does not enable the
runtime, console or debugger domains in its default modes, and its own scripts run in an isolated world of each
page, never in the page's own. A protocol policy refuses calls that would give automation away
(`CDP_POLICY_DENIED`). Evaluating script in the page's main world is the agent's explicit choice (the `eval` tool),
and it taints the page's sites for secrets (see [Secrets](secrets.md#scripted-sites)).

### A consistent identity

With `stealth.identity = true` (the default) every session gets a persona: language, time zone, window and screen
size, and the seed that gives its input a rhythm of its own. A kept profile stores its persona beside it
(`persona.json`) and shows the same one at every start; a throwaway session gets one of its own that is never
stored.

The persona never invents a device. Operating system, CPU architecture, browser version, GPU, fonts and core count
come from the real host and browser. Only values that follow a person's location (time zone, language) and values
headless Chrome gets wrong (the "HeadlessChrome" user agent, an 800x600 screen) are set, through launch settings
where possible. No JavaScript is injected into pages to change what they see. In headless mode the user agent and
client hints are sent with the headless marker removed, on every page, frame and worker before it runs a script.

Headless persona handling is being worked on at the time of writing; prefer a headed session where it matters (see
below), and check your setup with `doctor --stealth`.

### Human-like input

`input.mode` decides how clicks, typing and scrolling reach pages:

- `fast` (default): the pointer travels on curved paths and keys are typed with a typist's rhythm; a click costs a
  few hundred milliseconds.
- `careful`: slower, with longer hovers and, in free-text fields, the odd typo corrected at once.
- `off`: events are sent directly and text is inserted in one step.

A session (`humanize` on create) or a single action (`humanize`) may choose another mode. `input.speed` scales every
pause (`0.5` twice as fast, `2` half as fast; `0` uses the persona's speed).

### Pacing

Requests to each site are spaced out. `pace.mode`:

- `standard` (default): about 12 page loads a minute per site, with a short burst, and a back-off when a site answers
  429 or 503.
- `strict`: half that.
- `off`: no pacing; a site's 429 and 503 answers are still reported.

A single call may ask to go slower (`pace: "strict"`), never faster.

### Proxies and location

A session can connect through an upstream proxy: `proxy.default` for every session, a profile's own proxy, or
`proxy` on session create (`http://`, `https://`, `socks5://` or `socks5h://`; `off` for none). Each proxied session
gets its own forwarder on a loopback port that authenticates to the proxy, so the browser never sees the
credentials (see [Secrets](secrets.md#proxy-credentials)).

```bash
reya-browser session create eu --proxy 'http://proxy.example.com:8080' --proxy-secret EU_PROXY
```

Before a proxied session starts, a request goes through the proxy to `proxy.check_url`. `proxy.check = "on"` (the
default) refuses to start the session when it fails (`PROXY_CHECK_FAILED`, `PROXY_AUTH_FAILED`,
`PROXY_UNREACHABLE`), `warn` starts it with a notice, `off` skips it.

With `geo.mode = "auto"` (the default) and personas on, the proxy's exit address is looked up in a country database
and the persona's language and time zone follow that country, unless the session sets `locale` or `timezone`
itself. `offline` uses only a database already in the cache; `off` turns this off.

### Headed or headless

A headed (windowed) browser is harder for sites to tell from a person's than a headless one. `browser.headless` is
`auto` (a window when a display exists, none otherwise), `true` or `false`; a session may override it when it is
created.

On a Linux machine without a display, a headed session gets a virtual X display: the service starts Xvfb itself,
sized like the session's persona screen, and stops it when the last session using it ends. Install it with
`apt-get install xvfb`, `dnf install xorg-x11-server-Xvfb`, `pacman -S xorg-server-xvfb` or `apk add xvfb`. Ask for
headed sessions with `browser.headless = "false"`, or set `display.mode = "virtual"`. Without Xvfb a headed session
fails with `DISPLAY_XVFB_NOT_FOUND`; it never falls back to headless. `display.size` (`auto` or e.g. `1920x1080`),
`display.depth` (24 or 30) and `display.share` (true) tune it. No window manager is run.
`reya-browser doctor` shows what headed sessions would use, and `reya-browser status` lists running virtual displays.

Guidance:

- On a desktop, leave `browser.headless = "auto"`: sessions get windows.
- On a Linux server, install Xvfb and set `browser.headless = "false"` for sites that matter.
- Use headless for speed on your own sites and test pages.

macOS always has a display. This page describes macOS and Linux. Windows support is new: the README's [Windows](../README.md#windows) section lists what differs there.

## What it does not do

- It does not solve CAPTCHAs, and ships no integration with CAPTCHA-solving services.
- It does not get around bot checks, block pages or login walls; it reports them and hands them to a person.
- It does not fake a device: no spoofed operating system, GPU, fonts or hardware.
- It does not inject scripts to change what pages read.
- It does not rotate identities to evade a site's limits. A throwaway session gets a new persona because it is a
  new browser, not to dodge detection.
- It does not ignore a site's 429 and 503 answers.

## Check a setup: doctor --stealth

```bash
reya-browser doctor --stealth              # headless, about half a minute
reya-browser doctor --stealth --headed     # with a window (a virtual display on Linux servers)
reya-browser doctor --stealth --record-dom # also check that DOM recording cannot be seen
reya-browser doctor --stealth --json       # the full report
```

`doctor --stealth` starts the browser your configuration would give a session (the same binary, launch flags,
persona, identity hook, input driver and protocol policy) in a temporary profile it removes afterwards, and runs
the built-in detection suite against it. The probe pages are served by a local test site inside the command;
nothing is fetched from other sites, your profiles are not touched, and a configured `proxy.default` is not used.

It prints a line per check group with its counts, then every failed check with what the page observed and whether
it is a known limitation. Exit status: 0 when no check fails apart from known limitations, 1 when one does, 2 when
the browser cannot be started or the run does not finish within `--timeout` (5 minutes by default).

## Acceptable use

Reya Browser is for automating your own accounts and workflows, testing, research and accessibility. Read the
[acceptable use policy](../ACCEPTABLE_USE.md) before you use it. In particular:

- Test stealth only against your own pages, the built-in suite (`doctor --stealth`), or sites that allow it.
- Do not use it to get past CAPTCHAs, bot protection or rate limits. The product hands those to a person, and
  contributions whose purpose is circumvention are declined.
- Respect a site's terms of service and robots rules where they apply to you.

## Outbound requests

Besides the pages agents open, stealth features make these requests:

- **Proxy check:** each proxied session start fetches `proxy.check_url` through the proxy (by default
  `https://api.ipify.org`, a third-party service that sees the proxy's exit address). Point it at a server of your
  own, or set `proxy.check = "off"`, to send nothing outside.
- **Exit address:** when the proxy check gave none, a `proxy.check_url` of your own is asked through the proxy;
  otherwise, only with `geo.mode = "auto"` and `proxy.check` not off, the public echo services
  `https://api.ipify.org` and `https://checkip.amazonaws.com` are asked, in that order. With `geo.mode = "offline"`,
  or `proxy.check = "off"` and no `proxy.check_url`, nothing is asked.
- **Country database:** in `auto` mode it is downloaded on first use into the cache directory, from DB-IP's free
  "IP to Country Lite" (or `geo.url`).

IP Geolocation by DB-IP (https://db-ip.com): the country database is DB-IP's IP to Country Lite, licensed CC BY 4.0.
`reya-browser licenses` prints the notices.
