package testbin

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRunningInTestBinary(t *testing.T) {
	if !Running() || !testing.Testing() {
		t.Fatal("a test binary is not told apart")
	}
}

// The product's import graph does not contain the testing package.
func TestProductDoesNotLinkTesting(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/sahilparekh/reya-browser/cmd/reya-browser").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	for _, p := range strings.Fields(string(out)) {
		if p == "testing" {
			t.Fatal("cmd/reya-browser links the testing package")
		}
	}
}
