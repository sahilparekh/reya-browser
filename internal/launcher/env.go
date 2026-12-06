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

// inheritedOwn lists the REYA_BROWSER_* variables a child process is given. There are none: a
// browser and a display server read no setting of ours, and what the service wants them to know
// it passes as arguments or adds to their environment itself (Options.Env). A name belongs here
// only if a program we start has to read it.
var inheritedOwn = []string{}

// InheritedEnv is what a child process gets of environ: everything but our own variables
// (REYA_BROWSER_*, in any case). Naming the secret ones (see IsSecretEnv) is not enough: any
// setting can be given through the environment, and several carry credentials under names that
// do not say so (a webhook address with its token, a proxy address with its login, a lookup
// address with its key). A page that finds a way to read its browser's environment must find
// none of them.
func InheritedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(name), "REYA_BROWSER_") && !slices.Contains(inheritedOwn, strings.ToUpper(name)) {
			continue
		}
		out = append(out, kv)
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
