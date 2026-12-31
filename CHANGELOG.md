# Changelog

All notable changes to Reya Browser are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html) as described in
[docs/versioning.md](docs/versioning.md). Breaking changes are listed under "Breaking" with what to do instead.

## [0.1.8] - 2026-12-31

### Fixed

- `snapshot` gives a ref to every visible element with a click listener of its own, whatever its role: table cells
  and rows, headings, articles, `dt`, `dd`, `blockquote`, `figure`, `code` and others were printed without one, or
  left out. As before, a label, a frame and an element with a control inside or around it get none. Headings, rows,
  cells, tables, lists, dialogs and sections keep their role and content (`row @e6: 34567 | Acme LLC | Open`);
  other elements are printed as `clickable "Reports" @e2`
  ([docs/concepts.md](docs/concepts.md#snapshots-and-refs), [#16](https://github.com/sahilparekh/reya-browser/issues/16)).
- `snapshot` in full mode prints the whole text of a `clickable` element under it when its name had to be shortened.
- The name of a `clickable` element is masked before it is shortened, and shows no part of a secret that the page
  has in pieces. The start of a stored value could show where the name was cut.

## [0.1.7] - 2026-12-30

### Fixed

- On Windows, `click`, `fill` and `act` work while another application's window covers the browser. Chrome hides the
  pages of such a window there, so every action failed with `TAB_HIDDEN` until a person uncovered it. The browser is
  started with that Chrome feature off (`CalculateNativeWinOcclusion`); it stays behind the other window
  ([#14](https://github.com/sahilparekh/reya-browser/issues/14)).
- `TAB_HIDDEN` says what is left of it: another tab of the window is selected, or the window is minimized.

## [0.1.6] - 2026-12-29

### Fixed

- `fill` types in a native field that only has `aria-readonly="true"`, and `wait` counts it as `editable`: the
  browser accepts typing there. It was refused with `NOT_EDITABLE`. A real `readonly`, and `aria-readonly` on an
  element that is not a native field, are refused as before
  ([docs/concepts.md](docs/concepts.md#snapshots-and-refs), [#11](https://github.com/sahilparekh/reya-browser/issues/11)).
- `fill` refuses a date or time field with `readonly`. It set the value by script, which no person could do.
- `snapshot` shows `[readonly]` on every kind of locked text field: comboboxes and search, number, date and time
  fields lacked it, and a native field with only `aria-readonly` had it.
- `snapshot` shows a text field's placeholder when its name does not say the same:
  `combobox "Search" @e1 placeholder:"Enter name or code"`. It is masked like the names are.

## [0.1.5] - 2026-12-24

### Fixed

- A sign-in page that takes a key in its address can be opened: a stored value in the address of `open`,
  `tabs` (`new`) or `human` (`login`) no longer refuses the call and counts a strike when the address is on one of
  the secret's own sites and the value is too long and random to guess (20 characters or more). Shorter values, and
  values anywhere else in a call, are refused as before
  ([docs/secrets.md](docs/secrets.md#masking), [#9](https://github.com/sahilparekh/reya-browser/issues/9)).
- A secret's own site showing its value no longer closes the tab and counts a strike in a session that was not
  handed that secret, or after the secret was forgotten or deleted, for values that long. A user name handed to
  one session can be typed as plain text on its own site in the others.
- An address that holds a stored value is loaded in a new tab only once the tab is ready, and in a new tab when the
  active one shows another site: the request was counted as that page's, or as nobody's.

- `snapshot` lists the options of a native `<select>` on its line, in both modes and without a click:
  `combobox "Deductible" @e1 [collapsed] = "$500" options:"$250|$500|$1,000 [disabled]"`. Only the
  selected option was shown, so an agent had to guess the others. A long list is shortened and says how
  many options there are; a snapshot with the select as its `scope` prints each on a line, whole. A
  select whose value is hidden as a secret does not list its options
  ([docs/concepts.md](docs/concepts.md#snapshots-and-refs), [#7](https://github.com/sahilparekh/reya-browser/issues/7)).

## [0.1.4] - 2026-12-22

### Fixed

- `snapshot` lists every native form control a page hides and draws something in place of: checkboxes,
  radios, selects, text, date and file inputs and sliders, however they are hidden (`display: none`,
  `visibility`, `opacity`, clipped, off the page) and whatever stands in for them (a label, a box
  that takes clicks, a drawing the transparent input lies over), in shadow roots too. They were left
  out or shown as plain text, so an agent could not see the choice. Each is listed where its stand-in
  is, with its role, name, state and value. A hidden control with nothing in its place is still not
  listed ([docs/concepts.md](docs/concepts.md#snapshots-and-refs), [#2](https://github.com/sahilparekh/reya-browser/issues/2)).
- `click`, `check` and `fill` on such a control go to its stand-in, with a `clicked_stand_in` notice
  when it was clicked. They were refused as not visible.
- The action log no longer keeps text an agent types into a password field without a placeholder. It is
  stored as `[secret:typed]` in the call's arguments, and is hidden for the rest of the session where the
  log, the DOM recording, a trace or the saved network log would show it again. A replay script is not
  saved from a range that holds one ([docs/recording.md](docs/recording.md#privacy), [#5](https://github.com/sahilparekh/reya-browser/issues/5)).
  Recordings made by earlier versions keep what they hold until `record.retention_days` deletes them.
- `eval` returns the value of an immediately invoked function whose body has a `return`; it returned
  `null` when a `target` was given. Statements with a `return` of their own now also run without a
  `target`, and statements with no `return` of their own are an error with a `target`, not a silent
  `null` ([#3](https://github.com/sahilparekh/reya-browser/issues/3)).
- `fill` with an empty text clears a password field. It failed with an internal `TypeError`.

## [0.1.3] - 2026-12-20

### Added

- **Python SDK over the Unix socket:** `Client` and `AsyncClient` take `unix:///absolute/path/rb.sock` as `base_url` or `REYA_BROWSER_URL`. A request over the socket is always local, so a program on the service's machine keeps working when `server.trusted_proxies` lists a proxy on that machine (Tailscale Serve, nginx) and loopback TCP counts as remote ([sdk/python/README.md](sdk/python/README.md#connecting)).
- `dashboard.login_same_site` (off by default): the dashboard's one-time sign-in link may be followed from a page on the dashboard's own site, such as the operator's program on another port of the same host. Links on other sites are still refused, and the link still works once, within two minutes ([docs/remote-access.md](docs/remote-access.md#the-dashboard)).
- A worked example of the dashboard and live view behind Tailscale Serve ([docs/remote-access.md](docs/remote-access.md#a-proxy-on-this-machine-tailscale-serve)).

### Changed

- **Python SDK:** with no `base_url` and no `REYA_BROWSER_URL`, the client uses the Unix socket the running service recorded, when this user can connect to it, and its recorded TCP address otherwise. Pass `base_url="http://127.0.0.1:9333"` to keep TCP.

## [0.1.2] - 2026-12-10

### Changed

- `snapshot` labels an element in a table cell with the header of its column, `col:"<header>"`: in `full` mode always, in `interactive` mode when it shares its name with another element. Spanned headers and cells (`colspan`, `rowspan` and their ARIA forms) are laid out the way a browser lays them out; when the column cannot be told for certain, no label is given ([docs/concepts.md](docs/concepts.md#snapshots-and-refs)).
- In `full` mode a table row that holds elements prints as `row: <cells>:`, its cells in order with empty ones included, and lists the elements under it. When a row line has to shorten a long cell (in any row, with elements or not), the cells' full text is printed under it, so `full` mode drops no text.
- A ref to an element in a table cell is moved to a re-rendered element only if that element is in the same column. A row's "PDF" links under "Insured Copy" and "Agent Copy" each follow a re-render to the right link, and a ref is never moved to the other column's link.
- An `in:` hint that would only repeat the element's own name is no longer given.

## [0.1.1] - 2026-12-07

### Added

- `reya-browser setup` finds the MCP clients on this machine (Claude Code, Claude Desktop, Codex, Gemini CLI, Cursor, VS Code, Windsurf, Zed, Kiro) and adds the server to each with the full path of the binary, changing only its own entry and keeping a backup; `--list`, `--dry-run`, `--client` and `--remove` ([docs/getting-started.md](docs/getting-started.md#connect-an-mcp-client)).
- `reya-browser mcp` started by hand in a terminal now says that it has no URL or port and how to add it to a client.
- Set-up steps for Codex, Gemini CLI and other MCP clients, and for Windows paths, in [docs/getting-started.md](docs/getting-started.md#connect-an-mcp-client).
- `reya-browser mcp --service` (or `mcp.backend = "service"`): the MCP server runs no browser and sends every tool call to the background service, with the same tool list and results. The agent's sessions then show in the dashboard, a person can take them over and hand them back in the live view (headless sessions too) or with `reya-browser session resume|takeover|handback`, and secret requests can be answered. Each MCP connection is its own client of the service; its sessions close when it disconnects. `reya-browser setup --service` registers it ([docs/mcp.md](docs/mcp.md#using-the-background-service)).
- The HTTP API's tool calls take `?format=mcp`, which streams the call's progress and then returns its text rendering and JSON envelope together ([docs/http-api.md](docs/http-api.md#calling-tools)).

## [0.1.0] - 2026-12-07

The first release. Everything below is new.

### Added

- **One binary for agents:** `reya-browser` serves the browser tools over MCP on stdin and stdout (`reya-browser mcp`), over a local HTTP API from a background service (`reya-browser start`), and as one-shot commands (`reya-browser <tool>`), from one tool registry. It drives the Chrome or Chromium already installed, or a cached Chrome for Testing (`reya-browser browser install`). macOS and Linux on x86-64 and ARM64, and Windows (new).
- **Tools:** `open`, `snapshot`, `click`, `fill`, `act`, `batch`, `wait`, `screenshot`, `read`, `eval`, `tabs`, `dialog`, `downloads`, `network`, `console`, `events`, `session`, `profile`, `secret`, `human` and `record`, with compact accessibility snapshots and `@eN` refs, diffs after actions, and a JSON result envelope with stable error codes and hints. See [docs/tools.md](docs/tools.md).
- **Sessions and profiles:** several isolated sessions at once, with leases so agents do not take over each other's browsers; persistent named profiles that stay signed in; per-session proxies.
- **Secrets:** an encrypted local vault, `<secret>NAME</secret>` placeholders typed only on allowed sites, one-time codes (TOTP) computed from stored seeds, masking in every output, host-supplied secrets, secret requests answered by a person, and a secret-use log. See [docs/secrets.md](docs/secrets.md).
- **Human in the loop:** pause, resume, takeover and handback; a local web dashboard with a live view, takeover, secret requests and the vault; `reya-browser login` to sign a profile in by hand. CAPTCHAs, bot checks and sign-in walls are recognised and handed to a person, never solved. See [docs/human-in-the-loop.md](docs/human-in-the-loop.md).
- **Stealth measures:** consistent personas, human-like input, per-site pacing that backs off on 429 and 503, proxy-aligned time zone and language, and `reya-browser doctor --stealth` to check a setup against a built-in detection suite. See [docs/stealth.md](docs/stealth.md).
- **Recording:** a masked action log per session, trace archives, optional screenshots and DOM recording replayed in the dashboard, and replay scripts that run a recorded task again without a model. See [docs/recording.md](docs/recording.md).
- **Operations:** `reya-browser service install` for launchd and systemd, `reya-browser update` with checksum verification and a daily update check that can be turned off, Prometheus metrics, signed webhooks, a warm pool of started browsers, a container image and compose files, `reya-browser doctor`.
- **Remote access:** TLS, API keys with expiry, address, tool, profile, secret and rate limits, trusted reverse proxies, and lockouts after refused credentials. See [docs/remote-access.md](docs/remote-access.md).
- **Several machines:** a front service that places sessions on other services (nodes) and routes calls to them (experimental). See [docs/multi-node.md](docs/multi-node.md).
- **SDKs:** Python and TypeScript clients generated from the tool registry, the Python one published to PyPI as `reya-browser` (the npm package follows). See [docs/sdks.md](docs/sdks.md).
- **Documentation and a public-surface snapshot** (`docs/api/surface.json`) checked in CI, with a check that flags breaking changes. See [docs/versioning.md](docs/versioning.md).

### Known limitations

- Releases are not signed yet; downloads are verified against the release's SHA-256 checksums only.
- `reya-browser update` and `install.sh` have not been exercised against a published release yet.
- Windows support is new and has seen little use; see the README's [Windows](README.md#windows) section for what differs there.
