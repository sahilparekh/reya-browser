package session

import (
	"fmt"
	"regexp"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/stealth/proxy"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// Viewport is the browser window size.
type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Viewport bounds.
const (
	minWidth, maxWidth   = 320, 7680
	minHeight, maxHeight = 200, 4320
)

// Config describes a session to create.
type Config struct {
	// Name is the user-chosen name; empty means the generated id. Names are unique regardless
	// of case (they name download directories, and macOS file systems ignore case).
	Name string
	// Profile is a persistent profile's name; empty means a throwaway profile, deleted on close.
	Profile string
	// CreateProfile creates Profile when it does not exist yet.
	CreateProfile bool
	// Engine is "chrome" or "cloak"; empty means the profile's engine, else the default.
	Engine string
	// ForceEngine allows a profile to be opened by another engine than its own. Only a human
	// caller may set it (Create refuses anyone else with SESSION_CONFIG_INVALID): the
	// fingerprint changes. Forced switches are logged.
	ForceEngine bool
	// Headless runs without a window; nil means the default.
	Headless *bool
	// Viewport is the window size; nil means the default.
	Viewport *Viewport
	// DownloadDir is where downloads go. Empty means <downloads root>/<session name>; a given
	// directory must already exist inside the downloads root.
	DownloadDir string
	// Permissions is the permission policy (for example {"geolocation":"deny"}); it is stored
	// for the tab layer, which applies it.
	Permissions map[string]string
	// LeaseTTL is how long the lease lasts without a call; 0 means the manager's default. It is
	// capped at MaxLeaseTTL, and the creator is told.
	LeaseTTL time.Duration
	// IdleTimeout closes the session after this long without calls (when no live owner holds
	// it); 0 means the manager's default, negative means never.
	IdleTimeout time.Duration
	// Proxy is the upstream proxy: a URL whose credentials, if any, are <secret>NAME</secret>
	// placeholders; ProxyOff for none; empty for the profile's own proxy, else the configured
	// default. With a profile, a proxy given here (or ProxyOff) becomes the profile's own.
	Proxy string
	// ProxySecret names the secret holding the proxy's credentials (user:password, or a
	// basic_auth secret), for a proxy URL without placeholders.
	ProxySecret string
	// Input is the input mode (off, fast, careful); empty means the configured mode.
	Input string
	// Locale (BCP 47, such as de-DE) and Timezone (IANA, such as Europe/Berlin) place the
	// session's persona there; with a profile, its stored persona is moved and pinned.
	Locale   string
	Timezone string
}

// ProxyOff in Config.Proxy runs a session without a proxy.
const ProxyOff = "off"

var (
	secretNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	nameRE       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	idRE         = regexp.MustCompile(`^s_[a-z2-7]{6}$`)
)

// ValidateName checks a user-chosen session name. Names that look like generated ids are
// refused, so a name can never shadow another session's id.
func ValidateName(name string) error {
	// A Windows device name (CON, nul, COM1 ...) is refused on every OS: the session's download
	// folder is named after it.
	if !nameRE.MatchString(name) || idRE.MatchString(name) || winpath.IsDeviceName(name) {
		return action.New(CodeNameInvalid, fmt.Sprintf("%q is not a valid session name", clip(name, 80)),
			`Use 1-64 letters, digits, '_' or '-', starting with a letter or digit, and not of the form s_xxxxxx (for example "gh" or "checkout-2").`)
	}
	return nil
}

func (c Config) validate() error {
	if c.Name != "" {
		if err := ValidateName(c.Name); err != nil {
			return err
		}
	}
	switch c.Engine {
	case "", "chrome", "cloak":
	default:
		return configErr(fmt.Sprintf("unknown engine %q", c.Engine), `Use "chrome" or "cloak".`)
	}
	if v := c.Viewport; v != nil && (v.Width < minWidth || v.Width > maxWidth || v.Height < minHeight || v.Height > maxHeight) {
		return configErr(fmt.Sprintf("viewport %dx%d is out of range", v.Width, v.Height),
			fmt.Sprintf("Use a width of %d-%d and a height of %d-%d, for example 1440x900.", minWidth, maxWidth, minHeight, maxHeight))
	}
	if c.LeaseTTL < 0 {
		return configErr("the lease time must not be negative", "Omit it for the default (10 minutes).")
	}
	switch c.Input {
	case "", "off", "fast", "careful":
	default:
		return configErr(fmt.Sprintf("unknown input mode %q", clip(c.Input, 40)), `Use "off", "fast" or "careful".`)
	}
	switch {
	case c.Proxy == "" && c.ProxySecret != "":
		return action.ProxyInvalid("proxy_secret is given without a proxy")
	case c.Proxy == ProxyOff && c.ProxySecret != "":
		return action.ProxyInvalid("proxy_secret is given with the proxy off")
	case c.ProxySecret != "" && !secretNameRE.MatchString(c.ProxySecret):
		return action.ProxyInvalid("proxy_secret must be a secret's name, such as PROXY_LOGIN")
	case c.Proxy != "" && c.Proxy != ProxyOff:
		spec, err := proxy.ParseSpec(c.Proxy)
		if err != nil {
			return action.ProxyInvalid(err.Error())
		}
		if spec.HasCredentials() && c.ProxySecret != "" {
			return action.ProxyInvalid("the URL names its credentials with placeholders and proxy_secret names them too; give one")
		}
	}
	return nil
}

func configErr(msg, hint string) error { return action.New(CodeConfigInvalid, msg, hint) }

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
