package stealth

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Brand lists Chrome is known to send, from real browsers; 158 was checked
// against a live headless Chrome 158 on macOS.
func TestBrandListMatchesChrome(t *testing.T) {
	tests := []struct {
		major int
		brand string
		want  string
	}{
		{120, BrandChrome, `"Not_A Brand";v="8", "Chromium";v="120", "Google Chrome";v="120"`},
		{124, BrandChrome, `"Chromium";v="124", "Google Chrome";v="124", "Not-A.Brand";v="99"`},
		{138, BrandChrome, `"Not)A;Brand";v="8", "Chromium";v="138", "Google Chrome";v="138"`},
		{158, BrandChrome, `"Chromium";v="158", "Not.A/Brand";v="24", "Google Chrome";v="158"`},
		{124, BrandEdge, `"Chromium";v="124", "Microsoft Edge";v="124", "Not-A.Brand";v="99"`},
	}
	for _, tt := range tests {
		got := SecCHUA(BrandList(tt.major, tt.brand, strconv.Itoa(tt.major), false))
		if got != tt.want {
			t.Errorf("%d %s: %s\nwant %s", tt.major, tt.brand, got, tt.want)
		}
	}
}

func TestBrandListShape(t *testing.T) {
	for major := 100; major < 300; major++ {
		full := BrandList(major, BrandChrome, "1.2.3.4", true)
		short := BrandList(major, BrandChrome, "1", false)
		if len(full) != 3 || len(short) != 3 {
			t.Fatalf("%d: lengths %d %d", major, len(full), len(short))
		}
		gb, gv := GreaseBrand(major)
		for i := range full {
			// Both lists use the same order.
			if full[i].Brand != short[i].Brand {
				t.Fatalf("%d: orders differ: %v %v", major, full, short)
			}
			if full[i].Brand == gb && (full[i].Version != gv+".0.0.0" || short[i].Version != gv) {
				t.Fatalf("%d: GREASE versions %v %v", major, full[i], short[i])
			}
		}
		if !strings.HasPrefix(gb, "Not") || !strings.HasSuffix(gb, "Brand") || len(gb) != len("Not.A/Brand") {
			t.Fatalf("%d: GREASE brand %q", major, gb)
		}
		// A build without a product brand reports two entries.
		ch := BrandList(major, "", "1", false)
		if len(ch) != 2 || ch[(major+1)%2].Brand != "Chromium" || ch[major%2].Brand != gb {
			t.Fatalf("%d: chromium list %v", major, ch)
		}
	}
}

func TestBuildUserAgent(t *testing.T) {
	mac := Host{OS: OSMacOS, Arch: "arm64", OSVersion: "26.6.2"}
	ua, err := BuildUserAgent(mac, BrowserInfo{Version: "158.0.8127.108", Brand: BrandChrome})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"; ua.String != want {
		t.Errorf("ua %q", ua.String)
	}
	md := ua.Metadata
	if md.Platform != "macOS" || md.PlatformVersion != "26.6.2" || md.Architecture != "arm" || md.Bitness != "64" ||
		md.FullVersion != "158.0.8127.108" || md.Mobile || md.Wow64 || md.Model != "" || len(md.FormFactors) != 1 {
		t.Errorf("metadata %+v", md)
	}
	if md.FullVersionList[2] != (BrandVersion{BrandChrome, "158.0.8127.108"}) || md.Brands[2] != (BrandVersion{BrandChrome, "158"}) {
		t.Errorf("brands %v %v", md.Brands, md.FullVersionList)
	}

	lin, err := BuildUserAgent(Host{OS: OSLinux, Arch: "amd64", OSVersion: "6.8.0"}, BrowserInfo{Version: "140.0.7339.80", Brand: BrandChrome})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lin.String, "(X11; Linux x86_64)") || !strings.Contains(lin.String, "Chrome/140.0.0.0") ||
		lin.Metadata.Platform != "Linux" || lin.Metadata.Architecture != "x86" || lin.Metadata.Bitness != "64" {
		t.Errorf("linux %+v", lin)
	}
	// The reduced string names x86_64 Linux on ARM too; the hints carry the
	// real architecture.
	arm, _ := BuildUserAgent(Host{OS: OSLinux, Arch: "arm64"}, BrowserInfo{Version: "140.0.7339.80"})
	if !strings.Contains(arm.String, "Linux x86_64") || arm.Metadata.Architecture != "arm" || len(arm.Metadata.Brands) != 2 {
		t.Errorf("linux arm %+v", arm)
	}
	edge, _ := BuildUserAgent(mac, BrowserInfo{Version: "140.0.3485.54", ChromiumVersion: "140.0.7339.81", Brand: BrandEdge})
	if !strings.HasSuffix(edge.String, " Edg/140.0.0.0") {
		t.Errorf("edge %q", edge.String)
	}
	for _, b := range edge.Metadata.FullVersionList {
		if want := map[string]string{"Chromium": "140.0.7339.81", BrandEdge: "140.0.3485.54"}[b.Brand]; want != "" && b.Version != want {
			t.Errorf("edge full version of %s: %s, want %s", b.Brand, b.Version, want)
		}
	}
	if edge.Metadata.FullVersion != "140.0.3485.54" {
		t.Errorf("edge fullVersion %s", edge.Metadata.FullVersion)
	}
	for _, ua := range []UserAgent{ua, lin, arm, edge} {
		if !HeadlessFree(ua.String) || !HeadlessFree(SecCHUA(ua.Metadata.FullVersionList)) {
			t.Errorf("headless marker in %+v", ua)
		}
	}
}

