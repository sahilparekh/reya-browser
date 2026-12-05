package browser

import (
	"os"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/proc/fakechrome"
)

func TestMain(m *testing.M) {
	fakechrome.RunIfRequested()
	os.Exit(m.Run())
}
