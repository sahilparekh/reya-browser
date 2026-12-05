package detect

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// What a real desktop Chrome reports as its platform version
// (navigator.userAgentData.getHighEntropyValues platformVersion, and the
// Sec-CH-UA-Platform-Version request header), per platform. Chromium's
// GetPlatformVersion (components/embedder_support/user_agent_utils.cc)
// returns:
//   - Linux (and Fuchsia): the empty string, as the client hints
//     specification requires ("If platform is either "Linux" or
//     "Fuchsia": return the empty string");
//   - Windows: the Universal API contract version, "<major>.<minor>.0",
//     read from the registry value
//     HKLM\SOFTWARE\Microsoft\WindowsRuntime\WellKnownContracts
//     Windows.Foundation.UniversalApiContract (such as "15.0.0" on Windows
//     11; "1.0.0" to "6.0.0" for early Windows 10 releases; "19.0.0" when
//     the value cannot be read); the specification gives "0.<n>.0" for
//     Windows 7 to 8.1, which current Chrome no longer runs on. Never the
//     kernel's "10.0.<build>";
//   - macOS: the OS version as major.minor.bugfix ("15.1.0", "26.6.2").
//
// The model is empty on every desktop platform.
var (
	windowsPlatformVersion = regexp.MustCompile(`^(?:[1-9][0-9]?\.[0-9]{1,2}\.0|0\.[1-3]\.0)$`)
	macPlatformVersion     = regexp.MustCompile(`^(?:1[0-9]|[2-9][0-9])\.[0-9]{1,2}\.[0-9]{1,2}$`)
)

// platformVersionRule returns why v is not what a real desktop Chrome on
// platform reports, or "" when it is. ok is false for a platform the rule
// does not cover.
func platformVersionRule(platform, v string) (problem string, ok bool) {
	switch platform {
	case "Linux", "Fuchsia":
		if v != "" {
			return fmt.Sprintf("platform version %q on %s, where a real browser reports the empty string", v, platform), true
		}
	case "Windows":
		if !windowsPlatformVersion.MatchString(v) {
			return fmt.Sprintf("platform version %q on Windows, where a real browser reports its Universal API contract version (\"15.0.0\")", v), true
		}
	case "macOS":
		if !macPlatformVersion.MatchString(v) {
			return fmt.Sprintf("platform version %q on macOS, where a real browser reports the OS version (\"15.1.0\")", v), true
		}
	default:
		return "", false
	}
	return "", true
}

// platformVersionCheck applies the platform's rule to the platform version
// and model every context presented, from script and in its requests.
func platformVersionCheck(c *checker, nav map[string]string, ctxs []ctxView) {
	if len(ctxs) == 0 || ctxs[0].v.High == nil {
		c.set("identity", "identity.platform-version", NA, "", "the page has no high-entropy client hints (identity.client-hints fails)")
		return
	}
	pg := ctxs[0].v
	platform := pg.UAPlatform
	if _, ok := platformVersionRule(platform, ""); !ok {
		c.set("identity", "identity.platform-version", NA, fmt.Sprintf("platform %q", platform), "no rule for this platform")
		return
	}
	var p []string
	seen := map[string]bool{}
	judge := func(where, v string) {
		if prob, _ := platformVersionRule(platform, v); prob != "" && !seen[where] {
			seen[where] = true
			p = append(p, where+": "+prob)
		}
	}
	headers := 0
	header := func(where string, hd map[string]string) {
		if pv := hd["Sec-Ch-Ua-Platform-Version"]; pv != "" {
			headers++
			v, err := strconv.Unquote(pv)
			if err != nil {
				p = append(p, fmt.Sprintf("%s Sec-CH-UA-Platform-Version %s is not a quoted string", where, pv))
				return
			}
			judge(where+" Sec-CH-UA-Platform-Version", v)
		}
		if m := hd["Sec-Ch-Ua-Model"]; m != "" && m != `""` {
			p = append(p, fmt.Sprintf("%s Sec-CH-UA-Model %s on a desktop", where, m))
		}
	}
	header("page document", nav)
	for _, x := range ctxs {
		if x.v.High != nil {
			judge(x.name, x.v.High.PlatformVersion)
			if x.v.High.Model != "" {
				p = append(p, fmt.Sprintf("%s model %q on a desktop", x.name, x.v.High.Model))
			}
		}
		header(x.name+" fetch", x.v.Headers)
		header(x.name+" document", x.v.Nav)
	}
	if headers == 0 {
		p = append(p, "no request carried Sec-CH-UA-Platform-Version although the pages ask for it")
	}
	ev := fmt.Sprintf("%s platform version %q in %d contexts and %d requests", platform, pg.High.PlatformVersion, len(ctxs), headers)
	if len(p) > 0 {
		c.set("identity", "identity.platform-version", Fail, ev, strings.Join(p, "; "))
		return
	}
	c.set("identity", "identity.platform-version", Pass, ev, "")
}
