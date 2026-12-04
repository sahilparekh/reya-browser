// Package cft downloads, verifies and caches Chrome for Testing, Google's
// official automation build of Chrome, for hosts that have no usable browser
// installed.
//
// A Manager owns one cache directory. Resolve turns a version request
// ("stable", "beta", "158", "158.0.8127.107", "pinned") into a Release by
// reading Google's published JSON index. Install downloads that release,
// verifies it and unpacks it into the cache; Installed and List read the cache
// without touching the network; Prune removes old builds.
//
// Integrity. The index publishes no checksum, so trust rests on:
//
//   - the origin: the index and the archive are fetched only from the official
//     hosts over HTTPS with a verified certificate chain, redirects included
//     (a caller that overrides the base URL names its own allowed origins;
//     plain http is accepted only for a loopback host). Paths with dot
//     segments or encoded separators are refused in any spelling;
//   - the archive itself: the length the server announced, the object MD5 the
//     storage host sends in x-goog-hash when it does, a central directory whose
//     entries are well-formed, unique, non-overlapping and inside the limits,
//     and the CRC of every entry;
//   - the result: the expected browser executable exists after unpacking and
//     `--version` reports the version that was asked for;
//   - when the caller supplies Pins, a hard sha256 comparison.
//
// The sha256 of every installed archive is recorded in a manifest beside the
// build, so a later audit can compare it with another source.
//
// Unpacking refuses paths that leave the destination (absolute paths, "..",
// drive letters, backslashes), symlinks whose target resolves outside the
// destination (resolution follows the archive's other symlinks the way the
// kernel would), files placed under a symlink, duplicate names (case-folded,
// as macOS file systems are case-insensitive), special files, encrypted
// entries, and archives that exceed the entry-count and size limits.
// Symlinks must have ASCII names and targets (macOS treats different Unicode
// spellings of a name as one file, which could alias another entry) and must
// resolve to something that exists once unpacked. Files
// keep their executable bits; setuid, setgid and group/other write bits are
// dropped. Symlinks inside a macOS app bundle are kept, which the framework
// layout needs.
//
// Files written by this package are created by a plain process, so macOS
// never attaches the com.apple.quarantine attribute to them and Gatekeeper
// does not prompt when the browser first runs (a test checks this).
//
// Concurrency. Installs of one version are serialised inside the process and,
// through an advisory file lock, across processes, so two processes never
// download the same build twice. The cache directory must be owned by the
// current user, must not be a symlink and must not be writable by group or
// others; the Manager refuses to use it otherwise.
//
// Network. The HTTP client is injectable. The default client ignores proxy
// environment variables; a caller that needs a proxy passes a client set up
// for it. Requests carry only a generic User-Agent.
//
// On Linux, after unpacking, the browser's ELF dependencies are resolved
// against the standard library paths, and missing system libraries are
// reported (MissingLibrariesError) instead of failing later at launch. This
// package never installs system packages.
package cft
