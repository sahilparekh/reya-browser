package launcher

import (
	"slices"
	"testing"
)

func TestInheritedEnvDropsSecrets(t *testing.T) {
	in := []string{"PATH=/bin", "HOME=/h", "REYA_BROWSER_HOME=/rb", "REYA_BROWSER_API_TOKEN=a",
		"REYA_BROWSER_SERVER_API_TOKEN=b", "REYA_BROWSER_OPERATOR_TOKEN=c", "REYA_BROWSER_VAULT_KEY=d",
		"reya_browser_server_operator_token=e", "REYA_BROWSER_SECRETS_SOURCE=host", "OTHER_TOKEN=f"}
	got := InheritedEnv(in)
	want := []string{"PATH=/bin", "HOME=/h", "REYA_BROWSER_HOME=/rb", "OTHER_TOKEN=f"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestWithoutEnv(t *testing.T) {
	in := []string{"PATH=/bin", "WAYLAND_DISPLAY=wayland-0", "DISPLAY=:0", "XAUTHORITY=/h/.Xauthority", "WAYLAND_DISPLAYX=keep"}
	got := withoutEnv(in, []string{"WAYLAND_DISPLAY", "DISPLAY", "XAUTHORITY"})
	if want := []string{"PATH=/bin", "WAYLAND_DISPLAYX=keep"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := withoutEnv(in, nil); !slices.Equal(got, in) {
		t.Errorf("no names: %v", got)
	}
}
