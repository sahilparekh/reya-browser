package geo

import "sort"

// Country is what a country implies for a browser: the time zone most of its
// people live in and the language their browsers most often report.
type Country struct {
	// Code is the ISO 3166-1 alpha-2 code ("DE"). XK stands for Kosovo, as in
	// the IP database.
	Code string
	// Timezone is the IANA zone of the most populous area ("Europe/Berlin").
	Timezone string
	// Locale is the primary language in the form Chrome reports it
	// (stealth.BrowserLocale): "de-DE", "en-IN", "zh-TW", "sr-Latn".
	Locale string
	// MultiZone is set when the country has other zones whose UTC offset
	// differs from Timezone at some time of the year. The zone is then a
	// guess for anyone outside the main area, and callers should say so.
	MultiZone bool
	// UIFallback is set when Chrome has no interface translation for the
	// language: the browser interface and the default Intl locale are then
	// English (stealth.ChromeUILocale), while the content-language list
	// still leads with Locale. Callers may warn, as for MultiZone.
	UIFallback bool
}

// CountryInfo returns the table row for an ISO 3166-1 alpha-2 code (upper
// case). The table covers every country and territory in the IANA time zone
// database plus Kosovo; uninhabited territories without a zone of their own
// (BV, HM) are absent.
func CountryInfo(code string) (Country, bool) {
	i := sort.Search(len(countries), func(i int) bool { return countries[i].Code >= code })
	if i < len(countries) && countries[i].Code == code {
		return countries[i], true
	}
	return Country{}, false
}

// Countries returns a copy of the whole table, sorted by code.
func Countries() []Country {
	out := make([]Country, len(countries))
	copy(out, countries[:])
	return out
}

