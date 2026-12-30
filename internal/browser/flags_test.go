package browser

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/testpath"
)

var udd = testpath.Abs("/data/profiles/work/user-data")

// TestBuildFlagsExact (exact argv): representative hosts produce exactly the
// documented command line, in order.
func TestBuildFlagsExact(t *testing.T) {
	base := []string{
		"--remote-debugging-pipe",
		"--user-data-dir=" + udd,
		"--no-first-run",
		"--no-default-browser-check",
		"--hide-crash-restore-bubble",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=RenderDocument,CalculateNativeWinOcclusion",
	}
	bigShm := int64(2 << 30)
	cases := []struct {
		name string
		o    FlagOptions
		want []string
	}{
		{"macOS headful", FlagOptions{Host: HostInfo{GOOS: "darwin"}},
			append(slices.Clone(base), "--window-size=1280,900", "--use-mock-keychain", "--no-startup-window")},
		{"macOS headless", FlagOptions{Headless: true, Host: HostInfo{GOOS: "darwin"}},
			append(slices.Clone(base), "--headless=new", "--window-size=1280,900", "--use-mock-keychain")},
		{"macOS headful with geometry, real keychain",
			FlagOptions{Window: Size{1600, 1000}, Position: &Point{20, 40}, RealKeychain: true, Host: HostInfo{GOOS: "darwin"}},
			append(slices.Clone(base), "--window-size=1600,1000", "--window-position=20,40", "--no-startup-window")},
		{"linux headful user", FlagOptions{Host: HostInfo{GOOS: "linux", ShmBytes: bigShm}},
			append(slices.Clone(base), "--window-size=1280,900", "--password-store=basic")},
		{"linux headless position ignored", FlagOptions{Headless: true, Position: &Point{1, 2}, Host: HostInfo{GOOS: "linux", ShmBytes: bigShm}},
			append(slices.Clone(base), "--headless=new", "--window-size=1280,900", "--password-store=basic")},
		{"linux container: root + small shm", FlagOptions{Headless: true, Host: HostInfo{GOOS: "linux", Root: true, ShmBytes: 64 << 20}},
			append(slices.Clone(base), "--headless=new", "--window-size=1280,900", "--password-store=basic", "--no-sandbox", "--disable-dev-shm-usage")},
		{"linux no /dev/shm", FlagOptions{Host: HostInfo{GOOS: "linux"}},
			append(slices.Clone(base), "--window-size=1280,900", "--password-store=basic", "--disable-dev-shm-usage")},
		{"macOS root gets no --no-sandbox", FlagOptions{Headless: true, Host: HostInfo{GOOS: "darwin", Root: true}},
			append(slices.Clone(base), "--headless=new", "--window-size=1280,900", "--use-mock-keychain")},
		{"extra args appended, blink features merged",
			FlagOptions{Host: HostInfo{GOOS: "linux", ShmBytes: bigShm},
				ExtraArgs: []string{"--lang=de-DE", "--disable-blink-features=Foo,AutomationControlled", "--force-dark-mode",
					"--disable-features=Translate,RenderDocument", "--disable-features=MediaRouter"}},
			[]string{
				"--remote-debugging-pipe", "--user-data-dir=" + udd, "--no-first-run", "--no-default-browser-check",
				"--hide-crash-restore-bubble", "--disable-blink-features=AutomationControlled,Foo",
				"--disable-features=RenderDocument,CalculateNativeWinOcclusion,Translate,MediaRouter",
				"--window-size=1280,900", "--password-store=basic", "--lang=de-DE", "--force-dark-mode",
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.o.UserDataDir = udd
			f, err := BuildFlags(c.o)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.Args, c.want) {
				t.Fatalf("argv:\n got %q\nwant %q", f.Args, c.want)
			}
		})
	}
}

// TestBuildFlagsMatrix (matrix): for every OS × headless × root × /dev/shm size,
// the never-add switches are absent (except the host-managed ones exactly when the host needs
// them), required switches are present, and every switch appears once.
func TestBuildFlagsMatrix(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		for _, headless := range []bool{false, true} {
			for _, root := range []bool{false, true} {
				for _, shm := range []int64{0, 64 << 20, MinShmBytes, 8 << 30} {
					name := fmt.Sprintf("%s/headless=%v/root=%v/shm=%d", goos, headless, root, shm)
					f, err := BuildFlags(FlagOptions{UserDataDir: udd, Headless: headless, Host: HostInfo{GOOS: goos, Root: root, ShmBytes: shm}})
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					checkArgv(t, name, f, goos, headless, root, shm)
				}
			}
		}
	}
}

