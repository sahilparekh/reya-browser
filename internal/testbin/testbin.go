// Package testbin tells whether the code runs inside a `go test` binary, without linking the
// testing package into the product: a test binary registers the testing flags (test.v and the
// rest) before any test or TestMain runs.
package testbin

import "flag"

// Running reports whether the process is a `go test` binary. It is false during package
// initialization even there: call it at run time.
func Running() bool { return flag.Lookup("test.v") != nil }
