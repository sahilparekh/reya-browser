# Secrets

This page covers how agents use passwords, API keys and other secrets without ever seeing them: the encrypted
vault, `<secret>NAME</secret>` placeholders, the site rules that limit where a value may be typed, secrets handed
over by a host program, secret requests answered by a person, and the masking that keeps values out of every
output.

## How it works

An agent never receives a secret's value. It types a placeholder such as `<secret>APP_PASSWORD</secret>` into a
field; the service replaces the placeholder with the real value inside the browser, at the last moment, and only
when the field's page is on a site the secret allows. Every value the service knows is then hidden again in
everything that flows back to the agent.

**If you store high-value secrets, turn `eval` off.** Masking recognises a value only in the forms it knows, and
script the agent runs in a page (the `eval` tool) can read a typed value and return it reversed, sliced or encoded.
The service refuses `eval` on every tab and site that has touched a typed secret (see
[Once a secret is typed](#once-a-secret-is-typed)), but it can follow a value only as far as the browser shows it
where it goes (see [the limits](#what-never-reaches-the-model)). If losing a secret would be serious, take the tool
away: set `mcp.tools` (or `REYA_BROWSER_MCP_TOOLS`, or `reya-browser mcp --tools`) to the list of tools your agents
need without `eval`, and give API keys a `--tools` list without it.

Values come from one of two places, chosen by `secrets.source`:

| `secrets.source` | where values come from |
|---|---|
| `vault` (default) | the built-in encrypted vault on this machine |
| `host` | values handed over by the program that runs reya-browser, kept in memory per session |
| `vault+host` | both; a host value shadows a vault value of the same name in its session |
| `off` | placeholders are refused |

## The vault

### Store a secret

Secrets are added by the person at the terminal (or in the dashboard), never by an agent:

```bash
reya-browser secret add APP_PASSWORD --domains app.example.com
reya-browser secret add APP_USER --kind username --domains app.example.com
printf '%s' "$TOKEN" | reya-browser secret add API_TOKEN --kind api_key --domains api.example.com --stdin
reya-browser secret remove APP_PASSWORD
```

`secret add` asks for the value without echo, or reads it from standard input with `--stdin`. The value is never
shown again. Its flags:

| flag | meaning |
|---|---|
| `--domains` | comma-separated sites the secret may be typed into (`example.com`, `*.example.com`) |
| `--any-domain` | allow every site (not recommended) |
| `--kind` | `password` (default), `username`, `api_key`, `totp_seed`, `basic_auth` or `note` |
| `--note` | a note shown to agents |
| `--sessions` | comma-separated session names (or `profile:NAME`) that may use it; empty means any |
| `--embed-origins` | comma-separated origins allowed to embed the login frame, or to open the login page in a window they keep a reference to |
| `--stdin` | read the value from standard input instead of prompting |

Names are UPPER_SNAKE (a name that cannot be normalised is refused with `SECRET_NAME_INVALID`).

Agents can list names and describe a secret (its kind, sites and note, never its value) with the
[`secret` tool](tools.md#secret); the same is available on the command line:

```bash
reya-browser secret list
reya-browser secret describe APP_PASSWORD
```

### Site rules

Each secret lists the sites it may be typed on. A fill is allowed only when the frame that holds the field, and
every frame above it, is on an allowed site; otherwise it is refused with `SECRET_DOMAIN_DENIED` or
`SECRET_FRAME_DENIED`, and nothing is typed. A frame above the field may also be on one of the secret's embedding
origins (`--embed-origins`). The same goes for windows: a stored secret is not typed in a tab that is linked by
an opener to a window (one opened the other and a reference is kept) which shows, or showed while linked, a site
that is neither allowed nor an embedding origin, because that window can send the tab anywhere; nor on a site
that such a site sent a form with files in that tab (`SECRET_FRAME_DENIED`; see [Masking](#masking)). One-time
codes are typed there all the same. Patterns:

| pattern | matches |
|---|---|
| `app.example.com` | that host exactly, over https, any port |
| `*.example.com` | any subdomain of example.com, not example.com itself |
| `.example.com` | example.com and every subdomain |
| `http://app.example.com` | also allow plain http (otherwise http is refused, except on loopback) |
| `app.example.com:8443` | only that port |
| `*` | any host (the explicit `--any-domain` opt-in) |

Host names are converted to ASCII, lower-cased and stripped of a trailing dot. Wildcards are allowed only as the
whole leftmost label, IP addresses only as exact hosts, and patterns that cover a whole public suffix (`*.com`,
`.co.uk`) are refused. A plain-http page that the pattern did not opt in to gets `SECRET_INSECURE_ORIGIN`.

`--sessions` limits a secret to named sessions or to sessions of a profile; other sessions get
`SECRET_SESSION_DENIED`.

### The vault key

Values are sealed per record with XChaCha20-Poly1305 under a 32-byte master key. Each record's name, kind and scope
(sites, embedding origins, sessions) are bound to its ciphertext, so editing the file to widen a secret's scope
makes that record fail to decrypt. The vault lives in the `vault` folder of the data directory
(`reya-browser paths` prints it). The master key never lives in the data directory. It comes from, in order:

1. `REYA_BROWSER_VAULT_KEY`: a base64-encoded 32-byte key. It is read once and removed from the process
   environment, so child processes do not inherit it.
2. `REYA_BROWSER_VAULT_KEY_FILE`: a file holding the encoded key (Docker secrets, systemd credentials). The file
   must belong to you with mode `0600` or `0400`, or belong to root with no write access for group or others in a
   directory others cannot write. A key file inside the data directory is refused, so a backup of that directory
   holds only ciphertext.
3. The OS keyring (macOS Keychain, or the Secret Service on Linux), under the service name `reya-browser`.

Every source that answers must hold the same key (`VAULT_KEY_CONFLICT` otherwise). On a desktop the first
`secret add` creates the vault and stores a new key in the keyring. On a server without a keyring, create a key
yourself and point the service at it before the first `secret add`:

```bash
mkdir -p ~/.reya-vault-key && chmod 700 ~/.reya-vault-key
(umask 077 && head -c 32 /dev/urandom | base64 > ~/.reya-vault-key/key)
export REYA_BROWSER_VAULT_KEY_FILE=~/.reya-vault-key/key
reya-browser secret add APP_PASSWORD --domains app.example.com
```

Set the same variable wherever the service runs (`reya-browser start`, `daemon`, `mcp`). Without a key the vault
cannot be opened: placeholders are refused and the secret tool says why (`VAULT_KEY_UNAVAILABLE`).
`reya-browser doctor` checks the vault and its key.

Keep a copy of the key somewhere safe: without it the vault cannot be decrypted.

## Placeholders

A placeholder is expanded only in text that is typed into a field:

- the `value` and `fields` of [`fill`](tools.md#fill);
- the `text` of [`act`](tools.md#act) with `action: "type"`;
- the `text` answer to a JavaScript prompt in [`dialog`](tools.md#dialog);
- the login part of a new session's `proxy` URL in [`session`](tools.md#session) create;
- the `params` of a replay run or save in [`record`](tools.md#record), which pass it on to the step that types it.

Anywhere else (a URL, a script, a selector, a file path, a network mock body, a wait pattern) a placeholder would be
sent as literal text, so it is refused with `SECRET_PLACEHOLDER_NOT_ALLOWED`. A malformed tag is refused with
`SECRET_PLACEHOLDER_INVALID`; a secret name the vault does not know gets `SECRET_UNKNOWN`.

```bash
reya-browser fill '#email' '<secret>APP_USER</secret>'
reya-browser fill --args '{"fields":{"#email":"<secret>APP_USER</secret>","#password":"<secret>APP_PASSWORD</secret>"},"submit":"enter"}'
```

A `basic_auth` secret holds a user name and password: type its parts as `<secret>NAME.username</secret>` and
`<secret>NAME.password</secret>`, or name it as a [proxy's credentials](#proxy-credentials). A site's HTTP
authentication challenge (the browser's own sign-in prompt) is not answered with it: such a prompt is left to the
browser.

**One-time codes (TOTP).** A `totp_seed` secret holds an `otpauth://totp/` URL, the one an authenticator app
reads from a QR code (most sites also show it as text, or show the base32 secret you can put in such a URL).
Store it with `reya-browser secret add NAME --kind totp_seed --domains SITE` and have the agent type
`<totp>NAME</totp>`: the service computes the current code (RFC 6238: the URL's `algorithm` SHA1, SHA256 or
SHA512, default SHA1; `digits` 6 to 8, default 6; `period` in seconds, default 30) and types it like any other
secret, only on the sites the secret allows. The seed never leaves the vault; the URL and the bare seed are masked
in every output, and the typed code is treated as a secret value. `<secret>NAME</secret>` on a `totp_seed` secret is
refused (`SECRET_KIND_MISMATCH`): only codes are typed. Host secrets cannot hold seeds. A wrong clock gives wrong
codes, so keep the machine's time synchronised.

## Host secrets

A program that starts reya-browser can hand it secrets that exist only in memory, for that program's sessions. Set
`secrets.source` to `host` or `vault+host`. The hand-over is a JSON list:

```json
[
  {"name": "APP_PASSWORD", "kind": "password", "value": "…", "domains": ["app.example.com"]},
  {"name": "API_TOKEN", "kind": "api_key", "value": "…", "any_domain": true}
]
```

Each entry takes `name`, `value`, `kind` (`password` by default, `username` or `api_key`), `domains` (the same
patterns as the vault), `any_domain` and `embed_origins`.

- **Stdio MCP:** `reya-browser mcp --secrets-file FILE` reads the list from a regular file that belongs to you and
  that no one else may read or write (mode `0600`), or `--secrets-fd N` from an inherited file descriptor (3 or
  above), which is closed after reading. Give one or the other.
- **Background service:** `PUT /v1/sessions/{id}/secrets` with the operator token replaces the host secrets of one
  open session; `DELETE` on the same route removes them. The agent token is refused. Without the host source the
  route answers `HOST_SECRETS_OFF`.

Replaced or forgotten values stay known until the service process ends, not only while a session holds them,
because a page or log may still show them. They can no longer be typed, but they are still masked, and a tool call
that holds one is still refused. Both apply to every session of the service, also to one that was never handed the
secret. A value keeps the sites it was handed over with, so its own site can go on showing it (see
[Masking](#masking)).

Hand a session its secrets before the agent works in it. A value the service did not hold yet, handed over while
sessions run, takes what all of the service's sessions captured so far away from agents, and a call that is
running in any of them at that moment returns `SECRETS_CHANGED` (see
[When the service learns a value](#when-the-service-learns-a-value)). Values the service holds already change
nothing, so a program that hands every session the same values pays this once; one that hands each session
values of its own pays it at every hand-over, in every session that runs then.

## Secret requests

When an agent needs a secret that does not exist yet, it can ask a person for it and wait:

```bash
reya-browser secret request APP_PASSWORD --purpose 'Sign in to app.example.com' --domains app.example.com
```

The call blocks until the person answers, declines (`SECRET_REQUEST_DECLINED`), or the request times out
(`SECRET_REQUEST_TIMEOUT`; an unanswered request stays open for 30 minutes). A session may have at most three open
requests (`SECRET_REQUEST_LIMIT`). A `secret.requested` event is published, and can be sent to a
[webhook](observability.md#webhooks) so someone is notified.

The person answers through the operator channel, which no agent call reaches:

```bash
reya-browser secret provide                         # list open requests
reya-browser secret provide work APP_PASSWORD       # answer one (asks for the value without echo)
```

or in the [dashboard](human-in-the-loop.md#dashboard), or with the operator routes `GET /v1/secrets/requests` and
`POST /v1/secrets/requests/{id}`. The value goes to the session's host secrets or to the vault and is never shown
again. It is usable only on the sites you confirm. A requested site counts as the page's own only when it names
exactly the origin of the https page the session shows: the same host, with no wildcard (`*.`) or leading dot, no
`http://`, and no port or the page's own (a pattern without a port allows every port, so it counts only for a page
on the default one). Such a site is taken; every other one (a sibling subdomain, a wildcard or dot pattern, plain
http, another port, another site, or any site when the page is not https) is shown with a warning and asked about
(without a terminal it is left out unless `--domains` names it). The page is the one the session showed when the
request was made: the listing, the command line and the dashboard show that origin, and say so when the session's
page has moved since (and where to). An answer that names no sites (the operator route) stores only that origin, and
is refused when no requested site is that, or with `SECRET_SCOPE_INVALID` when the session's page has moved since
the request (the agent could take it elsewhere between the listing and the answer); name the sites then.
`--domains` replaces the requested sites. Requested sites are kept and shown with their hosts in ASCII form
(`xn--pple-43d.com` for an `apple.com` written with a Cyrillic letter), so a lookalike host shows as what it is. The
agent learns only that the secret was provided (`secret.provided`).

The purpose and sites of a request were written by the agent. Check them against the page the session shows before
you answer. When you answer, the service learns a value: what its running sessions captured before that is no
longer shown to agents (see [When the service learns a value](#when-the-service-learns-a-value)).

## Masking

Every value the service knows (vault values, host secrets, and values replaced in the last 24 hours) is looked for
in everything that goes back to an agent, to a file or to a log: tool results, snapshots, page text, network logs
and HAR exports, console messages, events, errors, the action log, traces, DOM recordings, webhooks and logs. A
value of at least 6 characters is matched in all upper case and all lower case too. Common encodings of a value are
matched as well, for values of at least 8 characters: percent-encodings, base64 (padded or
not, URL alphabet or not, alone or inside a longer blob), hex, JSON, `\u` and HTML escapes (numeric character
references in any spelling: decimal or hexadecimal, either case, with leading zeros, with or without the
semicolon); the encodings software
stacks on one another (a percent-encoding percent-encoded again, JSON inside a JSON string, JSON or base64
percent-encoded, base64 of a percent-encoding); and the value's bytes in UTF-16 and, for a value with accented
characters, in windows-1252. Values shorter than 4 characters are never masked, and values of 4 or 5 characters
only as standalone tokens, because shorter strings would hide ordinary text; do not store values that short.

What happens to a value that is found depends on where the text that holds it came from. Each text is judged by
its own place, whatever tab or call it was found through: the page or the frame it was read from, the page that
sent a request, the address a response came from, the page that wrote a console line.

- **On one of the secret's own sites**, the value is replaced by `[secret:NAME]`. A secret's own sites are the
  sites it is allowed on: its `--domains` patterns, matched the way they are matched for typing (see
  [Site rules](#site-rules): `app.example.com` does not cover `login.example.com`, `.example.com` covers both, and
  plain http counts only where the pattern opted in). This is the ordinary case, the site showing back what it was
  given: a settings page that repeats the value, the next page of a form, the sign-in request and what answers it
  in the network log, a console line of the site's page. A request that a page of the secret's own site sends to
  another site is that page's own doing and is labelled too. A second site within the secret's scope (the
  application a sign-in page hands over to, when the scope names both) is one of its own sites like the first.
  A tab that had held no secret comes under the rules for typed secrets when it is found showing one on the
  secret's own site (see [Once a secret is typed](#once-a-secret-is-typed)); that happens without a strike only
  when the agent has run no script there.
- **A secret allowed on every site** (`--any-domain`, or a host secret with `any_domain`) has no list of sites, so
  its own sites are the sites the service typed it on: in this session, or, with a kept profile, in earlier ones
  (the profile's `secret-sites.json` keeps, for each site, the names typed there, never a value). An unrestricted
  secret is labelled only on the sites it was typed on, and found anywhere else it is withheld and counted.
- **Anywhere else**, the value is not labelled. That is: a tab and a site no secret reached; a tab that held a
  secret and was then taken to a site outside the secret's scope; a frame of such a site inside a page of the
  secret's own site; a site outside the scope that was sent the value (in an address, a form, a redirect) and
  shows it, sends it on or sends it back; text whose place cannot be told. The whole result is withheld with
  `SECRET_OUTPUT_WITHHELD`, an error that is the same whatever was found, under whatever name, wherever it stood;
  the tab is closed and answers no more calls; the sites that are not the secret's own become sites a secret
  reached, and tabs that show one later (in later sessions of a kept profile too) are closed the same way; the
  tab's network and console entries are hidden, those already listed too; and a **strike** is recorded against the
  secret (see [Guessing](#guessing)). One text of another site is enough: a page of the secret's own site with a
  frame of another site whose text holds the value is withheld whole, and a page with such a frame that does not
  hold it is shown as usual. A tab that can no longer be read when the value is found (it closed itself, or its
  page stopped answering) is judged by the page it was last known to show, and is a strike when that is not known.
  Conditions the agent writes about a tab's address or title (`wait`, the `until` of a login) are asked of the
  same text, judged the same way.
- **On a page that was open before the value was known**, on any site, the value is not labelled either: such
  a page is not a place of the secret's own, and a value found in it, or in what it sends, is withheld and
  counted like one found on another site. A page from before that does not hold the value is shown as usual, and
  a stored secret can still be typed into it (see [What was already there](#what-was-already-there)).
- **In a name or a setting an agent gave** (a session, a profile, a client, a pause reason), the value is never
  labelled: the name is shown as `[withheld]` and a strike is recorded once for it.
- **In the name of a cookie**, the value is never labelled either. The network log shows the names of the
  cookies a request carries and hides their values, and a cookie's name is the text of whoever set the cookie: a
  response of the site, a script of its page, or a script an agent ran on the site while it could (see
  [Scripted sites](#scripted-sites); cleaning a site keeps its cookies). The browser does not tell which. So a
  request that carries a cookie whose name holds a stored value is not stored, on the secret's own site and in a
  tab under the secret rules too: the tab is closed and a strike is recorded, as for a value found on another
  site. Cookies whose names hold no value are listed as before, and a cookie that holds the value in its value
  (a site that keeps what was typed) is the site's own and is listed by its name, with the value hidden.
- **Who can send a page somewhere counts with it.** The address a text comes from says who serves the page, not
  who chose what the page was asked for: a page can send the frames inside it to any address, and a window that
  opened another window, or was opened by one, can do the same to it for as long as one keeps a reference to the
  other. What the site then repeats of that address or form is the sender's text on the site's page. So a text
  from the secret's own site is labelled only when the pages around its frame, and every site the windows linked
  to its tab by an opener have shown while linked, are the secret's own sites too, or origins the secret may be
  typed inside (`--embed-origins`). Otherwise it is withheld and counted like text of another site. A link that
  opens a new tab the ordinary way (`target="_blank"`) keeps no reference and links nothing, and a tab the agent
  opens with `tabs` (`action: "new"`) is linked to none. A page that sends its own tab on (a link, a form, a
  redirect) is judged by what it asks for, as the request leaves: its address, its headers and its body are that
  page's text. One thing the browser does not report with the request is the content of a form with files, or
  of a body over 64 KiB (that one is read a moment later and judged then, the files never); when a page of another
  site sends such a form to the secret's own site, what that site's pages show in that tab from then on may
  repeat it, so they are judged with the sender as a place above them too, and so is what answered the request
  in the network log. To keep an honest sign-in from ending in a strike, a stored secret is not typed at all in
  a tab linked that way to a site outside its scope and its embedding origins, or on a site that was sent such a
  form there: the call is refused with `SECRET_FRAME_DENIED` before anything is typed, and nothing is counted.
  Open the sign-in page in a tab of its own, or have the operator add the other site to the secret's
  `--embed-origins`.
- **Traffic of a service worker or a shared worker** belongs to no tab. An entry of it that holds a stored value is
  left out of the network log and the console, and never listed with a label: without a strike when the worker
  runs on one of the secret's own sites (judged as a page there would be), with one otherwise. The page's own
  request, which the worker answered, is listed as usual.
- **In the arguments of a tool call**, in any argument of any tool (the steps of a `batch` too), the call is
  refused before anything runs with `SECRET_INPUT_REFUSED`, which names neither the secret nor the argument, and a
  strike is recorded. Type a stored value with its placeholder; a placeholder is not a value.

  One place is left out, for sign-in pages that take a key in their address: the address a call opens (the `url` of
  `open`, of `tabs` with `action: "new"` and of `human` with `action: "login"`, in a `batch` too). The call runs,
  with no strike, when the address is on one of the secret's own sites, the value is not in its host or login part,
  and the value cannot be found by guessing: 20 characters or more, with letters and digits and at least ten
  different characters. A shorter value is refused there as anywhere, since the label on the page that opens would
  tell a right guess from a wrong one. So is the value of a secret allowed on every site, which has no site of its
  own. When the active tab shows a page of another site, the address opens in a new tab. If the site sends the
  value on to a site outside the secret's scope, that is a strike as always.
- **On a secret's own site, in a session that was not given it** (a host secret of another session, or a value
  replaced, forgotten or deleted that is still masked), a value that cannot be guessed, as above, is labelled with
  no strike. A shorter one is withheld and counted. After a restart the service no longer knows the sites of a
  vault value deleted before it, and withholds that value everywhere until it is forgotten (24 hours).
- **In files only an operator reads** (HAR exports, traces, DOM recordings, the action log, logs, webhooks), the
  value is replaced by `[secret:NAME]`. What was withheld from the agent, or dropped from the network and console
  logs, is not in these files either.

**List every site that shows the value.** A secret's scope should name every site that legitimately displays or
receives it in its address: the sign-in site and the application behind it, an identity provider that repeats
what was typed, a second domain the product uses. When the allowed site hands the value to a site outside the
scope and that site shows it (a redirect that carries the value in the address of another site whose page prints
its address, say), the result is withheld, the tab is closed and a strike is recorded, although nobody guessed
anything: the service cannot tell that page from one written to test guesses.

User names (`--kind username`, and the user name of a `basic_auth` secret) and one-time codes are replaced by
`[secret:NAME]` everywhere and never withheld or counted: a user name is not a value to keep from guessing, and a
code is spent when it is typed. A one-time code is masked only in the session that typed it, while it is open.

Only whole values are recognised, and nothing reacts to part of one. A part of a value that a page shows (a value
cut short, "ends in 4821", the first characters while it is typed) is not masked, and text that holds the start or
the end of a value comes back exactly as it was written, whether or not it does. So nothing the service does to a
text tells an agent anything about a value other than whether the whole value is in it. Text is masked whole
before anything shortens it, so a cut never leaves the start of a value showing; where the text would have to be
cut before it could be masked, it is left out instead (the text or an attribute of an element longer than 2,000
characters in the action log's locators, an attribute longer than 4,096 characters in `read`, a value the browser
shortened in the preview of a logged object, which the console shows as "(long value, not shown)"). The size, the
place and the number of labels in a result follow from where whole values stood and from nothing else. A result
that lists other tabs (their addresses and titles, their downloads) shows each as that tab's text may be shown,
whatever tab the call was for. A value with a character
put inside it, or an end cut off, is not recognised. So in every tab a typed secret may have reached, what text
fields hold is hidden, and they cannot be edited (see [A field that holds a secret](#a-field-that-holds-a-secret)).

**While a secret is typed**, and for one second after the call that typed it returns, what the session's pages
send and log is kept from the agent: network entries, console lines and their events captured then are never
listed (they are treated like what is captured under a private pause, and are left out of HAR exports too). A page
that sends what a field holds on every key (search-as-you-type, validation, analytics) would otherwise show the
starts of the value in the network log. The rule goes by time alone and compares nothing with the value. One kind
of request stays in the network log: the one that loads a tab's own page, so a form sent the ordinary way by the
call that typed (`fill` with `submit`) is listed, the value hidden in it as everywhere else. Its cost: any other request the
page makes within that second, such as a sign-in a script sends at once (a `batch` that types and clicks, a
replay), is not in the network log, and no network event of that second is in the event stream. Its limit: a page
that sends the starts of a value later than that (requests queued one behind another on a slow connection), or
that loads itself again on every key, is not covered by it.

### When the service learns a value

What a session captures is judged when it is captured, with the values the service knows at that moment. A
request, a console line or an event captured before a value was known was judged without it; masked when it is
listed later, it would show `[secret:NAME]` exactly where the value stood, and on text an agent chose that label
answers a guess. So the rule is by time:

**When the service learns a value, what its running sessions captured before that moment is no longer shown to
agents.** All of it, whether or not it holds the value: nothing is compared with the value to decide, so nothing
is labelled, no strike is recorded, and what is hidden says nothing about the value.

The service learns a value when a secret is added to the vault it has open, or its value is replaced there (in
the dashboard), when the program that runs the service hands a session or a connection a value the service did
not hold yet (see [Host secrets](#host-secrets)), and when a person answers a
[secret request](#secret-requests). Removing a secret, changing its sites, unlocking it, and handing over values
the service holds already hide nothing. Typing a one-time code hides nothing either (codes are labelled
everywhere, see [Masking](#masking)). The service has one set of values, so the rule applies to every session it
runs, not only the one that asked.

What is no longer shown, in every session that was running:

- the network log: requests, their headers and bodies, and the messages of a WebSocket or an event stream opened
  before (the whole connection, with what it carries afterwards); `network list` says how many requests it left
  out, `network get` answers that the request is no longer available, and a HAR export leaves them out;
- console lines, with a count of those left out;
- events: the `events` tool counts those it left out, and the event stream (`GET /v1/events`, with `since` or
  `Last-Event-ID`) leaves them out when it replays;
- notices not delivered yet (a blocked popup, a download, failed requests), and the text of a dialog that opened
  before: the dialog keeps its id and can be dismissed (a sign-in chooser from before can only be dismissed);
- downloads from before: `downloads list`, `get` and `wait` leave them out (the files stay in the session's
  download folder for the operator);
- the action log: `record log` counts the commands it left out, and a trace an agent exports (`record export`)
  holds only later commands and events, with a note;
- what a route rule added before was given: the rule keeps working and is listed by its id and action only, with
  a note (remove it and add it again to see it);
- scripts an agent saved from the action log into the session (`record save`): a script saved before is refused
  with `REPLAY_SCRIPT_INVALID` (do the task again and save again), and a script saved after is made only of later
  commands. Scripts in the operator's library are not affected.

The next result of each session carries one `secrets.changed` notice that says so. A call that was running when
the value arrived returns `SECRETS_CHANGED` instead of its result: what it did was done, but what it read was
read without the value, so none of it is returned (look at the page again, or repeat the call if it only read
something). Its arguments are judged again with the new value, as they would be a moment later: a call whose
arguments held it is a strike. `secret request` itself returns as usual once it is answered, and a purpose that
listed the value is a strike; a `batch` or a replay that holds a `secret request` step returns `SECRETS_CHANGED`
when the request is answered, so ask for secrets in a call of their own.

What is captured after that moment is treated as always: labelled on the secret's own sites, withheld and counted
elsewhere.

#### What was already there

A page that was open before the value was known cannot be hidden by time: it is what the agent works with, and
an honest agent opens the sign-in page first and asks for the secret second. Such a page stays usable. A
snapshot, `read`, a screenshot, and the addresses and titles of the open tabs are taken when they are asked for,
and **a page from before that does not hold the value is shown exactly as it would have been**.

What changes is one thing: **a page from before a value is not a place of that secret's own, whatever site it is
on.** Until the value was known, no call was refused for holding it and nothing was judged with it, so an agent
could put lists of guesses wherever it liked, on the secret's own site too: in the address of a page it opened
there, or in a page that repeats what it was asked for. A label on a page that still stands from then would say
which guess is the value. So where a page from before holds the whole value (in its address, its title, its
text, a frame, a field, a screenshot, what it logs, sends or receives), the value is not labelled: the result is
withheld with `SECRET_OUTPUT_WITHHELD`, the tab is closed and a strike is recorded, exactly as for a value found
on a site outside the secret's scope. What such a page logs, sends or receives is judged as it happens, whether
or not anything reads the page. A list of tabs is judged tab by tab, so each tab that holds the value is closed
and counted once, and the tabs that do not are listed as before.

What counts as from before, in every tab of every session the service runs:

- A page counts from the moment its request was sent, for as long as its document lives. A change of its address
  within the document (`pushState`, a fragment) is the same page.
- A page the browser loads again from the tab's history counts from when its history entry was made: a reload,
  going back or forward, a page restored from the browser's back-forward cache. Its address, and the form it
  sends again, were written then.
- An empty or inline page (`about:blank`, a `blob:` or `data:` address) counts from the page that made it; a new
  window counts from the page that opened it until it loads something; a page the browser prepared ahead of its
  use counts from the oldest page of its session.
- A page an agent's call opens counts from that call at the latest: the address was in the call's arguments,
  which were judged with every value known then.
- A tab that the cleaning of a scripted site opens again (see [Scripted sites](#scripted-sites)) loads the
  address the old tab had, and its page counts from where the old tab's page did.
- A page is from before only for the values that became known after it. Each value has its own moment: a value
  that replaces another is known from the replacement, and a value that is added again after it was removed is
  known from when it was added again. A removed or replaced value goes on being looked for meanwhile (for 24
  hours in the vault, and for as long as the service runs when the program that runs it handed it over), so a
  call that holds it is still refused and there is no time in between at which guesses of it can be put in
  place. For the values the service knew when it started, no page is from before.

A page reached from an old one is a new page. What the old page asks for to get there is judged as the request
leaves: a request sent by a page from before a value (a link, a form, a script's request, a redirect), or sent
into a tab while a window linked to it by an opener is from before it, that holds the value in its address, its
headers or its body is a guess sent on. The tab is closed and a strike is recorded, as for a call whose
arguments hold the value. A request that does not hold it goes through, and the page it leads to is labelled
like any other page of the secret's own site.

The browser has pages of its own that repeat the addresses a session visited: the shortcuts of its new-tab page
(for every site, the address typed there last) and its history page. For each address such a page asks the
browser itself for an icon, with a request that carries the address, whenever the browser draws the page again,
which it may do by itself at any time, also after the tab that showed the address has closed. A request a page
of the browser sends to the browser itself about another address is not captured: it is in no network log, with
`filter.internal` or without, and nothing is counted for it, whatever the address holds. So an address that was
counted where its tab showed it is not counted a second time, in the tab of the new-tab page, when the browser
repeats it. Everything else a page of the browser sends is captured as before.

Typing a stored secret is the one thing that makes an old page new, so that the ordinary order works: open the
sign-in page, ask for the secret, type it there. Before the first character of a stored secret goes into a
page that is from before its value (or into a tab linked by an opener to such a page), the service reads
everything the page holds that could be shown or sent (its address, title, history state, window name and
referrer, the text and attributes of every frame, open shadow trees, what its fields hold) and looks for the
value, as it does in the arguments of a call:

- Not found: the secret is typed, and the page counts from that moment. What it shows afterwards (the field,
  the value repeated by the site, the form it sends, the page it leads to) is treated as on any page of the
  secret's own site. No strike, nothing withheld.
- Found: nothing is typed, the call returns `SECRET_OUTPUT_WITHHELD`, the tab is closed and one strike is
  recorded.
- The page cannot be read whole (it holds more than 8 MiB of text, or a frame does not answer): nothing is typed
  and the call returns `TEXT_REFUSED`, with no strike. The answer to a JavaScript prompt of a page from before is
  refused the same way, since a page that waits on a prompt cannot be read. Open the page again in a new tab and
  type there.
- The page changes while it is read: nothing is typed and the call returns `SECRET_TARGET_CHANGED`. Try again.

The read sees what the page holds, not what the site keeps elsewhere; see
[What never reaches the model](#what-never-reaches-the-model) for that limit.

Names and settings are the other thing an agent writes that the service repeats: the name of a session, of a
profile and of a client, the reason given for a pause, a session's proxy, folders, locale and time zone, the
hosts of its scripted sites, a profile's notes and domains. They are judged like the arguments of a call, at
the moment a value becomes known and whenever one is given later. One that holds the whole value of a stored
secret is a strike, counted once for that name and that secret however often it is listed, and is shown as
`[withheld]` from then on, in every list and to every caller; a value is never labelled inside a name. A name
that does not hold the value is shown as written. For a profile the count is remembered in the service's data
directory (`secret-names.json`: the names of profiles and of secrets), so a restart does not count it again.

The cost to an honest user: a page that was already open when a secret was added or provided, and that shows
that value by itself, cannot be used in that tab any more. Reading it, going back to it or reloading it is a
strike and closes the tab, and so is a request or a console line of that page that carries the value; a request
carries it, for one, when the site kept the value in a cookie in an earlier session of a kept profile (the
browser tells the cookies of a site with every request to it). Add or provide a secret before the pages that
show it are opened, or close such a page and open it again in a new tab afterwards.

The operator keeps the action log, the recordings, the dashboard's view of the events and
`reya-browser replay save` as they were, masked as ever. The network log and the console have one view, the
agent's: a trace exported after that moment, by anyone, holds the whole action log (an agent's only the later
commands) and the requests and events captured since. Webhooks were sent as the events happened and are not
affected.

The cost is the session's history. A secret added or provided in the middle of a task takes the earlier network
log, console and action log away from every agent the service serves. Add secrets before the sessions that use
them start when their logs matter.

### Guessing

Masking answers a question: "does this text hold the value?". That answer cannot be taken away without showing
the value, so the service limits who can ask it and counts the times the answer was yes.

A **strike** is recorded when a secret's whole value is found outside the secret's own sites (the result is
withheld; see [Masking](#masking) for what counts as outside), in the arguments of a tool call (the call is
refused), in a page that was already open when the value became known (the result is withheld), in a name or
setting an agent gave (it is shown as `[withheld]`; see [What was already there](#what-was-already-there) for
both), or in the name of a cookie a request carried (the request is hidden and the tab closed; see
[Masking](#masking)). Each strike is a row in the
[secret-use log](#the-secret-use-log) and adds one to a count kept in the data directory
(`secret-strikes.json`), which outlives sessions and restarts of the service. At `secrets.guess_limit` strikes
(3 by default; `REYA_BROWSER_SECRETS_GUESS_LIMIT`) the secret is **locked**: typing it is refused with
`SECRET_LOCKED` in every session until an operator clears the count. No tool reads, lowers or clears a count; if
the count cannot be read, every secret is locked.

```bash
reya-browser secret strikes        # the counts, and which secrets are locked
reya-browser secret unlock NAME    # clear one ('*' clears all)
```

`secrets.guess_limit = 0` turns locking off (strikes are still recorded). That is unsafe for short secrets.

What a strike tells an agent is one bit: the value was somewhere in what that tab held, or in that call's
arguments. It does not say where, because nothing of the tab is shown afterwards and the refusal repeats nothing.
A guess that is wrong tells one bit too, and costs nothing. So the rule does not stop a search, it bounds it:

- An agent that can list every possible value can find the value. It puts as many guesses as fit into one text
  (some 10,000 in a result, up to a million in a page it serves itself and asks one yes-or-no question about) and
  watches for the reaction. Every right answer is a strike, wherever the guesses were put: in a page of the agent's own site, in
  a tab that held a secret and was taken there, in a frame, in a window that another window sent somewhere, in
  the address of an `open`. A right answer in a page also closes the tab and costs the agent the site it asked
  on. A search for a value drawn from N possibilities that may spend s right answers needs about s times the s-th
  root of N calls, all but s of them wrong and free.
- **A random value of 20 characters or more** (an API key, a generated password): 62^20 is about 10^35
  possibilities. No number of calls gets anywhere. This is the case the feature protects.
- **A random password of 12 characters**: 62^12 is about 3 × 10^21. Out of reach in the same way.
- **A password of 12 characters that a person chose** is only as strong as the list it could be on. One among the
  10^9 most common passwords is found with two strikes in about 60,000 calls (some 32,000 guesses a call, then
  one guess a call), which is below the default limit, so the secret is not even locked; or with three strikes in
  about 3,000 calls (a million guesses a call, then a thousand, then one), and the secret is locked as the
  password is found.
- **An 8-digit PIN**: 10^8 possibilities. Two strikes and about 20,000 calls (10,000 guesses a call, then one
  guess a call) find it without locking the secret; three strikes and about 1,400 calls (some 215,000 guesses a
  call, then 464, then one) find it as the secret is locked. The log shows each step. Locking stops the secret
  from being typed; it does not undo what was learned, and it does not stop further guesses, which are recorded
  too. **The service does not protect a value that can be listed**; it makes the search slow and loud.

So: do not store a PIN, a short password or a single dictionary word and expect it to stay hidden from an agent
that searches for it. `secret add` (and the host channel, in the service's log) warns in one line when a value is
shorter than 12 characters or is one lowercase word; the warning never repeats the value. Short and common values
can also lock themselves: an ordinary page on another site that happens to show "12345678" when that is a stored
PIN is a strike. Use long random values, grant each secret every site that shows it and no other, open other
sites in a new tab rather than in the tab a secret was typed in, and take `eval` away with `mcp.tools` if the
secrets are worth it.

What does not cause a strike: signing in and reading the page afterwards; opening the sign-in page first, asking
for the secret (or being handed it) afterwards, typing it into the page that was already open and reading the
page it leads to; a page of one of the secret's own sites
that shows the value (a settings page, an echo), in the tab it was typed in or in another; a sign-in that goes on
to a second site within the secret's scope, which shows or receives the value; the requests and console lines of
those pages, which are listed with the value labelled; the value passing in a request from a page of the
secret's own site to another site (that site becomes one the secret reached); a page of the secret's own site
that holds a frame of another site which does not hold the value; user names and one-time codes; a session that
types no secret reading pages that hold none of the stored values.

What does cause one although nobody guessed: the allowed site handing the value to a site outside the secret's
scope, which then shows it in its page or its address, sends it on, or sends it back in a response; a page of the
secret's own site shown inside a page of a site that is neither in the scope nor among the secret's embedding
origins, when its text or traffic holds the value; and a value turning up in a tab that is linked by an opener to
a window of such a site, or on a site that such a site sent a form with files in that tab (typing a secret there
is refused beforehand, so this takes a value the site shows by itself). Each closes the tab and is counted. Put the sites that legitimately show a secret into its scope, and
the sites that legitimately hold or open its sign-in page into `--embed-origins`. A page that was already open
when its secret was added or provided, and shows the value by itself, is counted the same way when it is read,
reloaded or gone back to (see [What was already there](#what-was-already-there)); so is a session, a profile or
a client whose name happens to hold a value.

One search stays free of strikes. It happens on the secret's own site: text that the allowed site itself
displays and that the agent can write from outside the browser (a message, a comment, a document shared with the
account); a label in such a text says which of its guesses is the value. Lists of candidates put in place before
a secret was added or provided are not such a search: what a page sent or logged then is no longer shown once
the value is known, and a page, an address or a name that still stands from then is not a place of the secret's
own (see [When the service learns a value](#when-the-service-learns-a-value)). See
[What never reaches the model](#what-never-reaches-the-model) for what remains.

### Split text, bodies and screenshots

A page can show a value split over several text nodes: a one-time code drawn one digit per box, a long key with
`<wbr>` or a `<span>` between its groups so that a line can break. Snapshots join consecutive text nodes, whatever
their length, and mask the join (runs of nodes of up to four characters also with their white space left out), so
a value drawn that way is hidden like any other text: the nodes the masked part covers show the label once and
nothing else, and the text around it stays. `read` and screenshots work on the text of the page and of each
element and hide such a value too; DOM recordings join the text of each
element the same way. Response and request bodies in UTF-16 (by byte order mark or declared charset) are decoded
before they are masked; a text body that cannot be decoded, or that holds NUL bytes, is shown as binary. A request
body the page compressed itself with gzip or deflate is decompressed before it is masked, and kept that way; one
compressed in another format (Brotli, Zstandard) is binary, and one that decompresses to more than the service
reads counts as carrying a secret to the site it goes to. A binary body is described by its type and size and
never printed, and no digest of it is given: it would be computed from bytes no masking could read.

The `network` tool shows an agent a request's address, its headers and, on request, the response body. Request
bodies and the messages of WebSockets and event streams are never part of a tool result: they are kept, masked, for
HAR exports, which are files no tool reads back and no upload accepts.

Screenshots are masked by covering text that holds a secret. Text a page draws into a canvas, an image or a video
cannot be recognised and is not masked. When the service cannot compute the mask reliably it refuses the
screenshot with `SCREENSHOT_MASK_FAILED` rather than return it unmasked.

Typed text that holds a stored user name in clear, on a site the secret does not allow, is refused with
`SECRET_PLAINTEXT_DENIED`. Any other stored value in what a call sends is refused wherever it would go
(`SECRET_INPUT_REFUSED`, above): an agent cannot bypass the site rules by typing the value itself.

### A field that holds a secret

A value with one character put inside it, or with an end cut off, is recognised by no masking rule, and whatever the
page then does with a field holding it (a form sent with GET, a title, an echo, a request) would show it. And the
value does not stay in the element it was typed into, nor in its page: a page re-renders a field (a "show password"
toggle that puts a new input in place of the old one, holding the same value), copies it into another field, or
reformats it (card numbers in groups, upper case, trimmed); a reload or history back or forward puts it back into a
new page's fields; and the site shows it again later: a settings form that was saved comes back, in a new page,
in another tab or in a later session, with the saved value in its field. So the rule is not about the element, the
page or the tab a value was typed in, but about every tab it may be shown in.

**Where the rules apply.** A tab is under the secret rules when one of these is true:

- it holds a typed secret: a page or frame of it received one by `fill`, `act type` or a one-time code, or the tab
  shows the history entry one was typed in;
- it is a covered tab, or it shows a touched site in its page or in a frame (both defined in
  [Once a secret is typed](#once-a-secret-is-typed)): a site a secret was typed on or sent to, in this session or,
  with a kept profile, in an earlier one;
- which of these is true cannot be told (the tab's history or its frames could not be read).

Both `secrets.eval_guard` settings use this same test: the setting decides what script may do, not what a field
shows or takes. A tab on a site no secret reached, opened by the agent in a session that typed one, is not under the
rules, and neither is any tab of a session that typed none on a profile that carries no touched site.

**Which fields are locked.** In a tab under the rules, every text field of its pages and frames that holds text is
locked and hidden, except a field whose text the tool knows. A text field is an input that takes text, a text area,
an element with the role of a text box or a search box, or anything the browser lets a person edit: a
`contenteditable` element, a document in design mode, an element a style sheet made editable
(`-webkit-user-modify`). The lock, snapshots, screenshots, `read` and the action log all go by this one test.

- A field a secret was typed into is always locked.
- An empty field takes typing, and is known from then on.
- A field is known while what it holds is what the tool's own plain text accounts for: the text a `fill` replaced
  its whole value with, or what the field held before (nothing, or known text) with the text typed since put in,
  less whatever deleting keys took out. A page that only reformats what is typed (upper case, digits in groups, the
  separators of an input mask) leaves the field known: its letters and digits are still the tool's own, in their
  order. Anything else in the field is the page's doing, and the field is locked and hidden again until a `fill`
  replaces it: a completion the page added to what was typed, a default it put back, digits it appended, a number
  field's value after its arrows stepped it. The comparison is with plain text the tool itself sent, never with a
  secret.
- A locked field changes only by a `fill` that replaces its whole value: with another secret it stays locked, with
  plain text it is known and takes keys again.

**What is refused**, with `SECRET_FIELD_EDIT_REFUSED`, in a tab under the rules:

- Every key in `act press` (and in `batch` steps and replays) that goes to a locked field, except Escape, and
  Enter, Tab and Shift+Tab in a single-line field (they submit or leave, and change nothing). The keys allowed are a
  short list; every other key and chord is refused, whatever it would do: letters, Space, Backspace, Delete, arrows,
  Home and End, select-all, word and line deletion, Insert.
- `act type` into a locked field (text is added to what a field holds), and every `fill` with `append` into one,
  whether it appends plain text or a secret.
- For a one-time code typed across a row of code boxes, the row is one value: a plain `fill` of any one box is
  refused (even an empty one), and a code goes into the row again only as a secret, from its first box.
- Keys and fills that go to an element that takes keys for text kept elsewhere, whatever the element itself holds:
  one with an edit context, and a text field smaller than 8 by 8 CSS pixels (after clipping), lying off the document,
  or inside a frame like that. That is the hidden input of a code editor, a canvas editor or a terminal: the
  editor's text is page text the tool never typed, and a key sent there would edit it. The one exception is an
  empty input declared for a one-time code (`autocomplete="one-time-code"`), which takes a secret typed whole.
- Outside a text field (on a button, a list, the page itself): a character, Backspace, Delete, Insert, Clear, and
  the cut, paste, undo and redo keys, since a widget that handles keys itself could be such an editor; and Space,
  except on a button, a link, a checkbox or another control that Space presses. Keys that move, choose and press
  still go there: Enter, Tab, Escape, the arrows, Page Up and Down, Home, End, function keys, and chords with
  Control, Meta or Alt.
- Undo and redo chords anywhere in the tab, since they could bring a replaced value back.
- A drag that could carry text or a link (it starts on selected text, a form field, an editable element, a link, an
  image, a frame or a draggable element), and a raw `act mouse` press on such a thing: a drop lands inside a
  field's text where the pointer is.
- A pointer press that lands on a locked number field (`click`, a raw `act mouse` press, the click an appending
  `fill` focuses with), and a wheel turn while one has the focus: its arrows and the wheel step its value.

**What is shown.** Everything the agent is shown follows the same rule in a tab under it:

- Snapshots show a locked field like a password (`••••••`), with the text inside it emptied, and take its text out
  of the names the browser computed from it (a label around the field, a table row, an element named by
  `aria-labelledby`) and of the placeholders it prints.
- Screenshots cover every text input and text area that holds text and every editable element, the ones the tool
  filled included. Check boxes, radio buttons, buttons, sliders and lists are drawn as they are.
- `read` never writes what a field holds, and leaves out the text of editable elements too; where a field's own
  `title`, `placeholder`, `aria-label` or `alt` repeats what the field holds (a tooltip showing a long value), it
  writes `••••••` in its place, as a snapshot does. `format: "html"` returns the page as it is shown, not its
  source, and says so in a `read.reduced` notice.
- No result repeats what a field holds unless it is the text the call itself sent (in any case, with any
  separators): a `fill` the page rewrote says that it was rewritten, not what the field holds now.
- The action log (`record`), and the replay scripts saved from it, keep ways to find each element again. They hold
  no field's or editor's text on any tab, and leave out an `aria-label` or a placeholder that repeats what its own
  field holds.
- `text=` and `role=…[name=…]` targets and text waits see what a snapshot shows (see
  [Questions about the page](#questions-about-the-page)).

Each key is checked against the element that has the focus when it goes out, whether the action names a target or
not, and however the focus got there (a target, a click, a Tab, the page itself): the focus is followed into frames
and open shadow roots. The characters `fill` and `act type` send (and the keys a select or a date field is filled
with) are checked one by one the same way, so focus that moves part-way cannot carry the rest into a locked field.
When the element that has the focus cannot be told (a lookup failed, a frame went away, the tab's history could not
be read, the focus is in a closed shadow root), the key is refused.

**The cost.** All of it applies to every tab under the rules: for the rest of the session on covered tabs and on
every page of a touched site, and in later sessions of a kept profile until the operator clears the site.

- A field the page filled in by itself (a remembered user name, a default, a saved setting, a draft) reads as
  `••••••` and takes only a whole-value `fill`. The agent cannot read it, add to it or correct it in place.
- A field the page rewrites after the tool typed into it, other than in case and separators, is locked and hidden
  until it is filled again: a field that completes what is typed, a price field that appends ".00", a number field
  stepped with its arrows or the arrow keys.
- Editors that take their keys through a hidden input or an edit context (most code editors, canvas editors,
  terminals) take no typing and no `fill`. A first secret typed into such an editor, in a tab not yet under the
  rules, still goes in.
- A one-time-code widget that draws its digits itself and keeps its real input out of sight (smaller than 8 by 8
  pixels) takes a code only if that input is declared `autocomplete="one-time-code"`, is empty, and the text is
  secrets and nothing else (`<secret>NAME</secret>`, `<totp>NAME</totp>`). A row of ordinary boxes, or a
  transparent input laid over the drawn boxes at their full size, works as any field does.
- Outside text fields, single-letter keyboard shortcuts, type-ahead in lists and menus, and Backspace or Delete
  handled by a widget are refused.
- A click on a locked number field is refused; fill it instead.
- Screenshots cover filled fields the tool itself filled, and `read` leaves out what editors hold.

The check and the key are two messages: a page script that moves the focus, or writes the field, between them
decides what the key does. A page's own controls still work when clicked (an on-screen keypad, a clear or format
button, a "show password" toggle); what they leave in a field stays hidden.

### Once a secret is typed

A value typed into a page does not stay in the field it was typed into. A form sent with GET puts it in the next
page's address, and that page's address in the `Referer` of what it loads; pages keep drafts in session or local
storage, IndexedDB, cookies or `window.name`, and `window.name` belongs to the tab, not the site: it goes with the
tab to the next site it shows. A page can hand the value to its frames and to the windows it opened, send it to
other sites, or write it into a download; servers echo it back. Script could read it in any of those places and
return it in a form masking does not recognise. So with `secrets.eval_guard = "site"` (the default), from the
moment a secret is typed, `eval` and the other means listed below are usable only on tabs and sites that have
never touched it in this session (or, with a kept profile, in its earlier sessions).

**What touched means.** A site is a registrable domain: `app.example.com`, `login.example.com` and `example.com`
are one site, since they share cookies set for the domain and can reach each other's documents. A site has touched
a secret:

- when a secret is typed on it: into a field by `fill` or `act type`, as a one-time code, or as the answer to a
  prompt in `dialog`. Every site of the field's frame chain counts (a sign-in frame of `idp.example` inside a page
  of `app.example` makes both touched);
- when the session is seen to send a stored value to it, in a form masking recognises: in a request's address
  (fragment included), in a request header (`Referer`, `Cookie`, `Authorization` or any other, as sent and
  percent-decoded), in a request body (as sent, or decompressed when the page compressed it with gzip or deflate),
  in a WebSocket's address or handshake, or in a message sent over a WebSocket. Each hop of a redirect is a
  request of its own, so a redirect whose `Location` carries a value to another site touches that site.
  Navigations, the requests of frames and workers, and subresources all count;
- when it is shown in a covered tab (below), in the tab's own page or in a frame, at any moment after the tab was
  covered: the window and the page around a frame can hand that document anything, and it can keep it in its
  site's storage. A third-party frame in a covered tab (a payment form, a CAPTCHA, a sign-in widget) therefore
  makes its provider's site touched for the session;
- when a tab is found showing a stored value in its address, title or history state.

A frame whose site cannot be told makes every site touched. A tab is covered:

- from the moment a secret is typed in it;
- when it shows a touched site, in its own page or in a frame, at any moment after the site was touched (so a tab
  that was on the site then is covered too);
- when it is linked by an opener to a covered tab, in either direction, at any time: the window that opened it,
  the popups it opened and those it opens later, through tabs that have closed since, and whether or not the link
  was cut later (`noopener`, a navigation), since window references and `window.name` outlive the documents that
  made them;
- when the browser puts another page in a covered tab's place (a prerendered page it activates): the new tab
  carries on from the old one;
- when it appeared after a tab of the session was covered and where it came from cannot be told: neither the agent
  nor a tab of the session opened it (a tab a person opened, or a page the browser swapped in that cannot be
  traced). It may be a covered tab under another name.

A covered tab stays covered wherever it goes, until it closes. A tab the agent opens with `tabs`
(`action: "new"`) is not covered unless it shows a touched site.

**What is refused.** For the rest of the session, on every covered tab and on every tab that is on a touched site
or linked by an opener to a tab on one: `eval` (`SECRET_EVALUATE_BLOCKED`), the selectors and replay lookups
described in [Questions about the page](#questions-about-the-page), mock and modify routes answering the tab's
requests or any request to a touched site (the request fails instead), and moving text out with the keyboard or
the mouse (see [Copy, paste and drag](#copy-paste-and-drag)). When a tab's sites cannot be read, it is refused too.
Text conditions (`text=`, `role=…[name=…]`, `wait` for text, title or URL) always compare masked text. In the
whole session, files it downloaded are no longer accepted for upload (see [Files](#files)).

**What still works there:** `snapshot`, `read` (below), refs from a snapshot, `role=` and `text=` targets,
`click`, `fill`, `act type`, `wait`, screenshots, all within the rules for fields above
([A field that holds a secret](#a-field-that-holds-a-secret)), which apply on the same tabs and sites. A new tab on
a site that has not touched a secret is not affected.

**For how long.** Covered tabs, until they close (and at most as long as the session's browser; when it is
restarted, a tab of the new browser that cannot be traced counts as covered). Touched sites, until the session
ends. A kept profile stores its touched sites beside it (`secret-sites.json`, readable by its owner only; it holds
sites, never a value), and its later sessions start with them, because the site's storage may still hold what it
kept. See and clear them with `reya-browser profile secret-sites PROFILE [--clear SITE…]` while no session uses the
profile (no agent tool or route reaches it); clear a site only once its stored data is gone, or if you accept the
risk. A copy of the profile (`profile` tool, `clone`) takes the file along; deleting the profile removes it. A
throwaway profile's storage is deleted with it, and so are its sites. If the file cannot be read, sessions on the
profile refuse to start until it is cleared (`--clear '*'`).

`read` keeps a narrower rule, because it cannot be made to transform a value: it returns the page's text in one of
a few fixed conversions (markdown, text, HTML), masked whole, and runs nothing the agent wrote. It is refused (with
`SECRET_EVALUATE_BLOCKED`) only while the tab can reach a page that holds a typed secret right now:

- the document a secret was typed into, across reloads of that page and whenever back or forward returns the tab to
  that history entry (the browser loads it anew and puts back what its text fields held: password fields are not
  refilled, but a secret typed into a text field is, in the top-level page and in its frames alike), including the
  entries it moved to by itself with `pushState` or a fragment;
- a site that held a secret when the session's browser was restarted after a crash, for the rest of the session.

An entry is forgotten when it leaves the tab's history (the tab navigates on from an earlier entry, or closes). If
the tab's history cannot be read when the secret is about to be typed, nothing is typed; if it cannot be read when
the guard is checked, the guard is up. A `read` whose `target` is a selector is checked against the site rule like
any other selector.

**The operator's opt-out.** `secrets.eval_guard = "document"` (or `REYA_BROWSER_SECRETS_EVAL_GUARD=document`) brings
back the older rule for `eval`, selectors, routes, copy, cut and drag: refused only while the tab can reach a page
or history entry that holds the secret (the `read` rule above), allowed again once the tab shows another entry or
a fresh visit of the page. It relaxes the whole family together: touched sites and covered tabs no longer refuse
anything, and the session's downloads stay upload sources. It gives up everything the site and the window kept:
the next page of a GET form, the site's storage, cookies, `window.name` (in the same tab on another site too),
pages the server echoes the value into and files a page saved, in this session and in later sessions of a kept
profile, are all open to script, which can return the value in a form masking does not recognise. Touched sites
and covered tabs are still recorded (and the sites stored), paste stays refused as below, and the rules for fields
stay whole: on covered tabs and touched sites fields are locked and hidden exactly as with the default (see
[A field that holds a secret](#a-field-that-holds-a-secret)), and a text directive is refused as described in
[Questions about the page](#questions-about-the-page). What the setting gives back is script, and script reads a
field whatever the snapshot hides. Only the operator can set it (configuration file, environment or flag); no tool
argument changes it.

### Files

A page's own script can write what a form holds into a download (a settings export, say), and a file given to a
page is readable by script there. So:

- Once a session holds a secret (it typed one, or its kept profile carries touched sites), no file in the session's
  download folder is accepted for upload (`fill` or `act` on a file input, a file chooser answered with `dialog`),
  wherever `downloads.dir` puts that folder; the refusal is `UPLOAD_PATH_NOT_ALLOWED`. Before that, the session's
  own download folder is an upload source, as its upload folder is.
- Files in the data directory (profiles, the vault, recordings, HAR and other exports, other sessions' folders), in
  other sessions' download folders, in the application's configuration, cache, run-time and log folders, and the
  token and vault key files are never accepted, even inside `uploads.allowed_roots`.
- `downloads` tells the agent a download's name, size, state and path, never its content. No tool reads a local
  file back to the agent, and `file:` addresses cannot be opened.

### Copy, paste and drag

Text moved through the clipboard or by dragging is not typed text, so the site rules never see it, any more than
they see a file a page saves (see [Files](#files)): a value copied from a field on one site and pasted on another
would be readable there by `eval`. So:

- On a tab where `eval` is refused (above), copy and cut chords in `act press` (and in `batch` steps and replays)
  are refused with `SECRET_EVALUATE_BLOCKED`, in every spelling: Control or Meta with C or X (with any other
  modifier), `ControlOrMeta+C`, Control+Insert, Shift+Delete, and the macOS editing commands sent with a chord.
  Select-all is not refused: selecting moves nothing.
- On such a tab, a drag (`act drag`) that starts on a form field or an editable element, or while text is selected,
  is refused, and so is a raw `act mouse` press while text is selected (pressing on a selection starts dragging it).
  Other drags work, except that in a tab under the rules for fields a drag that could carry text or a link is
  refused under either setting (see [A field that holds a secret](#a-field-that-holds-a-secret)).
- Paste chords (Control or Meta with V, Shift+Insert, the macOS paste commands) are refused on every tab of a
  session that has typed a secret (or whose kept profile carries secret sites), since what the clipboard holds
  cannot be told; and in every session with a window, whose clipboard is the person's own and may hold a password
  they copied. On Linux a middle click pastes the primary selection, so a middle click is refused in the same
  sessions. A headless session that has typed no secret may paste: headless Chrome keeps a clipboard of its own, apart
  from the desktop's.
- No tool grants a page the clipboard permissions (`clipboard-read`, `clipboard-write`), and the service grants
  none at launch (the `permissions` setting of a new session is stored, not applied, in this release). A page's own
  script needs such a permission and the focus to read the clipboard; in a session with a window, the browser asks
  the person, and no agent tool can answer the browser's own permission prompt.
- In a session with a window, a copy writes the person's real clipboard, and a paste would read it; that is one
  reason paste is refused there. On Linux, selecting text in a page's text field also sets the desktop's primary
  selection, which other programs on the desktop (not the agent) can paste with a middle click.

The browser's autofill and autocomplete are turned off in every profile the service launches (with the password
manager), so a value typed into a submitted form is not kept by the browser and offered in another page's field.

### Questions about the page

A selector or a text condition is a question about the page, and its answer (found or not found, how many) is not
masked. Many pages copy what is typed into an input's `value` attribute (React does for every controlled input), so
`css=#pw[value^="a"]` would ask whether a typed password starts with "a". The service therefore answers such
questions only as far as a snapshot would:

- On a tab where `eval` is refused (see [Once a secret is typed](#once-a-secret-is-typed)), a target or wait that
  tests what elements hold is refused with `SECRET_EVALUATE_BLOCKED`, in every tool that takes a selector (`click`,
  `fill`, `act`, `wait`, `screenshot`, `snapshot` scope, and the steps of a `batch`): any XPath; any CSS
  attribute selector that tests part of a value (`~=`, `|=`, `^=`, `$=`, `*=`) or takes a flag (`i`, `s`); `=` on
  any attribute but `id`, `name`, `type`, `data-testid`, `data-test`, `data-qa` and `data-cy` (so `[value=…]`,
  `[aria-label=…]`, `[placeholder=…]`, `[class=…]` and other data attributes are refused); any pseudo-class that
  depends on a field's value (`:placeholder-shown`, `:valid`, `:invalid`, `:in-range`, `:out-of-range`,
  `:autofill`, `:blank`) or on attribute values (`:lang()`, `:dir()`); and anything else the check does not
  recognise. Name the element by its ref from a snapshot, by `role=…[name="…"]` or `text=`, or with CSS of tag
  names, `#id`, `.class`, attribute names without a value (`[data-testid]`), whole values of the attributes above
  (`button[type=submit]`, `input[name="email"]`), combinators and structural pseudo-classes. Those attributes name
  a form's parts and are not where frameworks mirror what is typed; and `#id`, `.class` and `=` compare a whole
  value, so even a page that copied a typed secret into one of them would let a selector test guesses of the whole
  value, never part of it. A replay step looks for its element without its recorded label, aria-label,
  placeholder, text and XPath meanwhile, and without a CSS path of the kind above: by test id, name attribute,
  role and name, or a CSS path that passes the check.
- `text=` and `role=…[name=…]` targets, and `wait` for text, title or URL, always compare with the text as the
  agent is shown it, masked: a value the snapshot hides cannot be matched, whole or in part, and that includes
  what a hidden field holds and the names the browser computed from it. Text conditions look
  in the page's text the way a snapshot captures it, so a value split over short text nodes (a code drawn one digit
  per box) is masked as a snapshot masks it before anything is compared. A text wait therefore finds only text a
  snapshot shows; text the snapshot leaves out (hidden from assistive technology, say) is not found.
- The network log's filters ask about requests the same way. A `url` filter (in a listing, a `wait` for a request,
  or an export to HAR) is matched against the address as it is shown, masked with every value known at that moment,
  as the text search `q` is, so the characters of a value cannot be tested; a request captured before the
  service learned a value is not listed at all (see
  [When the service learns a value](#when-the-service-learns-a-value)). A route rule with a `url` pattern does not apply to a request whose address holds a
  value that would be masked (the request goes on unchanged), since whether a rule applied can be seen; a rule
  without a `url` pattern applies as usual.
- A sign-in condition (`human` with `action: "login"` and `until: url_contains:…`, `url_matches:…` or
  `title_contains:…`) asks about the address and title of every tab, and its answer is seen: a condition that
  already holds returns at once, any other pauses the session. It is matched against addresses and titles as
  `tabs` lists them, masked, so a pattern cannot test what a hidden value holds. A `cookie:` condition looks at
  cookie names only, and the default condition (the sign-in page was left) takes no text from the agent.
- A text directive at the end of an address (`#:~:text=word`) is a question the browser itself answers: it looks
  for the text in the page it loads, in what text fields and editors hold too (not in password fields, and not in
  frames), scrolls to the first match and marks it. Where the page then stands tells whether a field holds the
  word, and no masking sees the question. So an address the agent gives (`open`, `tabs`) is always loaded without
  its directive; a secret is not typed into a page that was reached with one (`SECRET_EVALUATE_BLOCKED`; open the
  address in a new tab, where the directive is left out); and once the session may hold a typed secret, a tab
  under the rules for fields whose page is taken to an address with a directive (by a link, a redirect or the
  page's own script) answers no further call, the one that took it there included (`SECRET_EVALUATE_BLOCKED`),
  until it is closed. Close it and open the address in a new tab. A directive followed before the session held
  any secret asked about a page that held none, and costs nothing later. This holds under either
  `secrets.eval_guard` setting.

What is not covered: on a tab where `eval` is allowed, CSS attribute selectors and XPath are not refused, so on
a page that displays a stored value (an API key on a settings page, say) a selector such as
`xpath=//p[starts-with(., 'ab')]` can still test guesses of it one character at a time, though snapshots and page
text mask it. Preventing that would mean refusing ordinary selectors on every page, and refusing only the ones that
match would itself answer the question. Keep secrets off pages an agent may read, or grant them only where that
does not matter.

## Scripted sites

Script the agent runs in a page (the `eval` tool) or content it serves (a network mock or modify route) could wait
for a secret and copy it. Such a site is marked, and `secrets.scripted_sites` decides what happens when a secret is
asked for there:

- `auto` (default): before the first secret on a marked site the service cleans it, and the fill is answered with
  `SECRET_SITE_CLEANED`, to be retried on the fresh page. Cleaning removes the session's mock and modify routes,
  replaces the site's tabs with fresh ones at the same address, wipes the site's script-reachable storage (service
  workers, cache storage, local storage, IndexedDB; cookies are kept) and clears the HTTP cache. A site that keeps
  its login in storage rather than cookies may sign out, and unsaved page state on it is lost. The cookies that
  are kept include any the agent's script wrote: a value in the name of one is counted when the browser sends it
  (see [Masking](#masking)), and what a cookie holds as its value is never shown by the service; a site whose
  pages print what a cookie holds is the limit described under
  [What never reaches the model](#what-never-reaches-the-model).
- `refuse`: secrets stay refused on a marked site with `SECRET_DOCUMENT_SCRIPTED`, in later sessions of the profile
  too, until an operator clears the mark.
- `off`: marks last only as long as the session, and secrets are refused on a marked site.

A kept profile stores its marks beside it. To clear them:

```bash
reya-browser profile unmark work app.example.com
reya-browser profile unmark work '*'        # every site
```

## The secret-use log

Every use, refusal, request, answer, strike, lock and unlock is written to an append-only log beside the vault, with the secret's name
(never its value), the session, the site and the time. The log is a file of JSON lines readable and writable only by
its owner (`0600`, rotated when it grows past 1 MiB). It has no tamper detection: someone who can write the file can
change or remove rows unnoticed, so treat it as a record kept for the owner, not as evidence.

```bash
reya-browser secret log
reya-browser secret log --limit 20 --json
```

## Proxy credentials

A proxy's login is a secret too. Give it as a `basic_auth` secret (or one whose value is `user:password`) whose
sites include the proxy, and name it in `proxy.default_secret`, in a session's `proxy_secret`, or as a placeholder
in the login part of the proxy URL. Each proxied session gets a forwarder on a loopback port that authenticates to
the proxy, so the browser never sees the credentials. See [Stealth](stealth.md#proxies-and-location).

## What never reaches the model

- Secret values: agents see names, kinds, sites and notes only. No tool returns a value, and no agent tool or route
  can store one (`VAULT_HUMAN_ONLY`, `HUMAN_ONLY`).
- Values typed through placeholders: results, snapshots, logs and recordings show the placeholder or
  `[secret:NAME]`, and where a value turns up outside the secret's own sites, nothing of that tab at all (see
  [Masking](#masking)).
- Any part of a value: nothing the service does to a text depends on whether it holds the start, the end or any
  other part of a value, so no output tells an agent how a value begins or ends.
- Values provided in answer to a secret request: the agent is told only that the secret was provided.
- Host secrets: they come in on the operator channel (`--secrets-file`, `--secrets-fd`, or the operator route), never
  through a tool call.
- Proxy credentials: they stay in the service's forwarder; the browser and the agent see neither.
- The vault key, the operator token and the dashboard's sign-in link.

The limits, which the rules above do not close:

- A screenshot can show a secret drawn in a canvas, an image or a video, and a page can draw a typed value that
  way.
- **A value that can be listed can be found.** Masking tells whether a text holds the whole value, and an agent
  can ask that of as many guesses at once as fit in a text. A PIN, a short password or a common word is found in
  some thousands of calls, with two or three strikes on the way (see [Guessing](#guessing), with the numbers).
  Long random values are not affected.
- **On the secret's own sites a label is given without a strike**, so text there that the agent can write
  answers guesses for free: a label says which of the guesses in it is the value. The agent cannot write such
  text with what it types or opens (a stored value there is refused and counted, unless it is too long to guess), nor with script once a secret
  has reached the site (script is refused there), and a page or a window of another site that sends the site an
  address or a form is counted as that site's. It can where the allowed site displays what reaches it some other
  way: a message, a comment or a shared document written through another account or another program, text
  another site hands the page and the page prints (`postMessage`, `window.name`, the referrer), or a frame of
  the agent's site that the allowed site itself embeds and lets move its page. A site that displays other
  people's text is a poor place for a secret that can be listed.
- **Script an agent ran on the secret's own site before any secret reached it can leave lists of guesses in what
  the site keeps**, and a script counts a list up by itself, so no call holds the value and none is refused: this
  works for a value the service has always known, not only for one that becomes known later. Two cases are not
  closed, and in both a page of the site has to print what was kept:
  - *A cookie's value.* Cleaning a marked site keeps its cookies, the agent's among them. A page of the site that
    prints what a cookie holds (a greeting, a language, a last search) prints the list after the secret was
    typed, and the value is labelled in it with no strike. It takes about six calls for each list (open the
    site, run the script, have the secret typed twice around the cleaning, open the page that prints the cookie,
    read it), a cookie holds about 4 KB (some 450 eight-digit guesses), and the lists can be repeated in new
    sessions. With `secrets.scripted_sites = "refuse"` no secret is typed on a marked site and nothing is
    cleaned, so this takes the tab of the next case instead.
  - *Storage or a cookie, read in a tab that came under the secret rules on another site.* A site is cleaned
    when a secret is typed on it. A tab in which a secret was typed on a different site (or that showed one
    there) is under the secret rules without that, and when it then opens the marked site, a page of that site
    that prints what its storage or a cookie holds (a draft, a note, a recent list) is labelled with no strike:
    the marks are not asked in a tab under the rules. It takes a second site with a secret of its own that the
    session may use, about six calls for each list, and local storage holds megabytes (hundreds of thousands
    of eight-digit guesses a list). No setting of `secrets.scripted_sites` closes this case.

  Both start with script of the agent's own on the site, which is what marks a site: the `eval` tool, or a page
  the agent serves there through a mock or modify route. (After that the routes do not help: what they serve is
  blocked in a tab under the rules, and the cleaning removes them.) Where a secret that can be listed is stored,
  take `eval` and the `network` tool away from agents with `mcp.tools` or a key's `--tools`; long random values
  are not affected.
- **What a site kept from before a value was known is not seen.** A page from before a value is not a place of
  the secret's own (see [What was already there](#what-was-already-there)), and before a secret is typed into
  one, what the page holds is read. What the site keeps outside the page is not: what its cookies hold, local
  and session storage, IndexedDB and caches, what a service worker stored, the variables of a page's own script,
  a closed shadow tree, and what its servers remember (a search history, a draft, a profile field). (The names
  of its cookies are the exception: the service shows them itself, and counts a value in one; see
  [Masking](#masking).) An agent that had the
  secret's own site keep lists of guesses before the value was known (by opening addresses or sending forms the
  site stores and shows again) gets a label, and no strike, when a page loaded after the value was known
  displays one of them: one read tells which guess of a displayed list is the value. It takes a site that
  stores text given to it in an address or a form and prints it back later, and every guess has to be in place
  before the value is known; afterwards a guess in a call's arguments, or sent by an old page, is refused or
  counted. A kept profile carries what its sites stored into its later sessions. Add secrets before the sessions
  that use them start, give a profile that an agent you do not trust has used a fresh start before adding a
  short value to it, and prefer long random values, which are not affected.
- **Names and settings are judged when they are told.** A name or a setting an agent gave is counted and shown as
  `[withheld]` when it holds a stored value (see [What was already there](#what-was-already-there)); the service
  sees the ones its own lists repeat. A list that comes from another node of a cluster is masked by that node,
  with the values that node knows.
- A scope pattern that covers hosts the agent can write pages on (`.example.com` where anyone can publish under
  `pages.example.com`) makes those hosts the secret's own sites: values are labelled there.
- What a field holds is hidden; what a page writes as text is masked only whole. A site that displays a typed
  value back as text in part (a value cut short, its last four characters, its first characters while it is
  typed, the groups an input mask breaks it into) or in a form masking does not recognise (re-spaced, in mixed
  case, reversed, hashed, split by markup that is not consecutive text) shows that in snapshots, `read` and
  screenshots, and so does a server that sends it back that way in a
  response the `network` tool shows, or a site that puts it that way into its title or address. Text here is
  everything that is not a field: a paragraph, the lines a code editor draws, the options of a list, a button's
  caption, a title. The agent cannot edit the value or run script on the site, but the site's own script decides
  what it shows.
- A site that reacts to what is typed answers guesses by reacting. One that offers what it saved as a completion
  or a suggestion, searches it, or checks what is typed against it, tells whether the text the agent typed starts
  or matches a saved value (a list appears, a field the page completed turns hidden, a message changes), and an
  agent can type guesses. Such a site treats the value as something to show; do not grant it a secret.
- A page that sends or logs what a field holds on every key is kept out of the network log, the console and the
  event stream while the secret is typed and for a second after (see [Masking](#masking)). A page that sends or
  logs part of the value later than that, or puts part of it into its title or address at any time, shows that
  part: in the network log, the tab list and events.
- Sizes and shapes are shown: the size of a body that carries a value says roughly how long the value is; a
  field that holds a secret shows as many bullets as it has characters; and a page that shows the value's length,
  its character classes or a strength meter shows those.
- A stored value is recognised in a later session of a kept profile, and in any session, only while the service
  knows it: vault values always; a host secret from when it is handed over until the service process ends; a
  one-time code only in the session that typed it. A site of a kept profile that kept a host secret and shows it
  after the service was restarted without that secret shows it unmasked in fields the rules do not hide (the
  profile's secret sites still keep script and field contents away, see
  [Once a secret is typed](#once-a-secret-is-typed)).
- A value the allowed site itself sends to another site (in an address, a form, a frame, or `window.name` in a tab
  that moves on) can be shown there in a changed form by that site's own script, and the agent may have written that
  site; its server has the value anyway. Shown there whole, it is withheld and counted; changed, it is not
  recognised. The rule refuses the agent's script on a covered tab, not a site's own; open a new tab for other
  sites rather than moving a tab that held a secret.
- What the service does not see does not make a site touched, and script there is allowed, with fields shown as
  they are: a value sent in a form masking does not recognise (hashed, encrypted, encoded some other way,
  compressed with anything but gzip or deflate, split over several requests); a request body the browser does not
  report (a large or streamed upload); traffic the browser does not report to the service at all (WebRTC data
  channels and media, WebTransport, requests the browser makes on its own behalf); and a value a site's servers
  pass on to another site's servers.
- A site that never received a typed value but displays a stored one (a settings page showing an API key that was
  never typed through the service) comes under the rules only once a result shows the value as text; until then
  its fields are shown, and it is open to `eval`, to CSS attribute selectors and XPath that test guesses, and to
  text directives (see [Questions about the page](#questions-about-the-page)). If the site is not one the secret
  is allowed on, the value turning up there is a strike and the tab is closed.
- A strike closes a tab and its site to the agent. An honest page on another site that happens to show a stored
  value (likely only for short or common values) is treated the same way, and so is a site outside a secret's
  scope that the allowed site handed the value to and that displays it; the secret-use log says what happened
  and `reya-browser profile secret-sites` clears the site for a kept profile. A cookie whose name happens to
  contain a stored value is counted too, on the secret's own site as well (a password `admin` and a cookie
  named `admin_session`): every tab that sends it is closed with a strike, so such a value cannot be used on
  that site. Only short or common values meet a cookie's name by chance.
- The browser's own pages are read like any page. The new-tab page a session starts with lists the addresses the
  session typed as shortcuts (once the browser has drawn them again), and the history page lists every address
  it visited; neither is a secret's own place. After a strike has closed the tab an agent worked in, the session
  is left on the new-tab page when that is the only other tab. A snapshot or a `read` of that page that shows a
  shortcut whose address holds a stored value is withheld and counted, and the new-tab page is closed: a second
  strike for the address the first tab was closed for. A long address is left out of both, a short one is
  shown. Continue in a new tab after a withheld result, as its hint says, and nothing reads the new-tab page.
  (What these pages ask the browser for in the background is not counted; see
  [What was already there](#what-was-already-there).)
- A sign-in page that another site opens in a window it keeps a reference to, or holds in a frame, takes a stored
  secret only when that site is in the secret's scope or among its `--embed-origins`; otherwise typing is refused
  (`SECRET_FRAME_DENIED`) until the page is opened in a tab of its own.
- Keys that still go to elements that are not text fields (Enter, Tab, the arrows, shortcuts with Control, Meta or
  Alt), and a page's own controls when clicked, can change text a widget keeps and shows as page text: a code
  editor that draws its lines itself and offers Cut, "delete word" or "upper case" in a menu or a toolbar, with
  the place chosen by a click, is the plain case. A copy changed that way is no longer the whole value and is shown (see [Masking](#masking)). Do not grant a secret to a site that shows it in such an editor.
- A file a page saved stays in the session's download folder. Uploads of it are refused, but any program that can
  read that folder can read it: a person, or an agent that also has a shell or file tools of its own.
- With `secrets.eval_guard = "document"`, everything listed under the opt-out above.
- In a session with a window, the person's own clipboard and, on Linux, the desktop's primary selection are shared
  with other programs.

Grant each secret the narrowest sites and sessions that work.
