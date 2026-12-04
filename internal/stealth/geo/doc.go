// Package geo turns a session's public exit address into the country, time
// zone and browser language a persona should present, so a session that
// leaves through a proxy in Germany looks like a person in Germany.
//
// Precision is deliberately country-level. Provider implements
// stealth.GeoProvider with a local lookup: no third party learns which
// address is being looked up. Its data is DB-IP's free "IP to Country Lite"
// database (about 700,000 IPv4 and IPv6 ranges, published monthly as gzipped
// CSV), which is not embedded in the binary: it is downloaded on first use
// into a cache directory the caller chooses, validated, and refreshed with a
// conditional request at most once per refresh interval. A stale copy keeps
// working offline. ModeNever only uses a copy already present.
//
// Each country maps to its most populous IANA time zone and the language its
// browsers most often report (CountryInfo), from a small built-in table
// derived from the IANA tz database and Unicode CLDR. Countries spanning
// several UTC offsets are flagged (Result.MultiZone) so callers can warn.
//
// ExitIP learns the exit address itself by asking an IP echo endpoint through
// the session's proxy dialer.
//
// # Attribution
//
// The IP database is licensed under CC BY 4.0 and requires attribution
// wherever its results are used:
//
//	IP Geolocation by DB-IP (https://db-ip.com)
//
// Attribution and Notice hold the text for an "about" or licences command.
package geo