func checkArgv(t *testing.T, name string, f Flags, goos string, headless, root bool, shm int64) {
	t.Helper()
	has := func(a string) bool { return slices.Contains(f.Args, a) }
	for _, a := range f.Args {
		if r, bad := LookupFlag(a); bad && r.Kind != KindHostManaged && r.Kind != KindManaged {
			t.Errorf("%s: never-add switch %s present", name, a)
		}
	}
	for _, a := range []string{"--remote-debugging-pipe", "--user-data-dir=" + udd, "--no-first-run", "--no-default-browser-check",
		"--hide-crash-restore-bubble", "--disable-blink-features=AutomationControlled", "--window-size=1280,900"} {
		if !has(a) {
			t.Errorf("%s: required %s missing", name, a)
		}
	}
	for _, banned := range []string{"--enable-automation", "--disable-popup-blocking", "--remote-debugging-port", "--headless",
		"--disable-gpu", "--enable-unsafe-swiftshader", "--disable-extensions", "--remote-allow-origins=*"} {
		for _, a := range f.Args {
			if a == banned || strings.HasPrefix(a, banned+"=") && banned != "--headless" {
				t.Errorf("%s: %s present", name, a)
			}
		}
	}
	check := func(flag string, want bool) {
		if has(flag) != want {
			t.Errorf("%s: %s present=%v, want %v", name, flag, has(flag), want)
		}
	}
	linux := goos == "linux"
	check("--headless=new", headless)
	check("--no-sandbox", linux && root)
	check("--disable-dev-shm-usage", linux && shm < MinShmBytes)
	check("--no-startup-window", goos == "darwin" && !headless)
	check("--use-mock-keychain", goos == "darwin")
	check("--password-store=basic", linux)
	seen := map[string]bool{}
	for _, a := range f.Args {
		n, _, _ := splitSwitch(a)
		if seen[n] {
			t.Errorf("%s: switch %s repeated", name, n)
		}
		seen[n] = true
	}
	if len(f.Detectable) != len(f.Warnings) {
		t.Errorf("%s: detectable %v vs warnings %v", name, f.Detectable, f.Warnings)
	}
}

// TestExtraArgsValidator: a never-add switch in extra args is refused before launch
// unless allow_unsafe_args; managed switches are always refused; TLS bypass switches are refused
// outside test builds even with allow_unsafe_args.
func TestExtraArgsValidator(t *testing.T) {
	refusedUnlessUnsafe := []string{
		"--enable-automation", "-enable-automation", "--disable-popup-blocking", "--remote-debugging-port=9222",
		"--remote-allow-origins=*", "--disable-features=Foo,site-per-process", "--disable-features=isolateorigins",
		"--disable-features=ThirdPartyStoragePartitioning", "--use-gl=swiftshader", "--use-angle=swiftshader-webgl",
		"--disable-gpu", "--no-sandbox", "--disable-dev-shm-usage", "--user-agent=Mozilla/5.0", "--force-color-profile=srgb",
		"--enable-blink-features=AutomationControlled", "--disable-background-timer-throttling",
		"--disable-web-security", "--allow-running-insecure-content",
		"--unsafely-treat-insecure-origin-as-secure=http://app.test",
		"--disable-features=IsolateOrigins<Trial", "--disable-features=*site-per-process",
		"--disable-features=Foo,ThirdPartyStoragePartitioning:param/1",
	}
	for _, a := range refusedUnlessUnsafe {
		err := ValidateExtraArgs([]string{"--lang=en-US", a}, false)
		if action.CodeOf(err) != CodeArgForbidden {
			t.Errorf("%s: err %v, want %s", a, err, CodeArgForbidden)
		}
		if err := ValidateExtraArgs([]string{a}, true); err != nil {
			t.Errorf("%s with allow_unsafe_args: %v", a, err)
		}
	}
	for _, a := range []string{"--user-data-dir=/tmp/x", "--remote-debugging-pipe", "--headless", "--headless=old", "--no-startup-window"} {
		if err := ValidateExtraArgs([]string{a}, true); action.CodeOf(err) != CodeArgForbidden {
			t.Errorf("managed %s accepted with allow_unsafe_args: %v", a, err)
		}
	}
	for _, a := range []string{"--lang=de-DE", "--disable-features=Translate", "--use-gl=angle", "--enable-features=Foo",
		"--window-size=1400,900", "--proxy-server=http://127.0.0.1:8080", "--disable-blink-features=Foo"} {
		if err := ValidateExtraArgs([]string{a}, false); err != nil {
			t.Errorf("harmless %s refused: %v", a, err)
		}
	}
	for _, a := range []string{"https://example.com", "", "---x", "--"} {
		if err := ValidateExtraArgs([]string{a}, true); action.CodeOf(err) != CodeArgInvalid {
			t.Errorf("non-switch %q: %v", a, err)
		}
	}

	// BuildFlags applies the validator and reports accepted unsafe args as detectable.
	o := FlagOptions{UserDataDir: udd, Host: HostInfo{GOOS: "linux", ShmBytes: 1 << 40}, ExtraArgs: []string{"--enable-automation"}}
	if _, err := BuildFlags(o); action.CodeOf(err) != CodeArgForbidden {
		t.Fatalf("BuildFlags accepted --enable-automation: %v", err)
	}
	o.AllowUnsafeArgs = true
	f, err := BuildFlags(o)
	if err != nil {
		t.Fatal(err)
	}
	if f.Args[len(f.Args)-1] != "--enable-automation" || !slices.Contains(f.Detectable, "--enable-automation") || len(f.Warnings) == 0 {
		t.Fatalf("unsafe arg not reported: %+v", f)
	}
}

