package live

import (
	"encoding/binary"
	"encoding/json"
	"math"
)

// The wire protocol of a live view, over one WebSocket.
//
// Server to client, binary: one frame.
//
//	byte 0      0x01
//	bytes 1-4   frame number, big-endian, increasing for the life of the screencast
//	bytes 5-6   n, the length of the metadata JSON
//	bytes 7..   metadata JSON (Meta)
//	then        JPEG bytes
//
// Server to client, text JSON objects with a "t" field: status, tabs, error.
//
// Client to server, text JSON objects with a "t" field: control (take, release, handback),
// mouse, key, text, nav. Input is refused unless the viewer holds control of a paused session.

// frameTag is the first byte of a binary frame message.
const frameTag = 0x01

// Meta describes one frame: what the image shows, in the page's CSS pixels.
type Meta struct {
	// DeviceWidth and DeviceHeight are the size of the page's viewport the image shows.
	DeviceWidth  float64 `json:"dw"`
	DeviceHeight float64 `json:"dh"`
	// PageScale is the page's pinch-zoom factor; OffsetTop the top offset in DIP.
	PageScale float64 `json:"psf"`
	OffsetTop float64 `json:"ot"`
	// ScrollX and ScrollY are the page's scroll position.
	ScrollX float64 `json:"sx"`
	ScrollY float64 `json:"sy"`
	// TS is when the frame was drawn, in Unix milliseconds.
	TS int64 `json:"ts"`
	// Tab is the tab the frame shows.
	Tab string `json:"tab"`
	// Still marks a frame taken as a screenshot rather than from the screencast.
	Still bool `json:"still,omitempty"`
}

// encodeFrame builds the binary message of a frame.
func encodeFrame(seq uint32, m Meta, jpeg []byte) []byte {
	mj, _ := json.Marshal(m)
	if len(mj) > math.MaxUint16 {
		mj = []byte("{}")
	}
	b := make([]byte, 0, 7+len(mj)+len(jpeg))
	b = append(b, frameTag)
	b = binary.BigEndian.AppendUint32(b, seq)
	b = binary.BigEndian.AppendUint16(b, uint16(len(mj)))
	b = append(b, mj...)
	return append(b, jpeg...)
}

// DecodeFrame splits a binary frame message into its number, metadata and JPEG bytes.
func DecodeFrame(b []byte) (seq uint32, m Meta, jpeg []byte, ok bool) {
	if len(b) < 7 || b[0] != frameTag {
		return 0, m, nil, false
	}
	seq = binary.BigEndian.Uint32(b[1:5])
	n := int(binary.BigEndian.Uint16(b[5:7]))
	if len(b) < 7+n || json.Unmarshal(b[7:7+n], &m) != nil {
		return 0, m, nil, false
	}
	return seq, m, b[7+n:], true
}

// inMsg is any message a client sends; t says which fields matter.
type inMsg struct {
	T string `json:"t"`
	// control: take, release, handback. nav: back, forward, reload.
	Action string `json:"action"`
	// mouse: down, up, move, wheel. key: down, up.
	E string `json:"e"`
	// mouse: position in the drawn image, 0..1, and the frame it was drawn from.
	NX     float64 `json:"nx"`
	NY     float64 `json:"ny"`
	Seq    uint32  `json:"seq"`
	Button string  `json:"button"`
	Clicks int64   `json:"clicks"`
	DX     float64 `json:"dx"`
	DY     float64 `json:"dy"`
	// mouse and key: the modifier bit field (Alt 1, Ctrl 2, Meta 4, Shift 8).
	Mods int64 `json:"mods"`
	// key: DOM key, code, key code, location, auto repeat, typed text. text: the text to insert.
	Key    string `json:"key"`
	Code   string `json:"code"`
	KC     int64  `json:"kc"`
	Loc    int64  `json:"loc"`
	Repeat bool   `json:"repeat"`
	Text   string `json:"text"`
}

// statusMsg tells a viewer the state of the session it watches.
type statusMsg struct {
	T string `json:"t"` // "status"
	// You is this viewer's id; Control is "you", "other" or "" (nobody has control).
	You     string `json:"you"`
	Control string `json:"control"`
	// Paused is the session's pause, or null.
	Paused any `json:"paused"`
	// Viewers counts the viewers of the session.
	Viewers int `json:"viewers"`
	// Tab is the tab this viewer watches; Hidden is set while the browser draws no frames.
	Tab    string `json:"tab"`
	Hidden bool   `json:"hidden"`
}

// TabInfo is one tab in a tabs message.
type TabInfo struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	Active bool   `json:"active"`
}

type tabsMsg struct {
	T    string    `json:"t"` // "tabs"
	Tabs []TabInfo `json:"tabs"`
}

type errorMsg struct {
	T       string `json:"t"` // "error"
	Code    string `json:"code"`
	Message string `json:"message"`
}
