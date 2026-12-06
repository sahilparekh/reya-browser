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
| `--embed-origins` | comma-separated origins allowed to embed the login frame |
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
`SECRET_FRAME_DENIED`, and nothing is typed. Patterns:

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

Replaced or forgotten values stay in the mask table until the process ends, because a page or log may still show
them; they can no longer be typed.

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
you answer.

## Masking

Every value the service knows (vault values, host secrets, and values replaced in the last 24 hours) is replaced by
`[secret:NAME]` in everything that goes back to an agent: tool results, snapshots, page text, network logs and
HAR exports, console messages, events, errors, the action log, traces, DOM recordings, webhooks and logs. Common
encodings of a value (percent-encodings, base64, JSON escapes and similar forms) are matched too, for values of at
least 8 characters. Values shorter than 4 characters are never masked, and values of 4 or 5 characters only as
standalone tokens, because shorter strings would hide ordinary text; do not store values that short.

Only whole values are recognised. A part of a stored value that a page shows (a value cut short, "ends in 4821")
is not masked, with one exception: for a secret typed in a session that is still open, the word that starts with
the value's first four characters, or ends with its last four, is hidden too (`[secret:NAME…]`, `[secret:…NAME]`),
together with the rest of that word. The labels never follow a value further than that: the masking of text the
agent can influence does not change with each further character of a guess, so masked output itself cannot be used
to test guesses of a secret one character at a time. Text is masked whole before anything shortens it, so a cut
never leaves the start of a value showing.

A page can show a value split over several text nodes, as the usual one-time-code widget does (one digit per box).
Snapshots join runs of short text nodes (up to four characters each, with and without their white space) and mask
the join, so a typed code drawn that way is hidden like any other text: the nodes the masked part covers show the
label once and nothing else, and the short nodes around it keep their text. DOM recordings join the text of each
element the same way. Response and request bodies in UTF-16 (by byte order mark or declared charset) are decoded
before they are masked; a text body that cannot be decoded, or that holds NUL bytes, is shown as binary (described,
not printed).

Screenshots are masked by covering text that holds a secret. Text a page draws into a canvas, an image or a video
cannot be recognised and is not masked. When the service cannot compute the mask reliably it refuses the
screenshot with `SCREENSHOT_MASK_FAILED` rather than return it unmasked.

Typed text that holds a stored value in clear, on a site the secret does not allow, is refused with
`SECRET_PLAINTEXT_DENIED`: an agent cannot bypass the site rules by typing the value itself. Page script
evaluation while a field holds a filled secret is refused with `SECRET_EVALUATE_BLOCKED`.

A field holds the secret beyond the page it was typed into. When a page is reloaded, or reached again through the
tab's history (back, forward) without coming from the browser's back-forward cache, the browser loads it anew and
puts back what its text fields held; password fields are not refilled, but a secret typed into a text field (an
API key, a one-time code, a user name) is, in the top-level page and in its frames alike. So the guard follows the
tab's history entry as well as the page: a tab holds a secret while it shows a document a secret was typed into, or
the history entry such a document was on (including the entries it moved to by itself, with `pushState` or a
fragment). Concretely:

- It is up from the fill on, across reloads of that page and whenever back or forward returns the tab to that entry.
- It lifts when the tab shows another entry: the submitted form led to the next page, the agent opened another
  address, or went back or forward to an entry where nothing was typed. Opening the same address again makes a new
  entry, where nothing was typed, so the guard is down there.
- An entry is forgotten when it leaves the tab's history (the tab navigates on from an earlier entry, or closes).
- If the tab's history cannot be read when the secret is about to be typed, nothing is typed; if it cannot be read
  when the guard is checked, the guard is up.

The browser's autofill and autocomplete are turned off in every profile the service launches (with the password
manager), so a value typed into a submitted form is not kept by the browser and offered in another page's field.

### Questions about the page

A selector or a text condition is a question about the page, and its answer (found or not found, how many) is not
masked. Many pages copy what is typed into an input's `value` attribute (React does for every controlled input), so
`css=#pw[value^="a"]` would ask whether a typed password starts with "a". The service therefore answers such
questions only as far as a snapshot would:

- While a tab can reach a page that holds a typed secret (the same rule as for `eval` above), a target or wait that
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
  agent is shown it, masked: a value the snapshot hides cannot be matched, whole or in part. Text conditions look
  in the page's text the way a snapshot captures it, so a value split over short text nodes (a code drawn one digit
  per box) is masked as a snapshot masks it before anything is compared. A text wait therefore finds only text a
  snapshot shows; text the snapshot leaves out (hidden from assistive technology, say) is not found.
- The network log's filters ask about requests the same way. A `url` filter (in a listing, a `wait` for a request,
  or an export to HAR) is matched against the address as it is shown, masked with every value known at that moment,
  as the text search `q` is: a request sent before its value became a secret lists as `[secret:NAME]` and its
  characters cannot be tested. A route rule with a `url` pattern does not apply to a request whose address holds a
  value that would be masked (the request goes on unchanged), since whether a rule applied can be seen; a rule
  without a `url` pattern applies as usual.

What is not covered: while no field holds a typed secret, CSS attribute selectors and XPath are not refused, so on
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
  its login in storage rather than cookies may sign out, and unsaved page state on it is lost.
- `refuse`: secrets stay refused on a marked site with `SECRET_DOCUMENT_SCRIPTED`, in later sessions of the profile
  too, until an operator clears the mark.
- `off`: marks last only as long as the session, and secrets are refused on a marked site.

A kept profile stores its marks beside it. To clear them:

```bash
reya-browser profile unmark work app.example.com
reya-browser profile unmark work '*'        # every site
```

## The secret-use log

Every use, refusal, request and answer is written to an append-only log beside the vault, with the secret's name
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
  `[secret:NAME]`.
- Values provided in answer to a secret request: the agent is told only that the secret was provided.
- Host secrets: they come in on the operator channel (`--secrets-file`, `--secrets-fd`, or the operator route), never
  through a tool call.
- Proxy credentials: they stay in the service's forwarder; the browser and the agent see neither.
- The vault key, the operator token and the dashboard's sign-in link.

The limits: a screenshot can show a secret drawn in a canvas, an image or a video; a page the agent may reach
can display a value it learned some other way; and while no field holds a typed secret, a CSS attribute selector or
an XPath can test guesses of a value such a page displays (see [Questions about the page](#questions-about-the-page)).
Grant each secret the narrowest sites and sessions that work.