// TestTLSFlagsTestOnly: certificate-bypass switches work in test binaries
// (the fixture server needs them) and are refused in release builds, even with allow_unsafe_args.
func TestTLSFlagsTestOnly(t *testing.T) {
	tls := []string{"--ignore-certificate-errors-spki-list=AAAA", "--ignore-certificate-errors", "--allow-insecure-localhost"}
	for _, a := range tls {
		if err := ValidateExtraArgs([]string{a}, false); err != nil {
			t.Errorf("test build refused %s: %v", a, err)
		}
	}
	defer func(old func() bool) { testBuild = old }(testBuild)
	testBuild = func() bool { return false }
	for _, a := range tls {
		for _, unsafe := range []bool{false, true} {
			if err := ValidateExtraArgs([]string{a}, unsafe); action.CodeOf(err) != CodeArgForbidden {
				t.Errorf("release build accepted %s (allow_unsafe_args=%v): %v", a, unsafe, err)
			}
		}
	}
}

func TestBuildFlagsRejectsBadOptions(t *testing.T) {
	for _, o := range []FlagOptions{
		{UserDataDir: ""},
		{UserDataDir: "relative/dir"},
		{UserDataDir: udd, Window: Size{Width: 100}},
		{UserDataDir: udd, Window: Size{Width: -1, Height: -1}},
	} {
		o.Host = HostInfo{GOOS: "linux"}
		if _, err := BuildFlags(o); action.CodeOf(err) != CodeArgInvalid {
			t.Errorf("%+v: err %v", o, err)
		}
	}
}

func TestForbiddenFlagsCopy(t *testing.T) {
	a := ForbiddenFlags()
	a[0].Name = "changed"
	if ForbiddenFlags()[0].Name == "changed" {
		t.Fatal("ForbiddenFlags exposes the internal table")
	}
}

func TestDetectHost(t *testing.T) {
	h := DetectHost()
	if h.GOOS == "" {
		t.Fatal("GOOS empty")
	}
	if h.GOOS == "linux" && h.ShmBytes == 0 {
		t.Log("no /dev/shm on this host")
	}
}

// TestMergeListSwitches: repeated list switches collapse into one at the first place, values
// merged in order without duplicates; single switches and other args are left alone.
func TestMergeListSwitches(t *testing.T) {
	in := []string{"--a", "--disable-features=RenderDocument", "--enable-features=X", "--b=1",
		"--disable-features=Foo,RenderDocument", "--disable-blink-features=AutomationControlled", "--disable-features="}
	want := []string{"--a", "--disable-features=RenderDocument,Foo", "--enable-features=X", "--b=1",
		"--disable-blink-features=AutomationControlled"}
	if got := MergeListSwitches(in); !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	f, err := BuildFlags(FlagOptions{UserDataDir: udd, Host: HostInfo{GOOS: "darwin"}, Headless: true})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range MergeListSwitches(append(f.Args, "--disable-features=Other")) {
		if strings.HasPrefix(a, "--disable-features=") {
			n++
			if a != "--disable-features=RenderDocument,CalculateNativeWinOcclusion,Other" {
				t.Fatalf("merged switch %q", a)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d --disable-features switches", n)
	}
}

// A never-add switch is recognised in any case: Chrome lower-cases switch names on Windows, so
// another spelling must not get around the list.
func TestLookupFlagIgnoresCase(t *testing.T) {
	for _, a := range []string{"--enable-automation", "--Enable-Automation", "--ENABLE-AUTOMATION=1", "-Enable-Automation",
		"--Disable-Features=site-per-process", "--DISABLE-FEATURES=x,IsolateOrigins"} {
		if _, bad := LookupFlag(a); !bad {
			t.Errorf("%s is not recognised", a)
		}
		if err := ValidateExtraArgs([]string{a}, false); err == nil {
			t.Errorf("%s is accepted as an extra argument", a)
		}
	}
	if _, bad := LookupFlag("--Disable-Features=SomethingElse"); bad {
		t.Error("a value that is not listed is refused")
	}
}
