package browser

import (
	"os"
	"testing"

	"github.com/reya-ai/reya-browser/internal/proc/fakechrome"
)

func TestMain(m *testing.M) {
	fakechrome.RunIfRequested()
	os.Exit(m.Run())
}
