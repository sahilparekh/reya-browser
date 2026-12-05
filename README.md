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
./reya-browser browser install   # only on hosts without Chrome: cache Chrome for Testing
```

### Headed browsers on Linux servers

A headed (windowed) browser is harder for sites to tell from a person's than a headless one. On a Linux machine
without a display, a headed session gets a virtual X display: Reya Browser starts Xvfb itself (install it with
`apt-get install xvfb`, `dnf install xorg-x11-server-Xvfb`, `pacman -S xorg-server-xvfb` or `apk add xvfb`), sized
like the session's persona screen, and stops it when the last session using it ends. Ask for headed sessions with
`browser.headless = "false"`, or set `display.mode = "virtual"`. Without Xvfb a headed session fails to start with
`DISPLAY_XVFB_NOT_FOUND`; it never falls back to headless. `display.size` (`auto` or e.g. `1920x1080`),
`display.depth` (24) and `display.share` (true) tune it; `reya-browser doctor` shows what headed sessions would use
and `reya-browser status` lists running virtual displays. No window manager is run.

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
