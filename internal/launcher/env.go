package launcher

import (
	"slices"
	"strings"
)

// IsSecretEnv reports whether an environment variable holds one of our secrets: an API token,
// a key or a password given to reya-browser. A browser, or any other program we start, never
// needs one, and a page that finds a way to read its process environment must not find them.
func IsSecretEnv(name string) bool {
	n := strings.ToUpper(name)
	if !strings.HasPrefix(n, "REYA_BROWSER_") {
		return false
	}
	for _, w := range []string{"TOKEN", "SECRET", "KEY", "PASSWORD", "PASS"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// InheritedEnv is environ without the variables IsSecretEnv names: what a child process gets.
func InheritedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !IsSecretEnv(name) {
			out = append(out, kv)
		}
	}
	return out
}

// withoutEnv is environ without the variables named in names.
func withoutEnv(environ, names []string) []string {
	if len(names) == 0 {
		return environ
	}
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(names, name) {
			out = append(out, kv)
		}
	}
	return out
}
