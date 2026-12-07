# Security

This page describes Reya Browser's security model in plain words: what it protects, the trust boundaries it draws, what it does not defend against, and a checklist for hardening a setup. To report a vulnerability, see [SECURITY.md](../SECURITY.md).

## What is at stake

Reya Browser drives a real Chrome. Persistent profiles keep your sign-ins, and the vault keeps passwords and keys that can be typed into the sites you allow. So anyone who can drive a session can act as you on those sites, and anyone who can read the data directory can take the profiles and, with the vault key, the secrets. The design keeps three things apart: the **agent** (a model and its tools), the **operator** (the person at the machine), and **web pages** (which are untrusted, including the ones the agent visits).

## Trust boundaries

### The agent and the operator

The agent and the operator have different credentials and different powers. See [concepts.md](concepts.md#operator-and-agent).

- The **agent token** (and every [API key](remote-access.md)) can call tools: open pages, click, fill, read, take screenshots, manage its sessions and profiles, and ask for a secret.
- The **operator token** is for the person: handing secrets over, answering secret requests, pausing and taking over sessions, forcing a session closed, reading recordings and metrics, managing webhooks, signing in to the dashboard and stopping the service. Agents never get it. The service refuses the operator token on agent routes and the agent token on operator routes (`OPERATOR_ONLY`, `AGENT_ONLY`).
- **No tool gives the agent a secret's value.** It types `<secret>NAME</secret>`; the value comes from the vault (or from the program that started the service), is typed only on the sites the secret allows, and is replaced by `[secret:NAME]` in results, snapshots, logs, recordings and events wherever the text comes from one of the secret's own sites (the sites it is allowed on; for a secret allowed on every site, the sites it was typed on). Found anywhere else (on another site, in a tab that held it or in any other; in a frame of another site; in a page that a frame or a window of another site can send anywhere; in the name of a cookie a request carries; or in the arguments of a tool call) it is not labelled: the result is withheld whole or the call refused (`SECRET_OUTPUT_WITHHELD`, `SECRET_INPUT_REFUSED`), the tab is closed, and a strike is recorded; `secrets.guess_limit` strikes (3 by default) lock the secret until an operator runs `reya-browser secret unlock NAME`. Nothing reacts to part of a value. No agent tool can store or read a value, or read or clear the strikes. Once a secret has been typed, script (`eval`), selectors that test what elements hold, mock and modify routes, and copy, cut and drag are usable only on tabs and sites that have never touched it in the session: refused on the sites it was typed on or sent to (in an address, a header or a body), on sites shown in a tab that held it (in the page or in a frame), and on every tab that held it (typed there, or it showed such a site) wherever that tab goes afterwards, together with every tab linked to it by an opener; a kept profile carries the sites into its later sessions until the operator clears them. Paste is refused in a session that typed a secret or has a window, and the session's own downloads stop being upload sources. In every tab a typed secret may have reached (a tab that holds one, a covered tab, and any tab showing a site one reached, in this session or an earlier one of a kept profile), text fields can only stay as they are or be replaced whole by `fill`, except fields holding only what the tool's own plain text accounts for: keys (other than Enter, Tab and Escape), `act type`, appending, filling one box of a code typed across boxes, undo, drops, and presses that step a number field are refused with `SECRET_FIELD_EDIT_REFUSED`, and so are characters and deleting keys sent anywhere but into such a field (the hidden input of an editor, a widget that handles keys itself). There, a field holding text the tool does not know is shown like a password in snapshots, covered in screenshots and left out of `read`, no result repeats what a field holds, and a navigation with a text directive (`#:~:text=…`), which would make the browser search the fields, ends the tab's use. All of this holds under either `secrets.eval_guard` setting. `secrets.eval_guard = "document"` is an operator opt-out that narrows the rules for script, selectors, routes, copy and drag back to the page the value was typed into, and gives up what the site and the window kept to script. See [secrets.md](secrets.md#once-a-secret-is-typed) for the exact rule and [What never reaches the model](secrets.md#what-never-reaches-the-model) for the limits (among them: a value that can be listed, such as a PIN, a short password or a common word, can be found by an agent that lists guesses, in some thousands of calls and two or three strikes, so store long random values; text on the allowed site that the agent can write from outside the browser answers guesses with labels and no strike, and so does a list that script the agent ran on that site before any secret reached it left in a cookie's value or in the site's storage, where a page of the site prints it back (the name of a cookie is the exception: a value there is counted); what the running sessions captured before the service learned a value (the network log, the console, events, the action log) is no longer shown to agents once a secret is added or provided; a page that was open before then is still usable, but a value found in it, in what it sends, or in a name or a setting an agent gave is withheld and counted like a value found on another site, so a page that already showed the value has to be opened again in a new tab; what the secret's own site stored before then (cookies, storage, what its servers kept) and shows again on a later page is not told apart from anything else that site shows; text a page draws into a canvas, an image or a video is not masked in screenshots; a site that displays a typed value back as text in a transformed form shows it, and so can a site the allowed site sends the value to; a site that completes, searches or checks what is typed against a saved value answers guesses of it; a value sent in a form masking does not recognise, over WebRTC or WebTransport, or from one site's servers to another's, does not make the receiving site covered; a file a page saved stays readable on disk by programs other than the service; a selector can test guesses of a stored value a page displays on a tab where script is allowed). If you store high-value secrets, take `eval` away entirely with `mcp.tools`.
- **CAPTCHAs, bot checks and sign-in walls go to a person.** The service recognises them and can pause the session for a human; it never solves or gets around them. See [human-in-the-loop.md](human-in-the-loop.md).

