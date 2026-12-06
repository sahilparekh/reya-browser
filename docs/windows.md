# Windows

This page covers running Reya Browser on Windows 10 (version 1803 or later) and Windows 11, on x64 and Arm64:
installing it, where it keeps its files, what works differently from macOS and Linux, what it refuses to do rather
than do unsafely, and the known limits. Windows support is new: please report what breaks.

## Install

In PowerShell, as yourself (no administrator rights are needed):

```powershell
irm https://raw.githubusercontent.com/sahilparekh/reya-browser/main/install.ps1 | iex
```

`install.ps1` downloads the release `.zip` for your architecture, checks its SHA-256 against the release's
`checksums.txt` (it stops if the archive is missing from that file, listed twice, or does not match), installs
`reya-browser.exe` to `%LOCALAPPDATA%\Programs\reya-browser` and adds that folder to your user `PATH`. Nothing else
on the system is changed. Open a new terminal afterwards so it sees the new `PATH`.

To pick a release or a folder, download the script and run it with options:

```powershell
.\install.ps1 -Version v0.1.0 -Dir $env:LOCALAPPDATA\Programs\reya-browser
```

The same can be set with `REYA_BROWSER_VERSION` and `REYA_BROWSER_INSTALL_DIR`. The install folder is given an access list
that admits only you, SYSTEM and Administrators, and an existing folder that belongs to someone else is refused:
the background service runs the binary from there at every logon, so nobody else may be able to replace it. For the
same reason `reya-browser service install` and `reya-browser update` refuse a binary whose file or folder another
account can change. From source:
`go build -o reya-browser.exe ./cmd/reya-browser`.

Reya Browser drives an installed Google Chrome, Chrome Beta or Chromium, found in `Program Files`,
`Program Files (x86)` and `%LOCALAPPDATA%`. Without one, `reya-browser browser install` caches Chrome for Testing
(`win64`, and `win-arm64` for the versions where Google publishes it). Microsoft Edge is used only when
`REYA_BROWSER_CHROME_PATH` names its `msedge.exe`. The browser's version is read from the executable's version
information; the browser is never run just to ask its version.

## Where files live

| What | Folder |
| --- | --- |
| Configuration (`config.toml`) | `%APPDATA%\reya-browser` |
| Profiles, vault, Chrome for Testing cache, tokens, the control socket, logs | `%LOCALAPPDATA%\reya-browser` |

`REYA_BROWSER_HOME` overrides both, as on other systems (see [the background service](service.md)). The folders are
created with an access list that admits only you, SYSTEM and Administrators, and inherited by everything inside.

## What differs from macOS and Linux

- **File privacy.** Where Unix checks mode bits and owners, Windows checks access lists. Token, API key, node key,
  vault, webhook key and secrets files, and the data folders, must belong to you (or SYSTEM or Administrators) and
  admit nobody else. Files Reya Browser writes get such an access list when they are created. A data folder or
  vault file that admits others is made private with a warning, where Unix would tighten its mode.
- **The vault key** is kept in Windows Credential Manager (encrypted for your account by Windows), as it is kept in
  the Keychain on macOS. A key file named in the configuration must be private as above.
- **The control channel** is a Unix domain socket in the data folder (Windows supports them since 1803), with an
  access list that admits only you; the loopback HTTP port needs the operator or agent token, as everywhere.
- **Browsers** get their DevTools connection over inherited pipe handles (`--remote-debugging-pipe` with
  `--remote-debugging-io-pipes`), never over a TCP port. Each browser runs in a job object that ends it, and every
  process it started, when the service ends, even if the service is killed.
- **Stopping.** Windows has no signal another process can send to ask for a clean exit. `reya-browser stop` asks the
  service through its API; Ctrl-C or Ctrl-Break in its console also stop it cleanly. `stop --force` terminates it,
  and its browsers end with their job objects.
- **The background service.** `reya-browser service install` registers a Scheduled Task named
  `ReyaBrowser-<16 hex digits>` (from a hash of your account's SID) that starts the service at your logon, in your desktop session, so headed browsers
  can open windows. It is not a Windows service: a service runs in a session without a desktop.
- **Self-update.** `reya-browser update` moves the running `reya-browser.exe` aside to `reya-browser.exe.old` (kept
  as the rollback copy, as on other systems) and puts the new one in its place. Releases for Windows are `.zip`
  files. Copies installed by Scoop, WinGet or Chocolatey are not changed: the command prints the package manager's
  upgrade command instead.
- **Time zone.** Chrome on Windows takes its time zone from the system only (it ignores `TZ`), so a persona's time
  zone is set on each page and frame as it opens, which also reaches the workers that run in the same browser
  process. A worker running alone in a process no page has prepared (a service worker woken by a push, say) keeps
  this machine's zone. `doctor --stealth` says so in its notes.
- **Displays.** Headed sessions open windows on your desktop. There is no virtual display: `display.mode` `virtual`
  is ignored with a warning, and Xvfb is never started.

## What fails closed

Where Windows cannot give the same protection, Reya Browser refuses rather than carry on unprotected:

- A file or folder whose access list or owner cannot be read is treated as open to everyone and owned by someone
  else, so a token, key, vault or secrets file in that state is refused.
- If the control socket cannot be given its private access list, the service does not start.
- `--secrets-fd` is refused with an error that names `--secrets-file` instead.
- A browser process whose command line cannot be read is reported but never terminated, since it cannot be shown to
  belong to Reya Browser.
- Importing cookies from your everyday Chrome is not supported.

## Known limits

- No virtual display, so a headed session needs a signed-in desktop.
- `--secrets-fd` is Unix-only; use `--secrets-file`.
- Cookie import from your everyday Chrome is not supported.
- Chrome for Testing has no Arm64 build for some versions; install Google Chrome on those machines instead.

## What is verified only by CI

The Windows code builds and its tests run on GitHub's `windows-latest` runners (x64), with a real Chrome. Some
things are not covered there and have seen little use on real machines: Arm64 hosts, `reya-browser service install`
creating a real Scheduled Task (tests use a stand-in for `schtasks`), self-update replacing a running binary on a
real install, `install.ps1` downloading a published release, and machines whose policies change default access lists.
If you run Reya Browser in one of these setups, `reya-browser doctor` is the first thing to try, and reports are
welcome.