func TestBuildUserAgentRefusesBadInput(t *testing.T) {
	host := Host{OS: OSMacOS, Arch: "arm64"}
	for _, b := range []BrowserInfo{
		{Version: ""}, {Version: "158"}, {Version: "158.0.8127"}, {Version: "x.0.0.0"}, {Version: "0.1.2.3"},
		{Version: "158.0.8127.108", Brand: "HeadlessChrome"},
		{Version: "140.0.3485.54", Brand: BrandEdge},
		{Version: "140.0.3485.54", ChromiumVersion: "139.0.7258.1", Brand: BrandEdge},
		{Version: "140.0.3485.54", ChromiumVersion: "140.0", Brand: BrandEdge},
		{Version: "158.0.8127.108", ChromiumVersion: "158.0.8127.1", Brand: BrandChrome},
	} {
		if _, err := BuildUserAgent(host, b); action.CodeOf(err) != CodeBrowserInfoInvalid {
			t.Errorf("%+v: %v", b, err)
		}
	}
	for _, os := range []string{"plan9", "freebsd", "openbsd"} {
		if _, err := BuildUserAgent(Host{OS: os, Arch: "amd64"}, BrowserInfo{Version: "158.0.8127.108"}); action.CodeOf(err) != CodeHostUnsupported {
			t.Errorf("%s: %v", os, err)
		}
	}
}

// The metadata is sent raw because the generated protocol types lack
// fullVersion; the field names must be the protocol's.
func TestUAMetadataWireNames(t *testing.T) {
	ua, _ := BuildUserAgent(Host{OS: OSMacOS, Arch: "arm64", OSVersion: "26.6.2"}, BrowserInfo{Version: "158.0.8127.108", Brand: BrandChrome})
	raw, _ := json.Marshal(uaOverride{UserAgent: ua.String, Metadata: &ua.Metadata})
	for _, k := range []string{`"userAgent"`, `"userAgentMetadata"`, `"brands"`, `"fullVersionList"`, `"fullVersion"`,
		`"platform"`, `"platformVersion"`, `"architecture"`, `"model"`, `"mobile"`, `"bitness"`, `"wow64"`, `"formFactors"`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("missing %s in %s", k, raw)
		}
	}
	if strings.Contains(string(raw), "acceptLanguage") || strings.Contains(string(raw), `"platform":"MacIntel"`) {
		t.Errorf("override must keep the browser's own language list and navigator.platform: %s", raw)
	}
}

func TestBrandForChannel(t *testing.T) {
	for ch, want := range map[string]string{"stable": BrandChrome, "beta": BrandChrome, "auto": BrandChrome,
		"cft": BrandChrome, "chromium": "", "edge": BrandEdge, "": BrandChrome} {
		if got := BrandForChannel(ch); got != want {
			t.Errorf("%q: %q", ch, got)
		}
	}
}

func TestBrowserInfoMajor(t *testing.T) {
	if (BrowserInfo{Version: "158.0.8127.108"}).Major() != 158 || (BrowserInfo{Version: "abc"}).Major() != 0 {
		t.Error("Major")
	}
}