An agent can still do anything the browser can do on the sites it can reach, including with your sign-ins. Agents can be misled by what pages say (prompt injection). Limit what an agent can reach: give it throwaway sessions unless it needs a profile, give each secret the narrowest sites, and use `mcp.tools` or an API key's `--tools` to take away tools it does not need (for example `eval`).

### Web pages and the service

Pages in the driven browser can send requests to loopback addresses, so the local API defends itself against them:

- every route needs a bearer token (`UNAUTHORIZED` otherwise);
- a request over TCP must carry a loopback `Host` (or one listed in `server.allowed_hosts`), which defeats DNS rebinding;
- a request with a browser `Origin` that is not listed in `server.allowed_origins` is refused (`FORBIDDEN_ORIGIN`), and no CORS headers are ever sent;
- the Unix socket is mode `0600` in a `0700` directory, which browsers cannot reach;
- the dashboard refuses bearer tokens altogether and uses a one-time sign-in link and a SameSite=Strict cookie (see [human-in-the-loop.md](human-in-the-loop.md#how-the-dashboard-is-kept-from-agents)).

Scripts the agent runs in a page (the `eval` tool) are treated as untrusted too: a site where agent script ran is marked, and secrets are not typed there until the site has been cleaned (see `secrets.scripted_sites` in [secrets.md](secrets.md#scripted-sites)).

Chrome keeps its own sandbox. The service has no setting that turns it off for a normal user. On Linux as root, Chrome's sandbox cannot work, so the service adds `--no-sandbox` and warns: a compromised page would then not be confined. The Docker image runs as an unprivileged user for that reason (see [docker.md](docker.md#chromes-sandbox)).

### Other users of the machine

Directories are created `0700` and token and key files `0600`; a symlinked data directory is refused. Metrics take the operator token, because other local users and pages can reach the loopback port. The vault refuses a key file that others can read or write, and a key file inside the data directory. A proxied session's forwarder is an unauthenticated listener on a loopback port for as long as the session is open: any local process that finds the port, another user's included, can send traffic through that session's proxy with its login, though it never sees the login itself.

### Other machines

With the defaults the service listens on loopback and a Unix socket only. Listening anywhere else needs `server.allow_remote = true`, both tokens set explicitly, and TLS (or an explicit `server.insecure_remote = true`). Agents on other machines use API keys with optional expiry, address, tool, profile, secret and rate limits; the agent token and the operator token are refused from other machines unless you allow them. Repeated refused credentials from one address lock it out for a while. See [remote-access.md](remote-access.md#threat-model).

### Releases and updates

`install.sh` and `reya-browser update` download release archives from GitHub over HTTPS and check them against the release's `checksums.txt` (SHA-256). Releases are not signed yet, so a checksum file from a compromised release would not be detected. `reya-browser browser install` checks Chrome for Testing downloads against the published hashes when there are some. The daily update check only reads which release is newest; it never downloads anything (see [service.md](service.md)).

## What is not covered

- Someone who controls your account on the machine, or can read the data directory and the vault key, has everything the service has.
- A site can still tell that it is being automated by means the [stealth](stealth.md) measures do not cover; stealth is not a security boundary.
- The service cannot stop an agent from doing harm on a site it is allowed to use. Reya Browser is for automating your own accounts and workflows: see the [acceptable use policy](../ACCEPTABLE_USE.md).
- This page describes macOS and Linux. Windows support is new: the README's [Windows](../README.md#windows) section lists what differs there.

## Hardening checklist

- Keep the defaults: loopback and the Unix socket only, `server.allow_remote = false`, `server.operator_remote = false`, `server.agent_token_remote = false`.
- Run as a normal user, never as root, so Chrome keeps its sandbox. In Docker, keep the provided seccomp profile instead of `seccomp=unconfined`.
- Do not put tokens in `config.toml` in plain text unless the file is `0600`; prefer the generated token files or `server.api_token_file` and `server.operator_token_file`.
- Keep the vault key out of the data directory (OS keyring, or `REYA_BROWSER_VAULT_KEY_FILE` pointing elsewhere), and back it up separately.
- Give each secret the narrowest `--domains`, and `--sessions` where it applies. Avoid `--any-domain`.
- Use throwaway sessions for agents that do not need a signed-in profile.
- Turn off tools an agent does not need with `mcp.tools` (or a key's `--tools`), especially `eval`: always, if the vault holds high-value secrets.
- Leave `secrets.scripted_sites` at `auto` or set it to `refuse`, and `secrets.eval_guard` at `site`.
- Set `walls.on_detect = "pause"` if a person should look at every CAPTCHA or bot check.
- For remote agents: TLS (`server.tls_cert`, `server.tls_key`), one API key per agent with `--expires`, `--cidr` and the fewest tools, profiles and secrets; list reverse proxies in `server.trusted_proxies`; keep the dashboard local (`dashboard.allow_remote = false`).
- Keep `record.retention_days` short if recordings may hold personal data, and remember that `record.keep_network = "bodies"` keeps response bodies.
- Send `secret.requested`, `stealth.wall` and `session.paused` to a [webhook](observability.md#webhooks) so a person is told when an agent waits.
- Run `reya-browser doctor` after changing the configuration; it checks file modes, keys, certificates and the vault.

## Reporting a vulnerability

See [SECURITY.md](../SECURITY.md).
