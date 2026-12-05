package proc

import (
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

// TestPSFallbackLongArgv complements TestParsePSLongArgv against the real `ps -axww`: a fake whose argv is
// over 4 KB is listed in full and matched.
func TestPSFallbackLongArgv(t *testing.T) {
	dir := t.TempDir() + "/work"
	var extra []string
	for i := 0; i < 120; i++ {
		extra = append(extra, "--enable-features=PaddingFeatureNumber"+strings.Repeat("x", 10))
	}
	fc := fakechrome.Start(t, fakechrome.Options{Args: append(extra, "--user-data-dir="+dir)})
	procs, err := listPS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(p Process) bool { return p.PID == fc.PID })
	if i < 0 {
		t.Fatalf("fake %d not in ps output", fc.PID)
	}
	if len(procs[i].Cmdline) < 4096 {
		t.Fatalf("ps truncated the command line to %d bytes", len(procs[i].Cmdline))
	}
	if !NewDirMatcher(dir).Match(procs[i]) {
		t.Fatalf("long argv not matched: ...%s", procs[i].Cmdline[len(procs[i].Cmdline)-120:])
	}
	if p, err := psInfo(fc.PID); err != nil || p.Cmdline != procs[i].Cmdline {
		t.Fatalf("psInfo = %+v, %v", p, err)
	}
}

func TestParseProcargs2(t *testing.T) {
	var b []byte
	b = binary.NativeEndian.AppendUint32(b, 3)
	b = append(b, "/bin/chrome\x00\x00\x00\x00chrome\x00--a=b c\x00--user-data-dir=/x\x00HOME=/u\x00"...)
	args, ok := parseProcargs2(b)
	if !ok || !slices.Equal(args, []string{"chrome", "--a=b c", "--user-data-dir=/x"}) {
		t.Fatalf("got %q %v", args, ok)
	}
	if _, ok := parseProcargs2(b[:2]); ok {
		t.Fatal("short buffer accepted")
	}
}
