//go:build !(darwin || linux)

package profile

func renameNoReplace(from, to string) error { return renameChecked(from, to) }
