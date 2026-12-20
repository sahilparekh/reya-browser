# Configuration

This page explains where the configuration comes from and lists every key with its type, default, environment variable and meaning.

## Where settings come from

Settings are read, from lowest to highest precedence, from:

1. built-in defaults;
2. the configuration file `config.toml` in the configuration directory (`reya-browser paths` prints it);
3. environment variables: every key has a variable named `REYA_BROWSER_` followed by the key with dots turned into underscores, in upper case, for example `REYA_BROWSER_SESSIONS_MAX` for `sessions.max`;
4. command-line flags of the commands that have them (for example `reya-browser mcp --tools`).

An unknown key in the file is an error that names the key and the closest valid one, and an unknown `REYA_BROWSER_*` variable is warned about. Values are checked when they are loaded; a value out of range stops the service with a message naming the key. In environment variables, lists are comma-separated or a JSON array of strings, durations are Go durations such as `90s`, `10m` or `2h`, and booleans are `true` or `false`.

On macOS, `~/.config/reya-browser/config.toml` is also read when `REYA_BROWSER_HOME` is not set (see `reya-browser paths` for the main location). With `REYA_BROWSER_HOME` set, every directory is under it and the file is `$REYA_BROWSER_HOME/config.toml`.

A minimal file:

```toml
[sessions]
max = 6

[browser]
headless = "false"

[update]
check = false
```

`reya-browser doctor` checks the file and prints what is wrong. Keys that hold tokens (`server.api_token`, `server.operator_token`) make the file sensitive: keep it mode `0600`, or use the `*_token_file` keys instead.

In the tables, defaults that depend on the data directory show it as `<data>`. Durations are written as Go durations.

The tables are generated from the configuration code by `go run ./docs/gen` (keys, types and defaults from the code; descriptions from its doc comments) and checked in CI.

<!-- BEGIN GENERATED: configuration (docs/gen; do not edit by hand) -->

