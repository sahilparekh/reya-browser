//go:build !(darwin || linux || windows)

package profile

func renameNoReplace(from, to string) error { return renameChecked(from, to) }
