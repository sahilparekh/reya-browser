package network

import (
	"bytes"
	"mime"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Bodies are masked and shown as UTF-8 text. A text body in another encoding that is not a
// superset of ASCII (UTF-16 above all, where every ASCII character is followed or preceded by a
// NUL byte) would hold a secret in a form the masker does not recognise, so it is decoded first,
// by its byte order mark or its declared charset. Text that cannot be decoded, or that still
// holds NUL bytes, is treated as binary: it is described, never shown.

// bodyContentType is the content type a response body is decoded by: the Content-Type header
// (which carries the charset), else the browser's MIME type.
func bodyContentType(e *Entry) string {
	if ct := headerValue(e.RespHeaders, "content-type"); ct != "" {
		return ct
	}
	return e.Mime
}

// textBody prepares a body for storing: it returns the body as UTF-8 and whether it is binary.
// raw says data are the bytes as they were sent (the browser handed them over base64-encoded);
// otherwise the browser already decoded the text. binary is the caller's verdict so far.
func textBody(data []byte, ct string, raw, binary bool) ([]byte, bool) {
	if raw {
		dec, ok, known := decodeCharset(data, ct)
		switch {
		case known && !ok:
			return data, true
		case known:
			data = dec
			binary = !(isTextMime(ct) && utf8.Valid(data))
		}
	}
	if !binary && bytes.IndexByte(data, 0) >= 0 {
		return data, true // not text in any encoding the masker reads
	}
	return data, binary
}

// decodeCharset decodes data by its byte order mark, else by the charset of ct. known is false
// when neither says anything this function decodes (the bytes are taken as they are); ok is
// false when they say an encoding the data does not decode in, or one that is not read here.
func decodeCharset(data []byte, ct string) (out []byte, ok, known bool) {
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE, 0, 0}), bytes.HasPrefix(data, []byte{0, 0, 0xFE, 0xFF}):
		return nil, false, true // UTF-32
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		return data[3:], true, true
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
		out, ok = decodeUTF16(data[2:], false)
		return out, ok, true
	case bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		out, ok = decodeUTF16(data[2:], true)
		return out, ok, true
	}
	_, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return nil, false, false
	}
	switch strings.ToLower(strings.TrimSpace(params["charset"])) {
	case "utf-16", "utf-16le", "ucs-2", "unicode", "csunicode", "iso-10646-ucs-2", "unicodefeff":
		// The WHATWG Encoding Standard reads "utf-16" without a byte order mark as little-endian.
		out, ok = decodeUTF16(data, false)
		return out, ok, true
	case "utf-16be", "unicodefffe":
		out, ok = decodeUTF16(data, true)
		return out, ok, true
	case "utf-32", "utf-32le", "utf-32be":
		return nil, false, true
	}
	return nil, false, false
}

// decodeUTF16 decodes UTF-16 to UTF-8; ok is false for an odd length or an unpaired surrogate.
func decodeUTF16(b []byte, bigEndian bool) ([]byte, bool) {
	if len(b)%2 != 0 {
		return nil, false
	}
	unit := func(i int) rune {
		if bigEndian {
			return rune(b[i])<<8 | rune(b[i+1])
		}
		return rune(b[i+1])<<8 | rune(b[i])
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i += 2 {
		r := unit(i)
		if utf16.IsSurrogate(r) {
			if i+3 >= len(b) {
				return nil, false
			}
			r = utf16.DecodeRune(r, unit(i+2))
			if r == utf8.RuneError {
				return nil, false
			}
			i += 2
		}
		out = utf8.AppendRune(out, r)
	}
	return out, true
}
