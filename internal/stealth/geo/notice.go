package geo

// ProviderName identifies this provider in stealth.Geo.Source (followed by
// the database release, e.g. "dbip-country-lite:2026-12").
const ProviderName = "dbip-country-lite"

// Attribution is the credit the database licence requires wherever results
// from it are shown or used. Web pages must link it to https://db-ip.com.
const Attribution = "IP Geolocation by DB-IP (https://db-ip.com)"

// Notice is the full notice for the IP database, for an "about" or "licenses"
// command. It must be shown by any program that uses this package's lookups.
const Notice = `IP to country data: "IP to Country Lite" by DB-IP.com
IP Geolocation by DB-IP (https://db-ip.com)
Licensed under the Creative Commons Attribution 4.0 International License
(CC BY 4.0, https://creativecommons.org/licenses/by/4.0/).
The database is downloaded on first use and is not modified, only indexed.

Time zone and language data derived from the IANA tz database (public domain)
and Unicode CLDR (Unicode License v3).`

// DefaultURL is where the database is fetched from. {YYYY} and {MM} are
// replaced with the current UTC year and month; when that month is not
// published yet, the previous month is used.
const DefaultURL = "https://download.db-ip.com/free/dbip-country-lite-{YYYY}-{MM}.csv.gz"

// DefaultUserAgent is the only identifying header sent with a download. It is
// generic on purpose.
const DefaultUserAgent = "Mozilla/5.0 (compatible)"
