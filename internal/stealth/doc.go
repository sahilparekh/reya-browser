// Package stealth keeps one stable, truthful identity per browser profile and
// applies it to Chrome.
//
// A Persona is that identity: the locale and languages, time zone, screen and
// window size, and the seed that makes one profile's input rhythm its own. It
// is derived once (Derive), stored next to the profile (SavePersona,
// LoadPersona) and reused on every launch, so a site sees the same person on
// every visit.
//
// The persona never invents a device. Operating system, CPU architecture,
// browser version, GPU, fonts and core count always come from the real host
// and the real browser; only the values that must follow a person's location
// (time zone, language) and the values headless Chrome gets wrong (the
// "HeadlessChrome" user agent, an 800x600 screen) are set.
//
// Identity turns a persona into what a launch needs:
//
//   - launch-level settings (Launch): environment, extra switches, window
//     placement and profile preferences. These reach every frame and every
//     worker with no code in the page, so they are preferred wherever they work;
//   - per-target calls (Identity.Hook, for package targets): in headless mode
//     only, the user agent and client-hint metadata with the headless marker
//     removed, sent on every page, frame and worker before it runs a script,
//     and a check that the virtual screen matches the persona. Where the
//     platform offers no launch-level way to set the locale (headless macOS),
//     the locale override is sent here as well.
//
// No JavaScript is ever injected into pages to change what they see: values a
// page reads are produced by the browser itself, so they agree across the
// page, its workers and the network.
package stealth