## server

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `server.port` | integer | `9333` | `REYA_BROWSER_SERVER_PORT` | The TCP port on `bind`; 0 picks a free port. |
| `server.bind` | string | `"127.0.0.1"` | `REYA_BROWSER_SERVER_BIND` | The TCP listen address. Anything but loopback is refused unless allow_remote is true and both tokens are set explicitly (see allow_remote). |
| `server.allow_remote` | boolean | `false` | `REYA_BROWSER_SERVER_ALLOW_REMOTE` | `allow_remote` lets the service listen on a non-loopback bind address. The API drives a browser that holds your sign-ins, so anyone who reaches it with the agent token can act as you: turn it on only behind a network you trust, with api_token (or api_token_file) and operator_token (or operator_token_file) set explicitly; the configuration is refused otherwise. Without it a non-loopback bind is refused. |
| `server.socket` | string | `""` | `REYA_BROWSER_SERVER_SOCKET` | The path of the API's Unix socket; empty means rb.sock in the private run directory. Its file mode (0600, in a 0700 directory) is what guards it, so a request on it may carry any Host; it still needs a token. |
| `server.allowed_hosts` | list of strings | `[]` | `REYA_BROWSER_SERVER_ALLOWED_HOSTS` | Extra Host header values accepted besides loopback names on TCP. |
| `server.allowed_origins` | list of strings | `[]` | `REYA_BROWSER_SERVER_ALLOWED_ORIGINS` | The browser origins (scheme://host[:port]) whose requests are served. Requests that carry any other Origin are refused; empty serves programs only. |
| `server.idle_exit` | duration | `"0"` | `REYA_BROWSER_SERVER_IDLE_EXIT` | `idle_exit` stops the service after this long without sessions or clients; 0 never stops. |
| `server.api_token` | string (secret) | `""` | `REYA_BROWSER_SERVER_API_TOKEN`, `REYA_BROWSER_API_TOKEN` | The agent token: it authorises tool calls. Empty means the token in api_token_file. It is never printed. |
| `server.api_token_file` | string | `""` | `REYA_BROWSER_SERVER_API_TOKEN_FILE` | `api_token_file` holds the agent token (one line, mode 0600); empty means api-token in the private data directory, generated on first start. |
| `server.operator_token` | string (secret) | `""` | `REYA_BROWSER_SERVER_OPERATOR_TOKEN`, `REYA_BROWSER_OPERATOR_TOKEN` | `operator_token` authorises the operator routes (handing secrets over, forced closes, stopping the service); agents never get it. Empty means the token in operator_token_file. It is never printed. |
| `server.operator_token_file` | string | `""` | `REYA_BROWSER_SERVER_OPERATOR_TOKEN_FILE` | `operator_token_file` holds the operator token (one line, mode 0600); empty means operator-token in the private data directory, generated on first start. |
| `server.tls_cert` | string | `""` | `REYA_BROWSER_SERVER_TLS_CERT` | `tls_cert` and `tls_key` are PEM files (absolute paths) of a certificate and its private key: with both set the TCP listener speaks HTTPS only (TLS 1.2 or later). A listener that is not loopback needs them, unless insecure_remote is true. The files are read again when they change, so a renewed certificate needs no restart. |
| `server.tls_key` | string | `""` | `REYA_BROWSER_SERVER_TLS_KEY` | `tls_cert` and `tls_key` are PEM files (absolute paths) of a certificate and its private key: with both set the TCP listener speaks HTTPS only (TLS 1.2 or later). A listener that is not loopback needs them, unless insecure_remote is true. The files are read again when they change, so a renewed certificate needs no restart. |
| `server.insecure_remote` | boolean | `false` | `REYA_BROWSER_SERVER_INSECURE_REMOTE` | `insecure_remote` lets a non-loopback listener serve plain HTTP: tokens and API keys then cross the network unencrypted. Only for a network you trust end to end (a container network published on the host's loopback); the service warns at every start. |
| `server.trusted_proxies` | list of strings | `[]` | `REYA_BROWSER_SERVER_TRUSTED_PROXIES` | The addresses or networks (CIDR) of reverse proxies whose X-Forwarded-For and X-Forwarded-Proto headers are believed. A request from any other peer that carries forwarding headers counts as remote, and its headers are ignored. |
| `server.agent_token_remote` | boolean | `false` | `REYA_BROWSER_SERVER_AGENT_TOKEN_REMOTE` | `agent_token_remote` accepts the agent token from other machines too. Without it the agent token works only on this machine (loopback and the Unix socket), and remote agents need an API key (`reya-browser key create`). |
| `server.operator_remote` | boolean | `false` | `REYA_BROWSER_SERVER_OPERATOR_REMOTE` | `operator_remote` accepts the operator token from other machines. Without it operator routes (secrets, takeover, recordings, metrics, webhooks, stopping) answer only on this machine. |
| `server.key_rate` | integer | `600` | `REYA_BROWSER_SERVER_KEY_RATE` | An API key's default request budget per minute (a key may set its own). |

## sessions

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `sessions.max` | integer | `4` | `REYA_BROWSER_SESSIONS_MAX` | The number of sessions that may run at once. |
| `sessions.idle_timeout` | duration | `"30m"` | `REYA_BROWSER_SESSIONS_IDLE_TIMEOUT` | `idle_timeout` closes a session after this long without calls; 0 never closes it. |
| `sessions.engine` | string | `"chrome"` | `REYA_BROWSER_SESSIONS_ENGINE` | The default browser engine. Only chrome is available in this build. |
| `sessions.evict_after` | duration | `"2m"` | `REYA_BROWSER_SESSIONS_EVICT_AFTER` | How long a session must have been idle before it may be closed to make room for a new one when the limit is reached. |
| `sessions.lease_ttl` | duration | `"10m"` | `REYA_BROWSER_SESSIONS_LEASE_TTL` | How long a session stays reserved for its agent without a call. |
| `sessions.private_reads` | boolean | `false` | `REYA_BROWSER_SESSIONS_PRIVATE_READS` | `private_reads` refuses reads (snapshots, network logs) of a session leased to another live agent. |
| `sessions.agent_force` | boolean | `false` | `REYA_BROWSER_SESSIONS_AGENT_FORCE` | `agent_force` lets agents force the release of another agent's live lease. Meant for single-user setups; by default only a person may. |

## browser

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `browser.headless` | string | `"auto"` | `REYA_BROWSER_BROWSER_HEADLESS`, `REYA_BROWSER_HEADLESS` | Auto (a visible window when a display exists, none otherwise), true or false. A session may override it when it is created. |
| `browser.raise_window` | boolean | `false` | `REYA_BROWSER_BROWSER_RAISE_WINDOW` | `raise_window` lets an action bring a headed session's browser window in front of other applications. Off by default: a background tab is made active only while its window already has the focus; otherwise the action fails with TAB_HIDDEN and says how to bring it forward (no browser call can switch tabs in a window behind another app without raising it). `headless` sessions have no window to raise and always activate. |
| `browser.source` | string | `"auto"` | `REYA_BROWSER_BROWSER_SOURCE` | Where the browser comes from: auto (an installed Chrome or Chromium, else a Chrome for Testing build already in the cache), system (installed browsers only) or cft (Chrome for Testing from the cache only; `reya-browser browser install` puts one there). |
| `browser.auto_install` | boolean | `false` | `REYA_BROWSER_BROWSER_AUTO_INSTALL` | `auto_install` lets a session start download Chrome for Testing when no usable browser is found. Off by default: nothing is downloaded unless you run `reya-browser browser install`. |

## display

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `display.mode` | string | `"auto"` | `REYA_BROWSER_DISPLAY_MODE` | Auto (the default: the desktop's display when there is one; otherwise, for a headed session, a virtual display (Xvfb) when Xvfb is installed, and a clear error naming the package to install when it is not: a headed session never quietly starts headless), native (the desktop's display only), virtual (always a virtual display, even on a desktop; with browser.headless auto, sessions then open windows) or off (the environment is used as it is). DISPLAY or WAYLAND_DISPLAY counts only when its socket answers. |
| `display.size` | string | `"auto"` | `REYA_BROWSER_DISPLAY_SIZE` | The size of a virtual display, WIDTHxHEIGHT, or auto (the default): the screen of the persona of the session that needs it (1920x1080 without one), so the screen pages see, the window and the display agree; sessions whose personas have other screens get displays of their own. With a fixed size, a session whose persona's screen differs gets a notice, pages see the display's size, and a larger window is shrunk to fit. |
| `display.depth` | integer | `24` | `REYA_BROWSER_DISPLAY_DEPTH` | The colour depth of a virtual display: 24 (the default) or 30. |
| `display.share` | boolean | `true` | `REYA_BROWSER_DISPLAY_SHARE` | `share` lets sessions use the same virtual display (the default); it stops when the last of them ends. Off gives every session a virtual display of its own. |

## policy

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `policy.pause_on_captcha` | boolean | `true` | `REYA_BROWSER_POLICY_PAUSE_ON_CAPTCHA` | Kept so existing files still load; it has no effect. walls.on_detect decides whether a CAPTCHA or bot check pauses the session for a person. |
| `policy.dialog.alert` | string | `"accept"` | `REYA_BROWSER_POLICY_DIALOG_ALERT` |  |
| `policy.dialog.confirm` | string | `"ask"` | `REYA_BROWSER_POLICY_DIALOG_CONFIRM` |  |
| `policy.dialog.prompt` | string | `"ask"` | `REYA_BROWSER_POLICY_DIALOG_PROMPT` |  |
| `policy.dialog.beforeunload` | string | `"accept"` | `REYA_BROWSER_POLICY_DIALOG_BEFOREUNLOAD` |  |
| `policy.dialog.ask_timeout` | duration | `"2m"` | `REYA_BROWSER_POLICY_DIALOG_ASK_TIMEOUT` |  |

## hitl

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `hitl.agent_reads_while_paused` | boolean | `true` | `REYA_BROWSER_HITL_AGENT_READS_WHILE_PAUSED` | `agent_reads_while_paused` lets read-only tools run while a human is in control. |
| `hitl.login_private` | boolean | `true` | `REYA_BROWSER_HITL_LOGIN_PRIVATE` | `login_private` hides the page from agents while a person signs in (human login, and `reya-browser login`): they learn only that the sign-in ended. |
| `hitl.max_pause` | duration | `"2h"` | `REYA_BROWSER_HITL_MAX_PAUSE` | `max_pause` bounds a pause (0: no bound). After it an agent's own pause is lifted; any other pause stays, and the session may then be closed by the idle policy like one that nobody uses. |

## uploads

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `uploads.allowed_roots` | list of strings | `[]` | `REYA_BROWSER_UPLOADS_ALLOWED_ROOTS` | Directories (a leading ~ means the home directory) files may be uploaded from, besides each session's own upload folder and its own download folder (the download folder only while the session has typed no secret and its profile carries no sites a secret reached, with secrets.eval_guard = site). Files in the data directory, in other sessions' download folders and in the application's other folders are refused even inside these. |

## downloads

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `downloads.dir` | string | `"<data>/downloads"` | `REYA_BROWSER_DOWNLOADS_DIR` | The downloads root; each session gets a subdirectory. |

## network

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `network.body_policy` | string | `"auto"` | `REYA_BROWSER_NETWORK_BODY_POLICY` | `body_policy` decides which response bodies are kept as soon as a request finishes: auto (documents, API calls and other text of at most 1 MiB, fetched as soon as they finish; that cap is fixed), all (up to body_max_mb), or none. Bodies not kept can still be fetched on demand while the browser holds them. |
| `network.max_entries` | integer | `5000` | `REYA_BROWSER_NETWORK_MAX_ENTRIES` | `max_entries` caps the requests kept per session (100 to 50000); the oldest go first. The memory for their metadata (URLs, headers) grows with it: 32 MiB per 5000 requests. |
| `network.body_max_mb` | integer | `10` | `REYA_BROWSER_NETWORK_BODY_MAX_MB` | The largest single body kept, in MiB; at most body_memory_mb. |
| `network.body_memory_mb` | integer | `64` | `REYA_BROWSER_NETWORK_BODY_MEMORY_MB` | `body_memory_mb` caps the memory used by kept bodies per session, in MiB. |
| `network.redact_headers` | list of strings | `[]` | `REYA_BROWSER_NETWORK_REDACT_HEADERS` | Extra header names whose values are hidden. |
| `network.redact_keys` | list of strings | `[]` | `REYA_BROWSER_NETWORK_REDACT_KEYS` | Extra query, form and JSON key names whose values are hidden. |

## secrets

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `secrets.source` | string | `"vault"` | `REYA_BROWSER_SECRETS_SOURCE` | Vault (the built-in encrypted vault), host (values handed over by the program that runs reya-browser, kept in memory per session), vault+host (both; a host value shadows a vault value of the same name in its session), or off (placeholders are refused). |
| `secrets.scripted_sites` | string | `"auto"` | `REYA_BROWSER_SECRETS_SCRIPTED_SITES` | What happens when a secret is asked for on a site where the agent ran script (eval) or served content it wrote (a mock or modify route). Such a site is marked; the marks of a kept profile are stored beside it and outlive the session. auto (the default): before the first secret there, the site is cleaned and the fill is answered with SECRET_SITE_CLEANED, to be retried on the fresh page. Cleaning removes every mock and modify route of the session (block-only routes stay) and accepts no new one until a secret is typed or the agent runs script again; replaces every tab with a frame on the site by a fresh tab at the same address (new tab labels, no history, no window.name or session storage; popups those tabs opened are closed); wipes the site's service workers, cache storage, local storage, IndexedDB and other script-reachable storage (cookies are kept), also what its frames stored while other sites framed it; and clears the browser's HTTP cache. A site marked again while its fresh tabs load, or a fresh page of it that a service worker still answered, makes the cleaning fail; a failed cleaning keeps the mark. When the marks say every site (the sites could not be told), every site open or marked in the session is cleaned. Known limits: a site that keeps its login in storage (not in cookies) may sign the user out; unsaved page state on that site (half-filled forms, a POST result) is lost; script the agent got stored on the site's own servers is not removed; only the site's addresses seen in this browser, and its framed storage under top-level sites seen in the session or when it was marked, are wiped; the HTTP cache is cleared for every site. refuse: secrets stay refused on a marked site (SECRET_DOCUMENT_SCRIPTED), in later sessions of the profile too, until an operator clears the mark with `reya-browser profile unmark`. off: marks last only as long as the session, and secrets are refused on a marked site. |
| `secrets.eval_guard` | string | `"site"` | `REYA_BROWSER_SECRETS_EVAL_GUARD` | How long script (eval) stays refused once a secret was typed. site (the default): once a secret has been typed, eval, selectors that test what elements hold, mock and modify routes, and copy, cut and drag of selected text are refused for the rest of the session on every tab and site that has touched it: the sites it was typed on or sent to (in an address, a header or a body), every site shown in a tab that held it, and every tab that held it (it was typed there, or the tab showed such a site) wherever that tab goes afterwards, with every tab linked to it by an opener. The session's own downloads stop being upload sources. A site counts by its registrable domain (example.com covers app.example.com). With a kept profile the sites are stored beside it and apply to its later sessions, until an operator clears them with `reya-browser profile secret-sites`. document: the older, weaker rule. Eval is refused only while a tab can reach the page, or the history entry, a secret was typed into, and is allowed again once the tab shows another one; the session's downloads stay upload sources. It gives up protection against everything the site and the window kept: a form sent with GET puts the value in the next page's address, pages commonly keep what was typed in session or local storage, IndexedDB, cookies or window.name (which follows the tab to other sites), or echo it back from the server, and a page can write it into a download. Script on the next page, on another site the tab goes to, or in a later session of a kept profile, can then read the value and return it in a form masking does not recognise. Neither setting changes the rules for text fields in a tab a typed secret may have reached (a tab that holds one, a covered tab, a tab showing a site one reached): there, under both, a field holding text the tool did not put there is hidden and takes only a fill that replaces its whole value, and keys, typing, appending, undo and drops that would change part of it are refused. |
| `secrets.guess_limit` | integer | `3` | `REYA_BROWSER_SECRETS_GUESS_LIMIT` | How many strikes lock a secret. A strike is recorded when a secret's whole value is found outside the secret's own sites (the sites it is allowed on; for a secret allowed on every site, the sites it was typed on), or in the arguments of a tool call: the result is withheld or the call refused, and the count is kept across sessions and restarts. At the limit the secret can no longer be typed (SECRET_LOCKED) until an operator clears it with `reya-browser secret unlock NAME`. 0 turns locking off (strikes are still recorded): unsafe for short secrets, whose values can be found by guessing. User names and one-time codes never count. |

## mcp

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `mcp.tools` | string | `"all"` | `REYA_BROWSER_MCP_TOOLS` | "all" or a comma-separated list of tool names to expose. |
| `mcp.tool_prefix` | string | `""` | `REYA_BROWSER_MCP_TOOL_PREFIX` | Prepended to tool names for clients that don't namespace tools. |
| `mcp.structured` | boolean | `false` | `REYA_BROWSER_MCP_STRUCTURED` | `structured` adds the JSON result envelope to each tool result as structuredContent. No tool declares an output schema. |
| `mcp.max_tokens` | integer | `3000` | `REYA_BROWSER_MCP_MAX_TOKENS` | The default cap on returned observation text. |
| `mcp.backend` | string | `"own"` | `REYA_BROWSER_MCP_BACKEND` | Where `reya-browser mcp` runs the tools: own (a browser engine in the MCP process, which ends with the client) or service (every call goes to the background service, so the dashboard, live view, takeover and the operator commands reach the agent's sessions). |

## update

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `update.check` | boolean | `true` | `REYA_BROWSER_UPDATE_CHECK` | `check` enables the background service's daily check for a newer release. It only notifies (in `status` and `doctor`); it never downloads or replaces anything. The check is one plain HTTPS GET to GitHub that carries a User-Agent of reya-browser/&lt;version&gt; and nothing else. REYA_BROWSER_NO_UPDATE_CHECK=1 turns it off too. One-shot commands and the stdio MCP server never check. |
| `update.channel` | string | `"stable"` | `REYA_BROWSER_UPDATE_CHANNEL` | Stable (GitHub's latest release) or beta (pre-releases too), for the daily check and `reya-browser update`. |

## webhooks

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `webhooks.urls` | list of strings | `[]` | `REYA_BROWSER_WEBHOOKS_URLS` | `urls` receive event notifications. They often embed tokens, so `reya-browser webhook list`, the service's logs and its error messages show only their scheme and host. Each must be https, or http to a loopback address (any http with allow_http); this is checked when the service starts. Each endpoint gets its own signing secret (`reya-browser webhook secret ID`). |
| `webhooks.events` | list of strings | `[]` | `REYA_BROWSER_WEBHOOKS_EVENTS` | The event types sent to every endpoint, as names or globs such as "session.*"; empty means the default set. Only low-volume types can be chosen (see the README); a pattern that selects none of them is refused. |
| `webhooks.allow_http` | boolean | `false` | `REYA_BROWSER_WEBHOOKS_ALLOW_HTTP` | `allow_http` lets endpoints use plain http to hosts that are not loopback. Deliveries are signed but not encrypted then. |
| `webhooks.timeout` | duration | `"10s"` | `REYA_BROWSER_WEBHOOKS_TIMEOUT` | `timeout` bounds one delivery attempt (1s to 60s). |
| `webhooks.max_attempts` | integer | `8` | `REYA_BROWSER_WEBHOOKS_MAX_ATTEMPTS` | How often one event is tried before it is given up (1 to 20). |
| `webhooks.queue_size` | integer | `1000` | `REYA_BROWSER_WEBHOOKS_QUEUE_SIZE` | `queue_size` bounds the events waiting per endpoint (1 to 100000); more are dropped and counted. |

## stealth

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `stealth.identity` | boolean | `true` | `REYA_BROWSER_STEALTH_IDENTITY` | `identity` gives every session a consistent persona: language, time zone, window and screen, and (without a window) the user agent of a visible browser. A saved profile keeps its persona in persona.json and shows the same one at every start; a throwaway session gets one of its own that is never stored. Off launches the browser as it is. |

## input

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `input.mode` | string | `"fast"` | `REYA_BROWSER_INPUT_MODE` | Fast (the pointer travels on curved paths, keys are typed with a typist's rhythm; a click costs a few hundred milliseconds), careful (slower, with longer hovers and, in free-text fields, the odd typo corrected at once) or off (events are sent directly and text is inserted in one step). A session or a single action may choose another mode. |
| `input.speed` | number | `0.0` | `REYA_BROWSER_INPUT_SPEED` | `speed` scales every human pause: 0.5 is twice as fast, 2 half as fast. 0 uses the speed of the session's persona. |

## proxy

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `proxy.default` | string | `""` | `REYA_BROWSER_PROXY_DEFAULT` | The proxy of every session that names none and whose profile has none: http://host:port, https://host:port, socks5://host:port or socks5h://host:port. Credentials are never written here: name the secret that holds them in default_secret, or put &lt;secret&gt;NAME&lt;/secret&gt; placeholders in the URL. Empty means no proxy. |
| `proxy.default_secret` | string | `""` | `REYA_BROWSER_PROXY_DEFAULT_SECRET` | `default_secret` names the secret holding the default proxy's credentials: a basic_auth secret, or one whose value is user:password. The secret's domains must include the proxy (http://host:port unless it is an https proxy). |
| `proxy.check` | string | `"on"` | `REYA_BROWSER_PROXY_CHECK` | What happens before a proxied session starts: a request goes through the proxy, and on (the default) refuses to start the session when it fails, warn starts it with a notice, off skips the request. |
| `proxy.check_url` | string | `"https://api.ipify.org"` | `REYA_BROWSER_PROXY_CHECK_URL` | Fetched through the proxy by that check (http or https). The default, https://api.ipify.org, is an outside service run by a third party: each proxied session start sends it one plain GET request through the proxy (no cookies, no credentials, no page data), so it sees the proxy's exit address and the time; its answer, that address, is logged. Point it at a server of your own, or set check to off, to send nothing outside. |

## pace

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `pace.mode` | string | `"standard"` | `REYA_BROWSER_PACE_MODE` | Standard (the default: about 12 page loads a minute per site, with a short burst, and a back-off when a site answers 429 or 503), strict (half that) or off (no pacing; a site's 429 and 503 answers are still reported). A single call may ask to go slower, never faster. |

## geo

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `geo.mode` | string | `"auto"` | `REYA_BROWSER_GEO_MODE` | Auto (the default: when a session has a proxy and personas are on, the proxy's exit address is looked up in a country database, downloaded on first use into the cache directory, and the persona's language and time zone follow that country unless the session sets them), offline (the same, but the database is never downloaded: only a copy already in the cache is used) or off. The exit address is the one the proxy check (proxy.check_url) answered. When it gave none, a proxy.check_url of your own is asked for it through the proxy; otherwise, only in auto mode and with proxy.check not off, the built-in public echo services https://api.ipify.org and https://checkip.amazonaws.com (third parties, which see the proxy's exit address and nothing else) are asked, in that order. In offline mode, or with proxy.check off and no proxy.check_url, nothing is asked and the session says its location could not be aligned. |
| `geo.url` | string | `""` | `REYA_BROWSER_GEO_URL` | `url` overrides where the country database comes from: an http(s) `url` ({YYYY} and {MM} stand for the current month), a file:// `url` or an absolute path to a CSV file (first_ip,last_ip,country), gzip-compressed or not. Empty means DB-IP's free "IP to Country Lite" download. |

## screenshot

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `screenshot.max_dim` | integer | `1568` | `REYA_BROWSER_SCREENSHOT_MAX_DIM` | `max_dim` caps the longer side of a screenshot in pixels (the image is scaled down to fit). |
| `screenshot.max_bytes` | integer | `5242880` | `REYA_BROWSER_SCREENSHOT_MAX_BYTES` | `max_bytes` caps an encoded screenshot; a larger one is re-encoded at lower quality, then scaled down. |

## walls

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `walls.on_detect` | string | `"notice"` | `REYA_BROWSER_WALLS_ON_DETECT` | Notice (the default: the agent's result says so, and a stealth.wall event is published) or pause (the same, and the session is paused for a person: agents' driving calls are refused until the operator resumes it with `reya-browser session resume`). |

## dashboard

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `dashboard.enabled` | boolean | `true` | `REYA_BROWSER_DASHBOARD_ENABLED` | `enabled` serves the dashboard. |
| `dashboard.allow_remote` | boolean | `false` | `REYA_BROWSER_DASHBOARD_ALLOW_REMOTE` | `allow_remote` serves it on a listener that is not loopback (server.allow_remote). It is plain HTTP: use it only behind a network you trust, or reach it through an SSH tunnel. |
| `dashboard.login_same_site` | boolean | `false` | `REYA_BROWSER_DASHBOARD_LOGIN_SAME_SITE` | `login_same_site` lets the one-time sign-in link be followed from a page on the same site as the dashboard (the same registrable domain and scheme, such as another port of this host), not only opened directly. Links on other sites are still refused. Turn it on only when every page on that site is yours. |

## live

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `live.fps` | integer | `10` | `REYA_BROWSER_LIVE_FPS` | `fps` caps the frames per second sent to viewers (1..30). |
| `live.quality` | integer | `60` | `REYA_BROWSER_LIVE_QUALITY` | The JPEG quality of frames (10..95). |
| `live.max_width` | integer | `1280` | `REYA_BROWSER_LIVE_MAX_WIDTH` | `max_width` and `max_height` bound the size of frames in pixels. |
| `live.max_height` | integer | `800` | `REYA_BROWSER_LIVE_MAX_HEIGHT` | `max_width` and `max_height` bound the size of frames in pixels. |
| `live.max_viewers` | integer | `5` | `REYA_BROWSER_LIVE_MAX_VIEWERS` | `max_viewers` bounds the live viewers of one session (1..20). |
| `live.private_takeover` | boolean | `true` | `REYA_BROWSER_LIVE_PRIVATE_TAKEOVER` | `private_takeover` hides the page from agents while a person who took a session over in the live view works in it (no snapshots, reads or screenshots until it is handed back). |

## record

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `record.enabled` | boolean | `true` | `REYA_BROWSER_RECORD_ENABLED` | `enabled` keeps the action log. |
| `record.visual` | string | `""` | `REYA_BROWSER_RECORD_VISUAL` | `visual` chooses what a recording shows of the page: off, screenshots (the `thumbs` screenshots), dom (a DOM recording of each tab that the dashboard replays) or both. Empty follows `thumbs`: screenshots when `thumbs` is after or both, otherwise off (see VisualMode). With screenshots or both, `thumbs` off means after. Both are off by default. |
| `record.thumbs` | string | `"off"` | `REYA_BROWSER_RECORD_THUMBS` | `thumbs` takes small masked screenshots: off, after (each page action) or both (before and after). Each costs one masked screenshot on the action's path, so it is off by default. |
| `record.dom_rate_kb` | integer | `256` | `REYA_BROWSER_RECORD_DOM_RATE_KB` | `dom_rate_kb` bounds a session's DOM recording in KiB of events per second, averaged over a burst of sixteen seconds; what is over it is dropped with a marker (16..65536). |
| `record.dom_max_mb` | integer | `256` | `REYA_BROWSER_RECORD_DOM_MAX_MB` | `dom_max_mb` caps a session's compressed DOM recording; recording stops there (1..65536). |
| `record.locators` | boolean | `true` | `REYA_BROWSER_RECORD_LOCATORS` | `locators` records, for each element an action targets, the ways a later run could find it again (test id, label, text, CSS path, XPath …). It costs one call in our isolated world per targeted action. |
| `record.retention_days` | integer | `7` | `REYA_BROWSER_RECORD_RETENTION_DAYS` | `retention_days` removes recordings this many days after their last write; 0 keeps them. |
| `record.max_session_mb` | integer | `256` | `REYA_BROWSER_RECORD_MAX_SESSION_MB` | `max_session_mb` caps one session's log and screenshots; later commands are not logged. |
| `record.export_max_mb` | integer | `1024` | `REYA_BROWSER_RECORD_EXPORT_MAX_MB` | `export_max_mb` caps a trace archive. |
| `record.keep_network` | string | `"meta"` | `REYA_BROWSER_RECORD_KEEP_NETWORK` | `keep_network` saves the session's network log beside its recording when the session ends, so a later trace export includes it: off, meta (requests, headers, timings) or bodies (also text bodies, within the network layer's limits). It is masked and redacted like a HAR export. |
| `record.replay_timeout_ms` | integer | `10000` | `REYA_BROWSER_RECORD_REPLAY_TIMEOUT_MS` | How long a replay step waits for its element to be found and for the address it expects afterwards (500..120000). |
| `record.replay_max_steps` | integer | `200` | `REYA_BROWSER_RECORD_REPLAY_MAX_STEPS` | The most steps a replay script may have (1..1000). |

## pool

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `pool.size` | integer | `0` | `REYA_BROWSER_POOL_SIZE` | How many browsers the pool keeps ready; 0 (the default) turns it off. Pooled browsers count against sessions.max together with the sessions: the pool fills only the room the sessions leave and gives a browser up before a session would exceed the limit. |
| `pool.max_age` | duration | `"10m"` | `REYA_BROWSER_POOL_MAX_AGE` | `max_age` replaces a pooled browser this long after it started. |
| `pool.min_free_memory_mb` | integer | `1024` | `REYA_BROWSER_POOL_MIN_FREE_MEMORY_MB` | When the machine has less memory available than this, in MiB, the pool ends its browsers (one at a time) and starts none; 0 turns the check off. |

## cluster

| Key | Type | Default | Environment | Description |
|---|---|---|---|---|
| `cluster.local` | boolean | `true` | `REYA_BROWSER_CLUSTER_LOCAL` | `local` lets this service also run browsers itself when it has nodes: for sessions that ask for node "local", for persistent profiles that live here, and when no node can take a session. False makes it a pure router (the cleaner setup in production): a session is placed on a node or refused with NO_NODE_AVAILABLE. |
| `cluster.health_interval` | duration | `"5s"` | `REYA_BROWSER_CLUSTER_HEALTH_INTERVAL` | How often each node is asked for its health, capacity and the sessions it holds for this front. A node that does not answer is asked less often (up to a minute) until it answers again. |

## Other environment variables

These are read from the environment only; they are not configuration keys.

| Variable | Purpose |
|---|---|
| `REYA_BROWSER_CA_FILE` | PEM certificates to trust for that service, besides the system's |
| `REYA_BROWSER_CHROME_PATH` | the browser binary sessions use, ahead of discovery |
| `REYA_BROWSER_HOME` | one directory for data, configuration, cache, run files and logs (absolute path) |
| `REYA_BROWSER_INSTALL_DIR` | where install.sh puts the binary |
| `REYA_BROWSER_KEY` | an API key for client commands (key test) and the SDKs |
| `REYA_BROWSER_KEY_FILE` | a file (mode 0600) holding an API key |
| `REYA_BROWSER_NO_UPDATE_CHECK` | true turns off the background service's daily update check (as update.check = false) |
| `REYA_BROWSER_REPO` | owner/name of the GitHub repository releases come from (install.sh, update) |
| `REYA_BROWSER_URL` | the address of a service on another machine |
| `REYA_BROWSER_VAULT_KEY` | the vault key itself, when there is no OS keyring |
| `REYA_BROWSER_VAULT_KEY_FILE` | a file holding the vault key, when there is no OS keyring |
| `REYA_BROWSER_VERBOSE` | true logs debug details from tool commands and operator commands |

<!-- END GENERATED: configuration -->
