//go:build windows

package launcher

import "testing"

func TestWindowsPipeSwitch(t *testing.T) {
	if got := pipeSwitch(0x1a4, 12); got != "--remote-debugging-io-pipes=420,12" {
		t.Errorf("pipeSwitch = %q", got)
	}
}
