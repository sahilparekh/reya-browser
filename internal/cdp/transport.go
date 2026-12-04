package cdp

// DefaultMaxMessage is the default upper bound on the size of one incoming
// message (256 MiB). Large screenshots and response bodies fit; anything bigger
// is treated as a broken peer.
const DefaultMaxMessage = 256 << 20

// Transport moves whole CDP messages between this client and a browser. A
// message is one JSON object, without any framing bytes.
//
// A Conn uses a Transport from exactly two goroutines: one that only calls
// ReadMessage and one that only calls WriteMessage. Close may be called from
// any goroutine, at any time, more than once; it must unblock a pending
// ReadMessage and WriteMessage.
//
// Implementations: the pipe transport (PipeTransport, for browsers we launch
// with --remote-debugging-pipe), the in-memory fake in package cdptest, and
// later a WebSocket transport for attaching to a browser the user started.
type Transport interface {
	// ReadMessage blocks until the next message arrives and returns it. The
	// returned slice belongs to the caller. It returns io.EOF when the peer
	// closed the stream cleanly, and ErrMessageTooLarge (possibly wrapped)
	// when a message exceeds the size limit.
	ReadMessage() ([]byte, error)

	// WriteMessage writes one message. It must not keep msg after it returns.
	WriteMessage(msg []byte) error

	// Close releases the transport. For the pipe transport, closing the pipes
	// makes a browser we launched exit.
	Close() error
}
