# Error codes

This page lists every error code the service can answer with: what it means, the HTTP status it is sent with, and whether a retry can help. For fixes to the common ones, see [troubleshooting.md](troubleshooting.md).

Every error has the same shape, in a tool result and in an HTTP answer:

```json
{"ok": false, "changed": false, "error": {"code": "ELEMENT_NOT_FOUND", "message": "No element matches @e9", "hint": "Take a snapshot and use a ref from it."}}
```

- `code` is stable: branch on it. Codes are covered by [versioning](versioning.md).
- `message` says what happened and `hint` says what to do next. Their wording may change in any release; do not parse them.

**HTTP status.** Codes about the request itself, the caller's identity or the service have their own status. Codes that describe the outcome of the work a tool did (an element not found, a wait that timed out) are answered with `200` and `"ok": false`: the request worked, the page did not cooperate. A few answers use another status than the table shows (for example `409` when a call was cancelled because its client was ended); the table gives the usual one.

**Retry.** The column is advice derived from the HTTP status, not a promise about each code: `429` (back off and retry after the `Retry-After` header when there is one), `502` and `503` (retry later), `409` (retry once the conflict, such as a lease or a pause, is resolved), `408` (retry with more time or a smaller step), `200` (the page did not cooperate: act on the hint, such as taking a new snapshot, then try again), and "no" for errors in the request that a retry cannot fix. A call that may have changed the page (a click, a fill) is not always safe to repeat: look at the page first.

**BATCH_ABORTED.** The message names the failed step by its zero-based position in `steps` ("Step 0 (click) failed: ELEMENT_NOT_FOUND: …" is the first step), the same number as that step's `step` member in `data.steps`; the `code` of the step's own error is in the message and in that step's `error`. Progress messages count steps from 1. See [tools.md](tools.md#tools).

The table is generated from the code by `go run ./docs/gen` (the codes are the `action.Code` constants of the service's packages; the meaning is each constant's doc comment) and checked in CI.

<!-- BEGIN GENERATED: errors (docs/gen; do not edit by hand) -->

252 codes.

