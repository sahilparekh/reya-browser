//go:build !unix

package stealth

// oNoFollow is not available; LoadPersona checks with Lstat first.
const oNoFollow = 0

// oNonBlock keeps opening a FIFO from waiting for a writer.
const oNonBlock = 0
