package stealth

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Brands reported next to "Chromium" in client hints.
const (
	BrandChrome = "Google Chrome"
	BrandEdge   = "Microsoft Edge"
)

// BrowserInfo describes the real browser binary a persona is applied to.
type BrowserInfo struct {
	// Version is the product's full four-part version ("158.0.8127.108"),
	// from discovery or Browser.getVersion.
	Version string
	// ChromiumVersion is the full version of the Chromium the product is
	// built on. Google Chrome and Chromium report their own version there,
	// and it may be left empty for them. Edge numbers its builds differently
	// (Edge 120.0.2210.91 is Chromium 120.0.6099.x) and reports both, so it
	// is required for BrandEdge.
	ChromiumVersion string
	// Brand is the product brand the build reports in client hints next to
	// "Chromium": BrandChrome, BrandEdge, or "" for a plain Chromium build
	// (see BrandForChannel).
	Brand string
}

// Major returns the major version, or 0 when Version does not parse.
func (b BrowserInfo) Major() int {
	m, _, _ := strings.Cut(b.Version, ".")
	n, err := strconv.Atoi(m)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// chromium returns the Chromium version the brand list reports.
func (b BrowserInfo) chromium() string {
	if b.ChromiumVersion != "" {
		return b.ChromiumVersion
	}
	return b.Version
}

func fourPart(v string) bool {
	parts := strings.Split(v, ".")
	ok := len(parts) == 4 && isDigits(parts[0]) && parts[0] != "0" && parts[0][0] != '0'
	for _, p := range parts {
		ok = ok && isDigits(p)
	}
	return ok
}

func (b BrowserInfo) check() error {
	if !fourPart(b.Version) {
		return action.New(CodeBrowserInfoInvalid, fmt.Sprintf("browser version %q is not a four-part version", b.Version),
			"Pass the version reported by browser discovery or Browser.getVersion, e.g. 158.0.8127.108.")
	}
	switch b.Brand {
	case "", BrandChrome:
		if b.ChromiumVersion != "" && b.ChromiumVersion != b.Version {
			return action.New(CodeBrowserInfoInvalid,
				fmt.Sprintf("%s %s reports Chromium %s; the two are the same for this brand", brandName(b.Brand), b.Version, b.ChromiumVersion),
				"Leave ChromiumVersion empty for Google Chrome and Chromium.")
		}
		return nil
	case BrandEdge:
		if !fourPart(b.ChromiumVersion) {
			return action.New(CodeBrowserInfoInvalid,
				fmt.Sprintf("Microsoft Edge %s needs the version of the Chromium it is built on, got %q", b.Version, b.ChromiumVersion),
				"Edge reports its own and its Chromium build number; pass both, or the client hints would show a pair no real Edge sends.")
		}
		if (BrowserInfo{Version: b.ChromiumVersion}).Major() != b.Major() {
			return action.New(CodeBrowserInfoInvalid,
				fmt.Sprintf("Microsoft Edge %s cannot be built on Chromium %s: the major versions differ", b.Version, b.ChromiumVersion), "")
		}
		return nil
	}
	return action.New(CodeBrowserInfoInvalid, fmt.Sprintf("unknown browser brand %q", b.Brand),
		"Use BrandForChannel to pick the brand of the browser being launched.")
}

func brandName(b string) string {
	if b == "" {
		return "Chromium"
	}
	return b
}

// BrandForChannel returns the client-hint brand of a browser from its
// discovery channel ("stable", "beta", "chromium", "edge", "cft", "auto"):
// Google Chrome builds report BrandChrome, Edge BrandEdge, and Chromium no
// brand of its own. Chrome for Testing is treated as a Chrome build; its exact
// brand has not been verified.
func BrandForChannel(channel string) string {
	switch strings.ToLower(channel) {
	case "chromium":
		return ""
	case "edge":
		return BrandEdge
	default:
		return BrandChrome
	}
}

// BrandVersion is one entry of a client-hint brand list.
type BrandVersion struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

// UAMetadata is the client-hint metadata in the protocol's shape. It carries
// the deprecated fullVersion field, which Chrome still uses for
// uaFullVersion; without it a worker override reports an empty value.
type UAMetadata struct {
	Brands          []BrandVersion `json:"brands"`
	FullVersionList []BrandVersion `json:"fullVersionList"`
	FullVersion     string         `json:"fullVersion"`
	Platform        string         `json:"platform"`
	PlatformVersion string         `json:"platformVersion"`
	Architecture    string         `json:"architecture"`
	Model           string         `json:"model"`
	Mobile          bool           `json:"mobile"`
	Bitness         string         `json:"bitness"`
	Wow64           bool           `json:"wow64"`
	FormFactors     []string       `json:"formFactors"`
}

// UserAgent is the identity a headless browser is given in place of its own,
// which differs only by the "HeadlessChrome" marker.
type UserAgent struct {
	// String is the reduced User-Agent string, as headful Chrome sends it.
	String string
	// Metadata is the matching client-hint metadata.
	Metadata UAMetadata
}

// BuildUserAgent returns the user agent and client hints that the headful
// build of b reports on host: the reduced User-Agent string (frozen OS part,
// "<major>.0.0.0"), and client hints with the brand list in the order and
// GREASE spelling Chrome derives from the major version; "Chromium" carries
// the Chromium build and the product brand its own. Nothing is borrowed from
// another OS or another version.
func BuildUserAgent(host Host, b BrowserInfo) (UserAgent, error) {
	if err := b.check(); err != nil {
		return UserAgent{}, err
	}
	platform, uaPlatform, err := uaPlatforms(host.OS)
	if err != nil {
		return UserAgent{}, err
	}
	major := b.Major()
	ua := fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", uaPlatform, major)
	if b.Brand == BrandEdge {
		ua += fmt.Sprintf(" Edg/%d.0.0.0", major)
	}
	arch, bitness := uaArch(host.Arch)
	// A real Chrome on Linux reports an empty platform version; the kernel release would be a tell.
	platformVersion := host.OSVersion
	if platform == "Linux" {
		platformVersion = ""
	}
	return UserAgent{
		String: ua,
		Metadata: UAMetadata{
			Brands:          BrandList(major, b.Brand, strconv.Itoa(major), false),
			FullVersionList: fullVersionList(major, b),
			FullVersion:     b.Version,
			Platform:        platform,
			PlatformVersion: platformVersion,
			Architecture:    arch,
			Model:           "",
			Mobile:          false,
			Bitness:         bitness,
			Wow64:           false,
			FormFactors:     []string{"Desktop"},
		},
	}, nil
}

// fullVersionList is BrandList with full versions: the Chromium build for
// "Chromium", the product's own for its brand.
func fullVersionList(major int, b BrowserInfo) []BrandVersion {
	list := BrandList(major, b.Brand, b.Version, true)
	for i := range list {
		if list[i].Brand == "Chromium" {
			list[i].Version = b.chromium()
		}
	}
	return list
}

// uaPlatforms returns the client-hint platform and the frozen platform part
// of the reduced User-Agent string. The reduced string names an Intel Mac and
// x86_64 Linux on every CPU: Chrome froze those values for all users.
func uaPlatforms(os string) (platform, uaPlatform string, err error) {
	switch os {
	case OSMacOS:
		return "macOS", "Macintosh; Intel Mac OS X 10_15_7", nil
	case OSLinux:
		return "Linux", "X11; Linux x86_64", nil
	case OSWindows:
		return "Windows", "Windows NT 10.0; Win64; x64", nil
	}
	return "", "", action.New(CodeHostUnsupported, fmt.Sprintf("unsupported operating system %q: personas are made for macOS, Linux and Windows", os),
		"Run the browser on macOS, Linux or Windows; the browser is never made to claim an operating system it does not run on.")
}

// uaArch maps a Go architecture to the client-hint architecture and bitness.
func uaArch(goarch string) (arch, bitness string) {
	switch goarch {
	case "arm64":
		return "arm", "64"
	case "arm":
		return "arm", "32"
	case "386":
		return "x86", "32"
	default:
		return "x86", "64"
	}
}

// GREASE values Chrome uses for the made-up brand (the "updated" algorithm,
// on by default since Chrome 104).
var (
	greaseChars    = []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	greaseVersions = []string{"8", "99", "24"}
	brandOrders    = [6][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
)

// GreaseBrand returns the made-up brand and its major version for a Chrome
// major version, e.g. 158 -> ("Not.A/Brand", "24").
func GreaseBrand(major int) (brand, version string) {
	n := len(greaseChars)
	return "Not" + greaseChars[major%n] + "A" + greaseChars[(major+1)%n] + "Brand", greaseVersions[major%len(greaseVersions)]
}

// BrandList returns the client-hint brand list Chrome computes for a major
// version: the GREASE brand, "Chromium" and the product brand (when there is
// one), in the order Chrome derives from the major version. version is what
// the real brands report (the major for the low-entropy list, the full version
// for fullVersionList); full makes the GREASE version "<n>.0.0.0".
func BrandList(major int, brand, version string, full bool) []BrandVersion {
	gb, gv := GreaseBrand(major)
	if full {
		gv += ".0.0.0"
	}
	grease := BrandVersion{gb, gv}
	chromium := BrandVersion{"Chromium", version}
	if brand == "" {
		out := make([]BrandVersion, 2)
		out[major%2] = grease
		out[(major+1)%2] = chromium
		return out
	}
	order := brandOrders[major%len(brandOrders)]
	out := make([]BrandVersion, 3)
	out[order[0]] = grease
	out[order[1]] = chromium
	out[order[2]] = BrandVersion{brand, version}
	return out
}

// SecCHUA renders a brand list the way the Sec-CH-UA header carries it.
func SecCHUA(list []BrandVersion) string {
	parts := make([]string, len(list))
	for i, b := range list {
		parts[i] = strconv.Quote(b.Brand) + ";v=" + strconv.Quote(b.Version)
	}
	return strings.Join(parts, ", ")
}

// HeadlessFree reports whether s carries no headless marker.
func HeadlessFree(s string) bool {
	return !strings.Contains(strings.ToLower(s), "headless")
}
