package rrweb

import (
	"os"
	"strings"
	"testing"
)

func TestBundlesMatchTheirPublishedHashes(t *testing.T) {
	rec, err := RecordScript()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayScript(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayCSS(); err != nil {
		t.Fatal(err)
	}
	for _, p := range recordPatches {
		if strings.Contains(rec, p.old) || !strings.Contains(rec, p.new) {
			t.Errorf("patch for the %s not applied", p.why)
		}
	}
	for _, bad := range []string{"data-rr-is-password\",\"true\"", "document.body.appendChild", "sourceMappingURL=record"} {
		if strings.Contains(rec, bad) {
			t.Errorf("the record script still contains %q", bad)
		}
	}
	if !strings.HasPrefix(License(), "MIT License") {
		t.Error("LICENSE is not the MIT licence text")
	}
}

// The licences printed name every package the bundles include, from the files in dist/licenses.
func TestLicenseCoversTheBundledPackages(t *testing.T) {
	l := License()
	for _, want := range []string{"Andrey Sitnik <andrey@sitnik.es>", "Andrey Sitnik <andrey@sitnik.ru>", "Oleksii Raspopov",
		"Jason Miller", "David Khourshid", "Niklas von Hertzen", "Microsoft Corporation", "---- @xstate/fsm 1.6.5"} {
		if !strings.Contains(l, want) {
			t.Errorf("the licences lack %q", want)
		}
	}
	files, err := os.ReadDir("dist/licenses")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(bundled) {
		t.Errorf("%d licence files, %d packages listed", len(files), len(bundled))
	}
}

// The note beside the files names every hash the code checks.
func TestSourceNoteNamesTheHashes(t *testing.T) {
	b, err := os.ReadFile("dist/SOURCE")
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{recordSHA256, replaySHA256, cssSHA256, "rrweb " + Version} {
		if !strings.Contains(string(b), h) {
			t.Errorf("dist/SOURCE does not name %s", h)
		}
	}
}

func TestRecordScriptRunsNothingAtLoadThatTouchesThePage(t *testing.T) {
	rec, _ := RecordScript()
	// The UMD wrapper must take the CommonJS branch when exports and module are in scope, so the
	// bundle defines no global.
	if !strings.Contains(rec[:400], `"object" == typeof exports && "object" == typeof module`) {
		t.Error("the record bundle's wrapper changed; check how it is loaded")
	}
}
