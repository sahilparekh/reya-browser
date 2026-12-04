package cdp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
)

// PipeTransport speaks CDP over the two pipes Chrome opens when started with
// --remote-debugging-pipe: Chrome reads commands from its file descriptor 3
// and writes replies and events to its file descriptor 4. Every message, in
// both directions, is a JSON object followed by a single NUL byte.
//
// The pipe is the default transport because it opens no TCP port that a page
// (or another local program) could find, and because Chrome sees end-of-file
// and exits when this process dies, so a crash cannot leave a browser behind.
type PipeTransport struct {
	r   io.ReadCloser
	w   io.WriteCloser
	br  *bufio.Reader
	max int

	// readBuf accumulates one message across buffer-sized fragments.
	// Only the reading goroutine touches it.
	readBuf []byte

	writeMu  sync.Mutex
	writeBuf []byte

	closeOnce sync.Once
	closeErr  error
}

// PipeOptions configures a PipeTransport.
type PipeOptions struct {
	// MaxMessage bounds the size of one incoming message in bytes.
	// Zero means DefaultMaxMessage.
	MaxMessage int
}

// NewPipeTransport returns a transport that reads the browser's messages from
// r (the parent's end of the pipe that becomes the child's fd 4) and writes
// messages for the browser to w (the parent's end of the pipe that becomes the
// child's fd 3). Close closes both.
func NewPipeTransport(r io.ReadCloser, w io.WriteCloser, opts PipeOptions) *PipeTransport {
	limit := opts.MaxMessage
	if limit <= 0 {
		limit = DefaultMaxMessage
	}
	return &PipeTransport{r: r, w: w, br: bufio.NewReaderSize(r, 64<<10), max: limit}
}

// keep the accumulation buffer if it stays at a reasonable size, so that a
// single huge message does not pin its memory for the life of the browser.
const keepBufCap = 1 << 20

// ReadMessage implements Transport. Empty frames (two NULs in a row, or a
// frame of whitespace) are skipped.
func (p *PipeTransport) ReadMessage() ([]byte, error) {
	for {
		msg, err := p.readFrame()
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(msg)) == 0 {
			continue
		}
		return msg, nil
	}
}

func (p *PipeTransport) readFrame() ([]byte, error) {
	buf := p.readBuf[:0]
	p.readBuf = nil
	keep := func() {
		if cap(buf) <= keepBufCap {
			p.readBuf = buf[:0]
		}
	}
	for {
		frag, err := p.br.ReadSlice(0)
		if len(buf)+len(frag) > p.max+1 { // +1 for the terminator
			keep()
			return nil, fmt.Errorf("%w: more than %d bytes", ErrMessageTooLarge, p.max)
		}
		buf = append(buf, frag...)
		switch {
		case err == nil:
			msg := buf[:len(buf)-1]
			if cap(buf) > keepBufCap {
				// Too big to keep for reuse: hand the buffer itself
				// over instead of copying it (no 2x peak).
				return msg, nil
			}
			// Copy out so the caller owns the message and the
			// accumulation buffer can be reused.
			keep()
			return bytes.Clone(msg), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			keep()
			if len(buf) > 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, io.EOF
		default:
			keep()
			return nil, err
		}
	}
}

// WriteMessage implements Transport. The message and its terminator go out in
// one Write call, so concurrent writers can never interleave inside a message.
func (p *PipeTransport) WriteMessage(msg []byte) error {
	if bytes.IndexByte(msg, 0) >= 0 {
		return errors.New("cdp: message contains a NUL byte")
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	buf := append(append(p.writeBuf[:0], msg...), 0)
	_, err := p.w.Write(buf)
	if cap(buf) <= keepBufCap {
		p.writeBuf = buf[:0]
	} else {
		p.writeBuf = nil
	}
	return err
}

// Close implements Transport. It closes both pipes once and returns the same
// result on every call.
func (p *PipeTransport) Close() error {
	p.closeOnce.Do(func() {
		p.closeErr = errors.Join(p.w.Close(), p.r.Close())
	})
	return p.closeErr
}
