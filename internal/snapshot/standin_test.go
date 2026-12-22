package snapshot

import "testing"

func TestEmptyClip(t *testing.T) {
	for v, want := range map[string]bool{
		"auto": false, "none": false, "": false, "circle(50%)": false,
		"rect(0px, 0px, 0px, 0px)": true, "rect(1px, 1px, 1px, 1px)": true, "rect(0px, 20px, 20px, 0px)": false,
		"rect(auto, auto, auto, auto)": false,
		"inset(50%)":                   true, "inset(100%)": true, "inset(10%)": false, "inset(0px)": false, "inset(0% 60% 0% 40%)": true,
		"inset(50% round 4px)": true,
	} {
		if got := emptyClip(v); got != want {
			t.Errorf("%q = %v", v, got)
		}
	}
}
