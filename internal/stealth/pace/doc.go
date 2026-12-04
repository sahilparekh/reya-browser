// Package pace keeps a browser session polite to the sites it visits and
// recognises when a site has put up a wall.
//
// Pacing (Pacer) is enforced in code, not asked of the model. Every
// registrable domain (eTLD+1) has two token buckets, one for navigations and
// one for page actions, and every call also gets a small random think time
// drawn from a seeded generator. Wait blocks until the budget allows the next
// call, never longer than a cap, and reports what it did so the tool can tell
// the agent it was slowed down. When a server answers 429 or 503, ObserveStatus
// backs the domain off (honouring Retry-After in either of its forms, capped)
// and slows its buckets; the slowdown decays back to normal over time.
//
// Wall recognition (Classify) looks at a compact observation of a page (final
// URL, status, a few headers, title, a bounded text sample, challenge iframes
// and scripts by URL) and says whether the page is a bot challenge, a CAPTCHA,
// a login wall, a block page or a rate limit, naming the vendor family when a
// well-known public signature matches. The signatures are data (Signatures),
// each with the public basis it rests on.
//
// This package only recognises walls so the agent and the human are told what
// happened and the session stops hammering the site. It contains no bypass or
// solving logic, and none belongs here: CAPTCHAs and login walls are handed to
// a human.
package pace