| Code | HTTP | Retry | Meaning | Declared in |
|---|---|---|---|---|
| `AGENT_ONLY` | 403 | no | The route takes the agent token; the operator token is refused. | httpapi |
| `AMBIGUOUS_TARGET` | 200 | after acting on the hint | A selector matches several elements and no index was given. | action |
| `API_BUSY` | 429 | yes, after `Retry-After` or a pause | Too many calls, clients or streams at once. | httpapi |
| `AUTH_LOCKED` | 429 | yes, after `Retry-After` or a pause | Too many refused credentials came from this address; it must wait. | httpapi |
| `AUTH_SECRET_REFUSED` | 200 | after acting on the hint | Dialog text named a secret that cannot be used there. | tabs |
| `BATCH_ABORTED` | 200 | after acting on the hint | A batch step failed and the remaining steps did not run. | action |
| `BODY_TOO_LARGE` | 413 | no | The request body is over the route's limit. | httpapi |
| `BROWSER_ARG_FORBIDDEN` | 200 | after acting on the hint | An extra launch argument is on the never-add list (or test-only). | browser |
| `BROWSER_ARG_INVALID` | 200 | after acting on the hint | Launch options are malformed (not a switch, relative user-data-dir, ...). | browser |
| `BROWSER_CACHE_UNSAFE` | 200 | after acting on the hint | The cache directory is a symlink, is writable by other users, or belongs to another user. | cft |
| `BROWSER_CHECKSUM_MISMATCH` | 200 | after acting on the hint | A downloaded archive did not match its pinned sha256. | browser |
| `BROWSER_CLOSED` | 200 | after acting on the hint | The session's browser was closed (by Close, or by its user in a visible window) and is not coming back. | supervisor |
| `BROWSER_CLOSE_INCOMPLETE` | 200 | after acting on the hint | Some of the browser's processes could not be confirmed gone after Close. | launcher |
| `BROWSER_CRASHED` | 200 | after acting on the hint | The browser process died unexpectedly. | browser |
| `BROWSER_DOWNLOAD_DISABLED` | 200 | after acting on the hint | No matching build is cached and downloading is off. | cft |
| `BROWSER_DOWNLOAD_FAILED` | 200 | after acting on the hint | The Chrome for Testing download failed. | browser |
| `BROWSER_INFO_INVALID` | 200 | after acting on the hint | The browser version or brand given to build the user agent is unusable. | stealth |
| `BROWSER_INSTALL_INVALID` | 200 | after acting on the hint | The unpacked build failed verification (executable missing, wrong version, unsafe archive). | cft |
| `BROWSER_LAUNCH_FAILED` | 200 | after acting on the hint | The browser process failed to start or exited during start-up. | browser |
| `BROWSER_LAUNCH_TIMEOUT` | 200 | after acting on the hint | No CDP handshake within the launch timeout. | browser |
| `BROWSER_LIBRARIES_MISSING` | 200 | after acting on the hint | The downloaded browser needs system libraries the host does not have. | cft |
| `BROWSER_NOT_FOUND` | 200 | after acting on the hint | No usable browser binary and no Chrome for Testing fallback. | browser |
| `BROWSER_PLATFORM_UNSUPPORTED` | 200 | after acting on the hint | Chrome for Testing publishes no build for this operating system and architecture (or not for the requested version). | cft |
| `BROWSER_UNRESPONSIVE` | 200 | after acting on the hint | The browser stopped answering health checks. | browser |
| `BROWSER_VERSION_UNKNOWN` | 200 | after acting on the hint | The requested version does not exist in the index. | cft |
| `BROWSER_VERSION_UNSUPPORTED` | 200 | after acting on the hint | The browser found is older than MinChromeMajor. | browser |
| `CANCELED` | 200 | after acting on the hint | The call was canceled before it finished. | tabs |
| `CANCELLED` | 200 | after acting on the hint | The caller cancelled the call. | action, tools |
| `CDP_DISCONNECTED` | 200 | after acting on the hint | The connection to the browser is gone: the browser exited, the pipe closed, or Close was called. | cdp |
| `CDP_POLICY_DENIED` | 200 | after acting on the hint | The stealth call policy refused to send the method because pages can detect it, or because the call lacked the grant it needs. Nothing was written to the browser. | cdp |
| `CDP_PROTOCOL_ERROR` | 200 | after acting on the hint | The browser answered with an error, or sent something this client cannot accept (a malformed or oversized message). | cdp |
| `CDP_SESSION_DETACHED` | 200 | after acting on the hint | The target behind the session went away (tab closed, frame removed, worker ended) while the call was pending or before it was made. | cdp |
| `CDP_TIMEOUT` | 200 | after acting on the hint | The browser did not answer a call before the caller's deadline or the default call timeout. | cdp |
| `CHECK_FAILED` | 200 | after acting on the hint | The checked state did not change after the click. | action |
| `CLEAR_FAILED` | 200 | after acting on the hint | A field could not be emptied before typing. | action |
| `CLIENT_REQUIRED` | 400 | no | The route needs the client id header from a client handshake. | httpapi |
| `CLIENT_UNKNOWN` | 404 | no | The client id was never issued, expired, or was ended. | httpapi |
| `CONDITION_INVALID` | 200 | after acting on the hint | An until condition that cannot be read. | hitl |
| `CONSOLE_BAD_FILTER` | 200 | after acting on the hint | A filter parameter does not parse. | network/console |
| `CONSOLE_CLOSED` | 200 | after acting on the hint | Capture stopped with the session. | network/console |
| `CONSOLE_DEBUG_REQUIRED` | 200 | after acting on the hint | Console.* calls and exceptions were asked for in a stealth mode. | network/console |
| `DASHBOARD_OFF` | 200 | after acting on the hint | The service serves no dashboard (dashboard.enabled is false), or has no TCP listener a browser could reach. | httpapi |
| `DIALOG_KIND_MISMATCH` | 200 | after acting on the hint | The action does not apply to that kind of dialog (choose on a JavaScript dialog, text on a sign-in dialog …). | tabs |
| `DIALOG_OPEN` | 200 | after acting on the hint | A JavaScript dialog blocks the page. | action |
| `DIALOG_PENDING` | 200 | after acting on the hint | The tab is blocked by a JavaScript dialog that waits for an answer. | tabs |
| `DISPLAY_LOST` | 200 | after acting on the hint | The virtual display a session ran on ended. | display |
| `DISPLAY_START_ABORTED` | 200 | after acting on the hint | The caller was cancelled, or its deadline passed, while its display was starting. The error wraps the context's error. | display |
| `DISPLAY_START_FAILED` | 200 | after acting on the hint | Xvfb did not start, or did not accept an authorized connection in time. | display |
| `DISPLAY_UNAVAILABLE` | 200 | after acting on the hint | Headful launch on Linux without a display and without Xvfb. | browser |
| `DISPLAY_XVFB_NOT_FOUND` | 200 | after acting on the hint | A headed session needs a virtual display and Xvfb is not installed. | display |
| `DOCUMENT_CHANGED` | 200 | after acting on the hint | The page navigated while it was being read. | action |
| `DOWNLOADS_OFF` | 200 | after acting on the hint | The session has no download directory. | tabs |
| `DOWNLOAD_DIR_INVALID` | 200 | after acting on the hint | The session's download directory is a link, not a directory, or not owned by this user. | tabs |
| `DOWNLOAD_NOT_FOUND` | 200 | after acting on the hint | No download has that id. | tabs |
| `DOWNLOAD_TIMEOUT` | 200 | after acting on the hint | No download finished in time. | tabs |
| `ELEMENT_COVERED` | 200 | after acting on the hint | Another element receives the pointer at the element's position. | action |
| `ELEMENT_NOT_FOUND` | 200 | after acting on the hint | A selector or ref matches no element. | action, tabs |
| `ENGINE_LICENSE_DENIED` | 200 | after acting on the hint | A licensed engine refused to start (license exit codes). | browser |
| `ENGINE_NOT_CONFIGURED` | 200 | after acting on the hint | A bring-your-own engine has no binary configured. | browser |
| `ENGINE_UNAVAILABLE` | 200 | after acting on the hint | The requested browser engine is not available. | runtime |
| `ENGINE_UNSUPPORTED` | 200 | after acting on the hint | The engine is known but not available yet. | browser |
| `EVAL_ERROR` | 200 | after acting on the hint | A script threw. The isolated-world layer uses the same value. | action, worlds |
| `EVAL_RESULT_UNSERIALIZABLE` | 200 | after acting on the hint | The script ran but its result cannot be returned as JSON. | action |
| `EVAL_TIMEOUT` | 200 | after acting on the hint | A script did not finish in time. | action |
| `EVENTS_CLOSED` | 200 | after acting on the hint | The bus has been shut down. | events |
| `EVENTS_LAGGED` | 200 | after acting on the hint | A subscriber did not keep up and was dropped. The error wraps a *LaggedError that says where to resume reading. | events |
| `EXPORT_FAILED` | 200 | after acting on the hint | Writing a trace failed. | record |
| `EXPORT_PATH_DENIED` | 200 | after acting on the hint | An export path cannot be used (it exists, or its folder does not). | record |
| `FEDCM_ACCOUNT_NOT_FOUND` | 200 | after acting on the hint | No account of the sign-in dialog matches. | tabs |
| `FEDCM_CHOOSE_ACCOUNT` | 200 | after acting on the hint | Accept was used on a sign-in dialog that lists several accounts. | tabs |
| `FORBIDDEN_ORIGIN` | 403 | no | The request's Host or Origin is not allowed. | tools |
| `FORCE_CLOSE_INCOMPLETE` | 200 | after acting on the hint | A force close could not confirm every process gone. | profile |
| `FRAME_DETACHED` | 200 | after acting on the hint | The frame holding the element was removed. | action |
| `FRONT_KEY_IN_USE` | 409 | once the conflict is resolved | A front key was used by a second front while another uses it (one key per front), or by a service that is itself a front (fronts do not chain). | cluster |
| `GEO_DB_UNAVAILABLE` | 200 | after acting on the hint | No usable copy of the database exists and none could be fetched (offline, never-download mode, a broken mirror). | stealth/geo |
| `GEO_EXIT_IP` | 200 | after acting on the hint | The public address could not be learned through the dialer. | stealth/geo |
| `GEO_INVALID` | 200 | after acting on the hint | A supplied location (time zone, locale, country, coordinates) is not valid. | stealth |
| `GEO_NOT_FOUND` | 200 | after acting on the hint | The database has no country for the address. | stealth/geo |
| `GEO_NO_PUBLIC_LOCATION` | 200 | after acting on the hint | The address is private, loopback, link-local, shared (CGNAT), documentation or otherwise reserved; it says nothing about where anyone is. | stealth/geo |
| `HOST_SECRETS_OFF` | 409 | once the conflict is resolved | Secrets were handed over, but the secrets source does not include the host. | httpapi |
| `HOST_UNSUPPORTED` | 200 | after acting on the hint | The host runs an operating system personas are not made for (anything but macOS, Linux and Windows). It is refused rather than reported as another OS. | stealth |
| `HUMAN_ONLY` | 403 | no | The operation is reserved for a human operator at the terminal or dashboard. | tools |
| `HUMAN_TIMEOUT` | 200 | after acting on the hint | A wait for a person to hand the session back ran out; the session stays paused. | hitl |
| `INTERNAL` | 500 | no | An unexpected failure inside the service. | tools |
| `INVALID_ARGS` | 200 | after acting on the hint | A parameter is missing, malformed or out of range. | action, tabs, targets |
| `INVALID_PARAMS` | 400 | no | Arguments fail the tool's schema (unknown key, wrong type, bad enum value). | tools |
| `KEY_UNKNOWN` | 200 | after acting on the hint | A key name is not known. | action |
| `LOGIN_TIMEOUT` | 200 | after acting on the hint | The sign-in condition did not become true in time. The session stays paused for the person; calling login again keeps waiting without reloading the page. | hitl |
| `MAIN_WORLD_DISABLED` | 200 | after acting on the hint | Main-world evaluation is turned off for the session. | action |
| `METHOD_NOT_ALLOWED` | 405 | no | The route exists but not for this method. | httpapi |
| `NAVIGATION_FAILED` | 200 | after acting on the hint | The browser could not load the URL. | action, targets |
| `NAVIGATION_TIMEOUT` | 200 | after acting on the hint | The page did not respond in time. | action |
| `NET_BAD_FILTER` | 200 | after acting on the hint | A filter parameter does not parse. | network |
| `NET_BODY_TOO_LARGE` | 200 | after acting on the hint | The body does not fit the inline budget, or is over the stored-body cap. | network |
| `NET_BODY_UNAVAILABLE` | 200 | after acting on the hint | The body is pending, absent, not retained, or gone from the browser. | network |
| `NET_CLOSED` | 200 | after acting on the hint | The recorder or router was closed with its session. | network |
| `NET_CURSOR_EXPIRED` | 200 | after acting on the hint | Updates after the cursor were dropped from retention. Results are still returned. | network |
| `NET_EXPORT_FAILED` | 200 | after acting on the hint | Writing an export or a saved body failed. | network |
| `NET_PATH_NOT_ALLOWED` | 200 | after acting on the hint | A save or export path resolves outside the allowed directories. | network |
| `NET_REQUEST_NOT_FOUND` | 200 | after acting on the hint | The request id is unknown or was evicted. | network |
| `NET_RULE_INVALID` | 200 | after acting on the hint | An interception rule is malformed. | network |
| `NET_RULE_NOT_FOUND` | 200 | after acting on the hint | No interception rule has that id. | network |
| `NET_TOO_MANY_WAITERS` | 200 | after acting on the hint | Too many long-polls are waiting on one session at once. | network |
| `NODE_UNREACHABLE` | 502 | yes, later | The node that runs the session does not answer. The session is not recreated elsewhere: its state lives in that browser. | cluster |
| `NOT_A_SELECT` | 200 | after acting on the hint | Options were given for something that is not a native select. | action |
| `NOT_CHECKABLE` | 200 | after acting on the hint | The requested state cannot be set (a radio cannot be unchecked). | action |
| `NOT_EDITABLE` | 200 | after acting on the hint | Text was meant for something that is not a text field. | action |
| `NOT_ENABLED` | 200 | after acting on the hint | The element is disabled. | action |
| `NOT_IMPLEMENTED` | 501 | no | The tool or action is declared but not available in this build. | tools |
| `NOT_STABLE` | 200 | after acting on the hint | The element kept moving. | action |
| `NOT_VISIBLE` | 200 | after acting on the hint | The element has no visible box. | action |
| `NO_DIALOG` | 200 | after acting on the hint | No pending dialog matches. | tabs |
| `NO_HISTORY` | 200 | after acting on the hint | There is no history entry in that direction. | action |
| `NO_NODE_AVAILABLE` | 503 | yes, later | No node can take a new session now (all draining, none matches what was asked, all unreachable or full); the message says which. | cluster |
| `OPERATOR_LOCAL_ONLY` | 403 | no | The operator token was sent from another machine. | httpapi |
| `OPERATOR_ONLY` | 403 | no | The route takes the operator token; the agent token is refused. | httpapi |
| `OPTION_NOT_FOUND` | 200 | after acting on the hint | A select has no option with the given value or label. | action |
| `PAGE_ERROR` | 200 | after acting on the hint | An unexpected failure while working on the page. | action |
| `PERSONA_HOST_MISMATCH` | 200 | after acting on the hint | The persona was made on another operating system. Applying it would make the browser claim an OS it does not run on, which is refused. | stealth |
| `PERSONA_INVALID` | 200 | after acting on the hint | A persona (or persona.json) is malformed, written by a newer version, or internally inconsistent. | stealth |
| `PERSONA_IO` | 200 | after acting on the hint | Reading or writing persona.json failed. | stealth |
| `PROC_BAD_DIR` | 200 | after acting on the hint | The user-data-dir argument is empty or not an absolute path. | proc |
| `PROC_FOREIGN_DIR` | 200 | after acting on the hint | A kill was refused because the user-data-dir is not under one of the configured data roots (and KillOptions.AllowForeign was not set). | proc |
| `PROC_INEXACT_LISTING` | 200 | after acting on the hint | Some processes of the profile were found only through a joined command line (no exact argv), so they were reported but not signalled. | proc |
| `PROC_LIST_FAILED` | 200 | after acting on the hint | The process table could not be read. | proc |
| `PROC_UNSUPPORTED` | 200 | after acting on the hint | Process inspection is not implemented on this operating system. | proc |
| `PROFILE_CONFIRM_REQUIRED` | 200 | after acting on the hint | A destructive operation was asked for without confirmation. | profile |
| `PROFILE_ENGINE_MISMATCH` | 200 | after acting on the hint | The profile was created for another engine. | profile |
| `PROFILE_EXISTS` | 200 | after acting on the hint | A profile with this name already exists. | profile |
| `PROFILE_IN_USE` | 409 | once the conflict is resolved | The profile is bound to a live session (ours, another daemon's, or a browser started outside Reya Browser). | profile |
| `PROFILE_IO` | 200 | after acting on the hint | A file system operation on the profile failed. | profile |
| `PROFILE_IS_DEFAULT_CHROME_DIR` | 200 | after acting on the hint | The user-data-dir is Chrome's own default profile directory. | browser |
| `PROFILE_METADATA_INVALID` | 200 | after acting on the hint | Profile.json cannot be read or is from a newer version. | profile |
| `PROFILE_NAME_INVALID` | 200 | after acting on the hint | The name does not match the allowed pattern, or is reserved. | profile |
| `PROFILE_NOT_ALLOWED` | 403 | no | The caller's API key does not allow this persistent profile. | session |
| `PROFILE_NOT_FOUND` | 200 | after acting on the hint | No profile has this name. | profile |
| `PROFILE_OPTION_INVALID` | 200 | after acting on the hint | An option (engine, keychain mode, fingerprint choice) has an unknown value. | profile |
| `PROFILE_PATH_REFUSED` | 200 | after acting on the hint | A path is a symlink, not a plain directory, or lies outside the directories Reya Browser manages. | profile |
| `PROFILE_VERSION_DOWNGRADE` | 200 | after acting on the hint | The browser is older than the one that last opened the profile. | profile |
| `PROXY_AUTH_FAILED` | 200 | after acting on the hint | The proxy rejected the credentials, or asked for some and none were given. | action |
| `PROXY_CHECK_FAILED` | 200 | after acting on the hint | The proxy answered, but the start-up check request through it failed (the proxy refused the check's site, or the site answered with an error). | action |
| `PROXY_INVALID` | 200 | after acting on the hint | The proxy setting cannot be used (not a proxy URL, credentials written out instead of named, a secret that is missing or out of scope). | action |
| `PROXY_UNREACHABLE` | 200 | after acting on the hint | The proxy could not be reached, dropped the connection or did not answer in time. | action |
| `RATE_LIMITED` | 429 | yes, after `Retry-After` or a pause | An API key went over its request budget. | httpapi |
| `RATE_LIMITED_LOCAL` | 200 | after acting on the hint | The pacing delay would exceed the caller's timeout or the wait cap. The hint says when to retry. | stealth/pace |
| `RECORDING_LIMIT` | 200 | after acting on the hint | The session's recording reached its size limit; later commands are not logged. | record |
| `RECORDING_NOT_ACTIVE` | 200 | after acting on the hint | The session has no DOM recording (it is off for the session). | record |
| `RECORDING_UNAVAILABLE` | 200 | after acting on the hint | Recording is turned off, or there is no recording of that session. | record |
| `REDIRECT_LOOP` | 200 | after acting on the hint | The same address redirected elsewhere too many times. | action |
| `REMOTE_KEY_REQUIRED` | 403 | no | The agent token was sent from another machine; remote agents use an API key. | httpapi |
| `REPLAY_EXISTS` | 200 | after acting on the hint | A script of that name exists and the call did not ask to replace it. | record/replay |
| `REPLAY_LOCATOR_AMBIGUOUS` | 200 | after acting on the hint | A step's locators point at more than one element. | record/replay |
| `REPLAY_LOCATOR_NOT_FOUND` | 200 | after acting on the hint | A step's element could not be found again. | record/replay |
| `REPLAY_NOT_FOUND` | 200 | after acting on the hint | There is no script of that name. | record/replay |
| `REPLAY_PARAM_INVALID` | 200 | after acting on the hint | A parameter is unknown, or its value is not allowed (a literal for a secret parameter, a secret value, a placeholder where none may go). | record/replay |
| `REPLAY_PARAM_MISSING` | 200 | after acting on the hint | A parameter the script declares was not given. | record/replay |
| `REPLAY_PAUSED` | 200 | after acting on the hint | The session is paused for a person. | record/replay |
| `REPLAY_SCRIPT_INVALID` | 200 | after acting on the hint | The script (or what it would be made from) does not pass the checks. | record/replay |
| `REPLAY_SECRET_DENIED` | 200 | after acting on the hint | A step's secret was refused (unknown, not for this site, a site the agent scripted …). The step's own code says which. | record/replay |
| `REPLAY_STEP_FAILED` | 200 | after acting on the hint | A step's tool call failed for another reason (its code is in the result). | record/replay |
| `REPLAY_UNEXPECTED_PAGE` | 200 | after acting on the hint | The page is not the one the script expects (before or after a step). | record/replay |
| `REPLAY_WALL` | 200 | after acting on the hint | A step landed on a bot check or another wall. | record/replay |
| `RESULT_TOO_LARGE` | 200 | after acting on the hint | The result exceeds limits and could not be saved to a file. | tools |
| `ROUTE_NOT_FOUND` | 404 | no | No route has this path. | httpapi |
| `SCREENSHOT_FAILED` | 200 | after acting on the hint | The browser could not capture, or the image could not be made small enough. | shot |
| `SCREENSHOT_MASK_FAILED` | 200 | after acting on the hint | The sensitive areas could not be located reliably, so no image is returned. | shot, vault |
| `SCREENSHOT_TIMEOUT` | 200 | after acting on the hint | The browser did not deliver the image in time. | shot |
| `SECRETS_CHANGED` | 200 | after acting on the hint | A call's result is not shown because a secret was added, changed or provided while the call ran. What the call did was done. The message is the same whatever the call returned and whatever the secret is. | vault |
| `SECRETS_OFF` | 200 | after acting on the hint | Placeholders and the secret tool are turned off in this setup. | runtime |
| `SECRET_AGENT_DENIED` | 200 | after acting on the hint | The agent token is not in the secret's agent allow-list. | vault |
| `SECRET_AUTH_REJECTED` | 200 | after acting on the hint | The server rejected the credentials we answered an auth challenge with. | vault |
| `SECRET_DOCUMENT_SCRIPTED` | 200 | after acting on the hint | A secret is not typed into a page that agent-supplied script ran on (or that such a page can reach), since that script may be waiting to copy it. | action |
| `SECRET_DOMAIN_DENIED` | 200 | after acting on the hint | The target frame's origin is not in the secret's domains. | vault |
| `SECRET_EVALUATE_BLOCKED` | 200 | after acting on the hint | Page script, a raw read, a selector that tests what elements hold, a text directive in an address, or copy, cut, paste or drag, refused because a secret this session typed reached the tab or the site (or a page holds one now). | vault |
| `SECRET_EXISTS` | 200 | after acting on the hint | The name belongs to a secret that exists already; a request only ever creates a new one. | runtime |
| `SECRET_FIELD_EDIT_REFUSED` | 200 | after acting on the hint | Keys, text, undo, a drop, a press on a number field or a one-box fill that could change part of a field that may hold a typed secret, or a character sent where no text field takes it, in a tab a typed secret may have reached; only a fill that replaces the whole value changes such a field. | vault |
| `SECRET_FRAME_DENIED` | 200 | after acting on the hint | The target frame is allowed but an ancestor frame is not, or the tab is linked to a window of a site that is not (one opened the other and can send it anywhere). | vault |
| `SECRET_INPUT_REFUSED` | 200 | after acting on the hint | A tool call was refused before it ran because its arguments hold a stored secret's value. The message says nothing about the value, the secret or where it was. | vault |
| `SECRET_INSECURE_ORIGIN` | 200 | after acting on the hint | An http: origin and the pattern did not opt in to http. | vault |
| `SECRET_KIND_MISMATCH` | 200 | after acting on the hint | The placeholder form does not fit the secret's kind. | vault |
| `SECRET_LOCKED` | 200 | after acting on the hint | The secret is locked after repeated strikes and is not typed until an operator unlocks it. | vault |
| `SECRET_NAME_INVALID` | 200 | after acting on the hint | A secret name that cannot be normalized to UPPER_SNAKE. | vault |
| `SECRET_NOT_ALLOWED` | 200 | after acting on the hint | An API key named a secret it may not use. | httpapi |
| `SECRET_OUTPUT_WITHHELD` | 200 | after acting on the hint | A result was withheld whole, or a tab answers no more calls, because a stored secret's value was found outside the secret's own sites (the sites it is allowed on; for a secret allowed everywhere, the sites it was typed on), or in a page that was open before the value was known. The message says nothing about the value, the secret or where it was. | vault |
| `SECRET_PLACEHOLDER_INVALID` | 200 | after acting on the hint | A malformed placeholder tag or name. | vault |
| `SECRET_PLACEHOLDER_NOT_ALLOWED` | 200 | after acting on the hint | A placeholder appeared outside the fields that accept one. | vault |
| `SECRET_PLAINTEXT_DENIED` | 200 | after acting on the hint | Typed text holds a stored value in clear on a non-allowed origin. | vault |
| `SECRET_REQUEST_CLOSED` | 200 | after acting on the hint | The request is no longer open (answered, expired, or its session closed). | runtime |
| `SECRET_REQUEST_DECLINED` | 200 | after acting on the hint | The human declined the request. | vault |
| `SECRET_REQUEST_LIMIT` | 200 | after acting on the hint | Too many open requests for one session. | vault |
| `SECRET_REQUEST_TIMEOUT` | 200 | after acting on the hint | No answer within the wait time. | vault |
| `SECRET_SCOPE_INVALID` | 200 | after acting on the hint | A domain pattern, session or agent entry that is not acceptable. | vault |
| `SECRET_SESSION_DENIED` | 200 | after acting on the hint | The session is not in the secret's session allow-list. | vault |
| `SECRET_SITE_CLEANED` | 200 | after acting on the hint | A secret was asked for on a site the agent's code had run on; the site's stored data that script can reach was wiped and its tabs reloaded, so the fill can be tried again on the fresh page. Nothing was typed. | action |
| `SECRET_TARGET_CHANGED` | 200 | after acting on the hint | The frame navigated or focus moved while typing. | vault |
| `SECRET_TARGET_NOT_EDITABLE` | 200 | after acting on the hint | The fill target is not a focusable editable element. | vault |
| `SECRET_UNKNOWN` | 200 | after acting on the hint | No secret with that name. | vault |
| `SECRET_VALUE_INVALID` | 200 | after acting on the hint | An empty, oversized or malformed value for the secret's kind. | vault |
| `SELECT_ALL_REFUSED` | 200 | after acting on the hint | Select-all was asked for while focus is not in a text field. | action |
| `SERVICE_UNAVAILABLE` | 503 | yes, later | The background service could not be started or reached. | tools |
| `SERVICE_VERSION_MISMATCH` | 200 | after acting on the hint | The client and the background service disagree on the API. | tools |
| `SESSION_CONFIG_INVALID` | 200 | after acting on the hint | A session option is out of range or not allowed. | session |
| `SESSION_CRASHED` | 200 | after acting on the hint | The session's browser died; the session must be closed and created again. | session |
| `SESSION_EXISTS` | 409 | once the conflict is resolved | Create with a name that is taken. | session |
| `SESSION_HEADLESS` | 409 | once the conflict is resolved | The call needs the session's browser window, and it runs without one. | session |
| `SESSION_LEASED` | 409 | once the conflict is resolved | A driving call, close or release by a caller that does not hold the session's lease while its owner is alive. | session |
| `SESSION_LIMIT` | 429 | yes, after `Retry-After` or a pause | The session limit is reached and no session can be evicted. | session |
| `SESSION_NAME_INVALID` | 200 | after acting on the hint | A session name does not match the allowed pattern. | session |
| `SESSION_NOT_FOUND` | 404 | no | No session has this id or name (or it is closing). | session |
| `SESSION_NOT_PAUSED` | 409 | once the conflict is resolved | A resume of a session that is not paused. | session |
| `SESSION_ON_NODE` | 409 | once the conflict is resolved | An operator route of the front was asked about a session that runs on a node; the operator acts on it on that node. | cluster |
| `SESSION_PAUSED` | 409 | once the conflict is resolved | The session is paused for a person; driving calls (and, for a private pause, reads) are refused until it is resumed. The message says who paused it and why. | session |
| `SESSION_SHUTTING_DOWN` | 503 | yes, later | The service is stopping and takes no new sessions. | session |
| `STALE_REF` | 200 | after acting on the hint | The ref's element was removed, or its document was replaced. | action |
| `STEALTH_MAIN_WORLD_REFUSED` | 200 | after acting on the hint | A call needed the page's main world and the session runs at the strict stealth level, where main-world access is refused even with a grant. | cdp |
| `TAB_CLOSED` | 200 | after acting on the hint | The tab (or frame or worker) is gone. | targets |
| `TAB_CLOSE_FAILED` | 200 | after acting on the hint | The browser did not close the tab in time. | tabs |
| `TAB_CRASHED` | 200 | after acting on the hint | The tab's renderer crashed. Loading a URL in it (or reloading) brings it back; until then actions on it fail. | targets |
| `TAB_HIDDEN` | 200 | after acting on the hint | The tab is in the background and may not be brought to the front. | action |
| `TAB_NOT_FOUND` | 200 | after acting on the hint | No tab has that id. | tabs |
| `TAB_SWITCHED` | 200 | after acting on the hint | A ref from one tab was used after the active tab changed to another. | tabs |
| `TARGET_CLOSED` | 200 | after acting on the hint | The tab closed during the action. | action |
| `TENANT_NOT_ALLOWED` | 403 | no | A request named a tenant without a front key, or a front key's request named none or an invalid one. | cluster |
| `TEXT_REFUSED` | 200 | after acting on the hint | The text-transform hook (secret placeholders) refused the text. The hook's own error, with its specific code, is passed through when it has one. | action |
| `TIMEOUT` | 408 | yes, with more time or a smaller step | The call ran out of time. | tabs, tools |
| `TLS_REQUIRED` | 403 | no | A request from another machine came over plain HTTP. | httpapi |
| `TOOL_DISABLED` | 403 | no | The tool exists but this server was started without it. | tools |
| `TRACE_TOO_LARGE` | 200 | after acting on the hint | A trace export grew past record.export_max_mb. | record |
| `TYPE_VERIFY_FAILED` | 200 | after acting on the hint | The field does not hold the typed text afterwards. | action |
| `UNAUTHORIZED` | 401 | no | The API token is missing or wrong. | tools |
| `UNKNOWN_TOOL` | 404 | no | No tool has this name. | tools |
| `UNSUPPORTED_MEDIA_TYPE` | 415 | no | A request body that is not JSON. | httpapi |
| `UPLOAD_FAILED` | 200 | after acting on the hint | The files could not be copied for the page (disk full, permissions). | tabs |
| `UPLOAD_NOT_A_FILE` | 200 | after acting on the hint | A path is a directory, device, socket or pipe. | tabs |
| `UPLOAD_NOT_FOUND` | 200 | after acting on the hint | A file does not exist. | tabs |
| `UPLOAD_NO_CHOOSER` | 200 | after acting on the hint | The element is not a file input and clicking it opened no file chooser. | tabs |
| `UPLOAD_PATH_NOT_ALLOWED` | 200 | after acting on the hint | A file is outside every upload root, on the always-denied list, or one the session downloaded after it typed a secret. | tabs |
| `UPLOAD_TOO_LARGE` | 200 | after acting on the hint | The files are larger than the limit. | tabs |
| `UPLOAD_TOO_MANY` | 200 | after acting on the hint | More files than the input (or the limit) accepts. | tabs |
| `UPLOAD_UNSUPPORTED_PICKER` | 200 | after acting on the hint | The page opened a file picker that is not tied to an &lt;input type=file&gt; (the File System Access API). | tabs |
| `VAULT_BUSY` | 200 | after acting on the hint | Another process holds the vault lock. | vault |
| `VAULT_CORRUPT` | 200 | after acting on the hint | The vault file or a record is not valid. | vault |
| `VAULT_EXISTS` | 200 | after acting on the hint | A vault already exists where a new one was to be created. | vault |
| `VAULT_HUMAN_ONLY` | 200 | after acting on the hint | An agent-scoped caller tried to write a value. | vault |
| `VAULT_KEY_CONFLICT` | 200 | after acting on the hint | Two key sources hold different keys. | vault |
| `VAULT_KEY_UNAVAILABLE` | 200 | after acting on the hint | No key source answers with this vault's key. | vault |
| `VAULT_NOT_FOUND` | 200 | after acting on the hint | No vault exists in the directory. | vault |
| `VAULT_PERMISSIONS` | 200 | after acting on the hint | Vault files are owned by another user or cannot be made private. | vault |
| `VAULT_READ_ONLY` | 200 | after acting on the hint | A write on a vault opened read-only. | vault |
| `VAULT_UNAVAILABLE` | 200 | after acting on the hint | The vault exists but this process could not open it. | runtime |
| `WAIT_TIMEOUT` | 200 | after acting on the hint | A wait condition was not met in time. | action |
| `WEBHOOK_NOT_FOUND` | 200 | after acting on the hint | No configured endpoint has this id. | httpapi |

Exit codes of tool commands (`reya-browser <tool> …`): 0 when the call succeeds, 1 for any error not listed here.

| Code | Exit code |
|---|---|
| `INVALID_PARAMS` | 2 |
| `UNKNOWN_TOOL` | 2 |
| `SERVICE_UNAVAILABLE` | 3 |
| `NAVIGATION_TIMEOUT` | 4 |
| `TIMEOUT` | 4 |
| `WAIT_TIMEOUT` | 4 |
| `SESSION_PAUSED` | 5 |
| `CANCELLED` | 130 |

<!-- END GENERATED: errors -->