// countries is sorted by Code.
//
// Provenance (tzdb 2026f, CLDR 49):
//   - Timezone: the first zone listed for the country in the tz database's
//     zone.tab (which lists the most populous zone first where geography
//     allows), except AU Australia/Sydney, BR America/Sao_Paulo, CA
//     America/Toronto, PS Asia/Hebron, RU Europe/Moscow, UA Europe/Kyiv, UZ
//     Asia/Tashkent, where the first listed zone is not the most populous.
//     XK uses Europe/Belgrade.
//   - MultiZone: another zone of the same country had a different UTC offset
//     on 2026-01-15 or 2026-07-15.
//   - Locale: language of CLDR likelySubtags "und-<CC>" (English when CLDR has
//     no entry), with that country as region. When that language is not one
//     Chrome ships its interface in, the most spoken official language that
//     Chrome does ship is used (else the most spoken one, else English).
//     Overrides where browsers mostly run in another language: en-IN, en-PK,
//     en-PH, en-KE, en-UG, en-NA, en-BT, en-SS, da-FO; en-US for US
//     territories (AS, GU, MP, VI, UM) and AQ; "sq" for XK (browsers do not
//     report the XK region). Spanish-speaking Latin America and the
//     Caribbean (AR BO CL CO CR CU DO EC GT HN MX NI PA PE PR PY SV UY VE)
//     use "es-419", the Latin-American Spanish Chrome reports; Spain keeps
//     es-ES and Equatorial Guinea es-GQ. MU and SC use English (en-MU,
//     en-SC), TD French (fr-TD). Locales are in stealth.BrowserLocale form.
//   - UIFallback: stealth.ChromeUILocale gives English for a non-English
//     locale. With the rule above no row needs it today; the field keeps
//     the table honest if a language without a Chrome translation is
//     chosen.
var countries = [...]Country{
	{"AD", "Europe/Andorra", "ca-AD", false, false},
	{"AE", "Asia/Dubai", "ar-AE", false, false},
	{"AF", "Asia/Kabul", "fa-AF", false, false},
	{"AG", "America/Antigua", "en-AG", false, false},
	{"AI", "America/Anguilla", "en-AI", false, false},
	{"AL", "Europe/Tirane", "sq-AL", false, false},
	{"AM", "Asia/Yerevan", "hy-AM", false, false},
	{"AO", "Africa/Luanda", "pt-AO", false, false},
	{"AQ", "Antarctica/McMurdo", "en-US", true, false},
	{"AR", "America/Argentina/Buenos_Aires", "es-419", false, false},
	{"AS", "Pacific/Pago_Pago", "en-US", false, false},
	{"AT", "Europe/Vienna", "de-AT", false, false},
	{"AU", "Australia/Sydney", "en-AU", true, false},
	{"AW", "America/Aruba", "nl-AW", false, false},
	{"AX", "Europe/Mariehamn", "sv-AX", false, false},
	{"AZ", "Asia/Baku", "az-AZ", false, false},
	{"BA", "Europe/Sarajevo", "bs-BA", false, false},
	{"BB", "America/Barbados", "en-BB", false, false},
	{"BD", "Asia/Dhaka", "bn-BD", false, false},
	{"BE", "Europe/Brussels", "nl-BE", false, false},
	{"BF", "Africa/Ouagadougou", "fr-BF", false, false},
	{"BG", "Europe/Sofia", "bg-BG", false, false},
	{"BH", "Asia/Bahrain", "ar-BH", false, false},
	{"BI", "Africa/Bujumbura", "fr-BI", false, false},
	{"BJ", "Africa/Porto-Novo", "fr-BJ", false, false},
	{"BL", "America/St_Barthelemy", "fr-BL", false, false},
	{"BM", "Atlantic/Bermuda", "en-BM", false, false},
	{"BN", "Asia/Brunei", "ms-BN", false, false},
	{"BO", "America/La_Paz", "es-419", false, false},
	{"BQ", "America/Kralendijk", "nl-BQ", false, false},
	{"BR", "America/Sao_Paulo", "pt-BR", true, false},
	{"BS", "America/Nassau", "en-BS", false, false},
	{"BT", "Asia/Thimphu", "en-BT", false, false},
	{"BW", "Africa/Gaborone", "en-BW", false, false},
	{"BY", "Europe/Minsk", "ru-BY", false, false},
	{"BZ", "America/Belize", "en-BZ", false, false},
	{"CA", "America/Toronto", "en-CA", true, false},
	{"CC", "Indian/Cocos", "ms-CC", false, false},
	{"CD", "Africa/Kinshasa", "fr-CD", true, false},
	{"CF", "Africa/Bangui", "fr-CF", false, false},
	{"CG", "Africa/Brazzaville", "fr-CG", false, false},
	{"CH", "Europe/Zurich", "de-CH", false, false},
	{"CI", "Africa/Abidjan", "fr-CI", false, false},
	{"CK", "Pacific/Rarotonga", "en-CK", false, false},
	{"CL", "America/Santiago", "es-419", true, false},
	{"CM", "Africa/Douala", "fr-CM", false, false},
	{"CN", "Asia/Shanghai", "zh-CN", true, false},
	{"CO", "America/Bogota", "es-419", false, false},
	{"CR", "America/Costa_Rica", "es-419", false, false},
	{"CU", "America/Havana", "es-419", false, false},
	{"CV", "Atlantic/Cape_Verde", "pt-CV", false, false},
	{"CW", "America/Curacao", "nl-CW", false, false},
	{"CX", "Indian/Christmas", "en-CX", false, false},
	{"CY", "Asia/Nicosia", "el-CY", false, false},
	{"CZ", "Europe/Prague", "cs-CZ", false, false},
	{"DE", "Europe/Berlin", "de-DE", false, false},
	{"DJ", "Africa/Djibouti", "fr-DJ", false, false},
	{"DK", "Europe/Copenhagen", "da-DK", false, false},
	{"DM", "America/Dominica", "en-DM", false, false},
	{"DO", "America/Santo_Domingo", "es-419", false, false},
	{"DZ", "Africa/Algiers", "ar-DZ", false, false},
	{"EC", "America/Guayaquil", "es-419", true, false},
	{"EE", "Europe/Tallinn", "et-EE", false, false},
	{"EG", "Africa/Cairo", "ar-EG", false, false},
	{"EH", "Africa/El_Aaiun", "ar-EH", false, false},
	{"ER", "Africa/Asmara", "en-ER", false, false},
	{"ES", "Europe/Madrid", "es-ES", true, false},
	{"ET", "Africa/Addis_Ababa", "am-ET", false, false},
	{"FI", "Europe/Helsinki", "fi-FI", false, false},
	{"FJ", "Pacific/Fiji", "en-FJ", false, false},
	{"FK", "Atlantic/Stanley", "en-FK", false, false},
	{"FM", "Pacific/Chuuk", "en-FM", true, false},
	{"FO", "Atlantic/Faroe", "da-FO", false, false},
	{"FR", "Europe/Paris", "fr-FR", false, false},
	{"GA", "Africa/Libreville", "fr-GA", false, false},
	{"GB", "Europe/London", "en-GB", false, false},
	{"GD", "America/Grenada", "en-GD", false, false},
	{"GE", "Asia/Tbilisi", "ka-GE", false, false},
	{"GF", "America/Cayenne", "fr-GF", false, false},
	{"GG", "Europe/Guernsey", "en-GG", false, false},
	{"GH", "Africa/Accra", "en-GH", false, false},
	{"GI", "Europe/Gibraltar", "en-GI", false, false},
	{"GL", "America/Nuuk", "da-GL", true, false},
	{"GM", "Africa/Banjul", "en-GM", false, false},
	{"GN", "Africa/Conakry", "fr-GN", false, false},
	{"GP", "America/Guadeloupe", "fr-GP", false, false},
	{"GQ", "Africa/Malabo", "es-GQ", false, false},
	{"GR", "Europe/Athens", "el-GR", false, false},
	{"GS", "Atlantic/South_Georgia", "en-GS", false, false},
	{"GT", "America/Guatemala", "es-419", false, false},
	{"GU", "Pacific/Guam", "en-US", false, false},
	{"GW", "Africa/Bissau", "pt-GW", false, false},
	{"GY", "America/Guyana", "en-GY", false, false},
	{"HK", "Asia/Hong_Kong", "zh-HK", false, false},
	{"HN", "America/Tegucigalpa", "es-419", false, false},
	{"HR", "Europe/Zagreb", "hr-HR", false, false},
	{"HT", "America/Port-au-Prince", "fr-HT", false, false},
	{"HU", "Europe/Budapest", "hu-HU", false, false},
	{"ID", "Asia/Jakarta", "id-ID", true, false},
	{"IE", "Europe/Dublin", "en-IE", false, false},
	{"IL", "Asia/Jerusalem", "he-IL", false, false},
	{"IM", "Europe/Isle_of_Man", "en-IM", false, false},
	{"IN", "Asia/Kolkata", "en-IN", false, false},
	{"IO", "Indian/Chagos", "en-IO", false, false},
	{"IQ", "Asia/Baghdad", "ar-IQ", false, false},
	{"IR", "Asia/Tehran", "fa-IR", false, false},
	{"IS", "Atlantic/Reykjavik", "is-IS", false, false},
	{"IT", "Europe/Rome", "it-IT", false, false},
	{"JE", "Europe/Jersey", "en-JE", false, false},
	{"JM", "America/Jamaica", "en-JM", false, false},
	{"JO", "Asia/Amman", "ar-JO", false, false},
	{"JP", "Asia/Tokyo", "ja-JP", false, false},
	{"KE", "Africa/Nairobi", "en-KE", false, false},
	{"KG", "Asia/Bishkek", "ky-KG", false, false},
	{"KH", "Asia/Phnom_Penh", "km-KH", false, false},
	{"KI", "Pacific/Tarawa", "en-KI", true, false},
	{"KM", "Indian/Comoro", "ar-KM", false, false},
	{"KN", "America/St_Kitts", "en-KN", false, false},
	{"KP", "Asia/Pyongyang", "ko-KP", false, false},
	{"KR", "Asia/Seoul", "ko-KR", false, false},
	{"KW", "Asia/Kuwait", "ar-KW", false, false},
	{"KY", "America/Cayman", "en-KY", false, false},
	{"KZ", "Asia/Almaty", "ru-KZ", false, false},
	{"LA", "Asia/Vientiane", "lo-LA", false, false},
	{"LB", "Asia/Beirut", "ar-LB", false, false},
	{"LC", "America/St_Lucia", "en-LC", false, false},
	{"LI", "Europe/Vaduz", "de-LI", false, false},
	{"LK", "Asia/Colombo", "si-LK", false, false},
	{"LR", "Africa/Monrovia", "en-LR", false, false},
	{"LS", "Africa/Maseru", "en-LS", false, false},
	{"LT", "Europe/Vilnius", "lt-LT", false, false},
	{"LU", "Europe/Luxembourg", "fr-LU", false, false},
	{"LV", "Europe/Riga", "lv-LV", false, false},
	{"LY", "Africa/Tripoli", "ar-LY", false, false},
	{"MA", "Africa/Casablanca", "ar-MA", false, false},
	{"MC", "Europe/Monaco", "fr-MC", false, false},
	{"MD", "Europe/Chisinau", "ro-MD", false, false},
	{"ME", "Europe/Podgorica", "sr-Latn", false, false},
	{"MF", "America/Marigot", "fr-MF", false, false},
	{"MG", "Indian/Antananarivo", "fr-MG", false, false},
	{"MH", "Pacific/Majuro", "en-MH", false, false},
	{"MK", "Europe/Skopje", "mk-MK", false, false},
	{"ML", "Africa/Bamako", "fr-ML", false, false},
	{"MM", "Asia/Yangon", "my-MM", false, false},
	{"MN", "Asia/Ulaanbaatar", "mn-MN", true, false},
	{"MO", "Asia/Macau", "zh-MO", false, false},
	{"MP", "Pacific/Saipan", "en-US", false, false},
	{"MQ", "America/Martinique", "fr-MQ", false, false},
	{"MR", "Africa/Nouakchott", "ar-MR", false, false},
	{"MS", "America/Montserrat", "en-MS", false, false},
	{"MT", "Europe/Malta", "en-MT", false, false},
	{"MU", "Indian/Mauritius", "en-MU", false, false},
	{"MV", "Indian/Maldives", "en-MV", false, false},
	{"MW", "Africa/Blantyre", "en-MW", false, false},
	{"MX", "America/Mexico_City", "es-419", true, false},
	{"MY", "Asia/Kuala_Lumpur", "ms-MY", false, false},
	{"MZ", "Africa/Maputo", "pt-MZ", false, false},
	{"NA", "Africa/Windhoek", "en-NA", false, false},
	{"NC", "Pacific/Noumea", "fr-NC", false, false},
	{"NE", "Africa/Niamey", "fr-NE", false, false},
	{"NF", "Pacific/Norfolk", "en-NF", false, false},
	{"NG", "Africa/Lagos", "en-NG", false, false},
	{"NI", "America/Managua", "es-419", false, false},
	{"NL", "Europe/Amsterdam", "nl-NL", false, false},
	{"NO", "Europe/Oslo", "nb-NO", false, false},
	{"NP", "Asia/Kathmandu", "ne-NP", false, false},
	{"NR", "Pacific/Nauru", "en-NR", false, false},
	{"NU", "Pacific/Niue", "en-NU", false, false},
	{"NZ", "Pacific/Auckland", "en-NZ", true, false},
	{"OM", "Asia/Muscat", "ar-OM", false, false},
	{"PA", "America/Panama", "es-419", false, false},
	{"PE", "America/Lima", "es-419", false, false},
	{"PF", "Pacific/Tahiti", "fr-PF", true, false},
	{"PG", "Pacific/Port_Moresby", "en-PG", true, false},
	{"PH", "Asia/Manila", "en-PH", false, false},
	{"PK", "Asia/Karachi", "en-PK", false, false},
	{"PL", "Europe/Warsaw", "pl-PL", false, false},
	{"PM", "America/Miquelon", "fr-PM", false, false},
	{"PN", "Pacific/Pitcairn", "en-PN", false, false},
	{"PR", "America/Puerto_Rico", "es-419", false, false},
	{"PS", "Asia/Hebron", "ar-PS", false, false},
	{"PT", "Europe/Lisbon", "pt-PT", true, false},
	{"PW", "Pacific/Palau", "en-PW", false, false},
	{"PY", "America/Asuncion", "es-419", false, false},
	{"QA", "Asia/Qatar", "ar-QA", false, false},
	{"RE", "Indian/Reunion", "fr-RE", false, false},
	{"RO", "Europe/Bucharest", "ro-RO", false, false},
	{"RS", "Europe/Belgrade", "sr-RS", false, false},
	{"RU", "Europe/Moscow", "ru-RU", true, false},
	{"RW", "Africa/Kigali", "en-RW", false, false},
	{"SA", "Asia/Riyadh", "ar-SA", false, false},
	{"SB", "Pacific/Guadalcanal", "en-SB", false, false},
	{"SC", "Indian/Mahe", "en-SC", false, false},
	{"SD", "Africa/Khartoum", "ar-SD", false, false},
	{"SE", "Europe/Stockholm", "sv-SE", false, false},
	{"SG", "Asia/Singapore", "en-SG", false, false},
	{"SH", "Atlantic/St_Helena", "en-SH", false, false},
	{"SI", "Europe/Ljubljana", "sl-SI", false, false},
	{"SJ", "Arctic/Longyearbyen", "nb-SJ", false, false},
	{"SK", "Europe/Bratislava", "sk-SK", false, false},
	{"SL", "Africa/Freetown", "en-SL", false, false},
	{"SM", "Europe/San_Marino", "it-SM", false, false},
	{"SN", "Africa/Dakar", "fr-SN", false, false},
	{"SO", "Africa/Mogadishu", "ar-SO", false, false},
	{"SR", "America/Paramaribo", "nl-SR", false, false},
	{"SS", "Africa/Juba", "en-SS", false, false},
	{"ST", "Africa/Sao_Tome", "pt-ST", false, false},
	{"SV", "America/El_Salvador", "es-419", false, false},
	{"SX", "America/Lower_Princes", "en-SX", false, false},
	{"SY", "Asia/Damascus", "ar-SY", false, false},
	{"SZ", "Africa/Mbabane", "en-SZ", false, false},
	{"TC", "America/Grand_Turk", "en-TC", false, false},
	{"TD", "Africa/Ndjamena", "fr-TD", false, false},
	{"TF", "Indian/Kerguelen", "fr-TF", false, false},
	{"TG", "Africa/Lome", "fr-TG", false, false},
	{"TH", "Asia/Bangkok", "th-TH", false, false},
	{"TJ", "Asia/Dushanbe", "ru-TJ", false, false},
	{"TK", "Pacific/Fakaofo", "en-TK", false, false},
	{"TL", "Asia/Dili", "pt-TL", false, false},
	{"TM", "Asia/Ashgabat", "ru-TM", false, false},
	{"TN", "Africa/Tunis", "ar-TN", false, false},
	{"TO", "Pacific/Tongatapu", "en-TO", false, false},
	{"TR", "Europe/Istanbul", "tr-TR", false, false},
	{"TT", "America/Port_of_Spain", "en-TT", false, false},
	{"TV", "Pacific/Funafuti", "en-TV", false, false},
	{"TW", "Asia/Taipei", "zh-TW", false, false},
	{"TZ", "Africa/Dar_es_Salaam", "sw-TZ", false, false},
	{"UA", "Europe/Kyiv", "uk-UA", true, false},
	{"UG", "Africa/Kampala", "en-UG", false, false},
	{"UM", "Pacific/Midway", "en-US", true, false},
	{"US", "America/New_York", "en-US", true, false},
	{"UY", "America/Montevideo", "es-419", false, false},
	{"UZ", "Asia/Tashkent", "uz-UZ", false, false},
	{"VA", "Europe/Vatican", "it-VA", false, false},
	{"VC", "America/St_Vincent", "en-VC", false, false},
	{"VE", "America/Caracas", "es-419", false, false},
	{"VG", "America/Tortola", "en-VG", false, false},
	{"VI", "America/St_Thomas", "en-US", false, false},
	{"VN", "Asia/Ho_Chi_Minh", "vi-VN", false, false},
	{"VU", "Pacific/Efate", "en-VU", false, false},
	{"WF", "Pacific/Wallis", "fr-WF", false, false},
	{"WS", "Pacific/Apia", "en-WS", false, false},
	{"XK", "Europe/Belgrade", "sq", false, false},
	{"YE", "Asia/Aden", "ar-YE", false, false},
	{"YT", "Indian/Mayotte", "fr-YT", false, false},
	{"ZA", "Africa/Johannesburg", "en-ZA", false, false},
	{"ZM", "Africa/Lusaka", "en-ZM", false, false},
	{"ZW", "Africa/Harare", "en-ZW", false, false},
}
