// Package cookiestore reads the cookies of a Chromium-family browser profile
// while the browser is not running.
//
// It finds the profile's cookie database (Network/Cookies, or Cookies in
// older profiles), refuses to read it while a browser holds the profile
// (the SingletonLock in the user data directory, plus an optional check of
// the caller's own), and reads it with a small built-in read-only reader of
// the SQLite file format instead of an SQLite engine (which would add
// several MB to the binary). Committed write-ahead-log frames are applied;
// a rollback journal left by a crash refuses the read (ErrHotJournal).
//
// The cookies table has changed over the years (column names, order and
// set); columns are found by name, rows written before a column was added
// take its declared default, and the schema version (meta.version) decides
// how values are decoded.
//
// Encrypted values ("v10"/"v11" prefixes, AES-128-CBC with a PBKDF2-SHA1
// key) are decrypted with Keys tried in order. DefaultKeys lists the fixed
// passwords a browser uses with --use-mock-keychain (macOS) or
// --password-store=basic (Linux), then the OS store (macOS Keychain through
// /usr/bin/security, Linux Secret Service over D-Bus). An OS key is asked
// only when the fixed ones fail, at most once per read. Values of schema
// version 24 and later start with SHA-256 of the host, which is checked
// and removed.
//
// Values never leave the package unless the caller asks (Options.Values)
// and then only through Value.Reveal or an export function: Value prints,
// logs and marshals as "[redacted]", and errors never carry one.
package cookiestore
