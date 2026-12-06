package network

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"io"
	"strings"
)

// A page can compress a request body itself (a CompressionStream, or a library) before it sends
// it. Compressed bytes hold a secret in a form no masking recognises, so a body compressed in a
// format read here is decompressed before it is looked at or stored. One in any other format
// (Brotli, Zstandard, a format of the page's own) stays what it is: binary, described and never
// printed.

// maxInflated bounds what a compressed request body is decompressed to.
const maxInflated = 8 << 20

// Inflate decompresses a request body. gzip and zlib are told by their headers; raw deflate has
// none, and is tried only when contentEncoding says deflate. how names the format. ok is false
// when the body is in none of these formats, does not decompress whole and intact, or
// decompresses to more than limit bytes (limit <= 0 means a default).
func Inflate(data []byte, contentEncoding string, limit int64) (out []byte, how string, ok bool) {
	if limit <= 0 {
		limit = maxInflated
	}
	read := func(r io.Reader, err error) ([]byte, bool) {
		if err != nil {
			return nil, false
		}
		b, err := io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil || int64(len(b)) > limit || len(b) == 0 {
			return nil, false
		}
		return b, true
	}
	if len(data) >= 18 && data[0] == 0x1f && data[1] == 0x8b && data[2] == 8 {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if out, ok = read(zr, err); ok {
			return out, "gzip", true
		}
	}
	if len(data) >= 6 && data[0]&0x0f == 8 && (uint(data[0])<<8|uint(data[1]))%31 == 0 {
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if out, ok = read(zr, err); ok {
			return out, "deflate", true
		}
	}
	for _, enc := range strings.Split(contentEncoding, ",") {
		if strings.EqualFold(strings.TrimSpace(enc), "deflate") && len(data) > 0 {
			// The whole body must be one deflate stream: text that happens to start like one
			// stops early or fails.
			src := bytes.NewReader(data)
			if out, ok = read(flate.NewReader(src), nil); ok && src.Len() == 0 {
				return out, "deflate", true
			}
		}
	}
	return nil, "", false
}

// InflatesPast reports whether a request body is compressed in a format read here and
// decompresses to more than limit bytes (limit <= 0 means the default): such a body is looked
// at by nobody, so its caller treats it as holding anything.
func InflatesPast(data []byte, contentEncoding string, limit int64) bool {
	if limit <= 0 {
		limit = maxInflated
	}
	over := func(r io.Reader, err error) bool {
		if err != nil {
			return false
		}
		n, _ := io.Copy(io.Discard, io.LimitReader(r, limit+1))
		return n > limit
	}
	if len(data) >= 18 && data[0] == 0x1f && data[1] == 0x8b && data[2] == 8 {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if over(zr, err) {
			return true
		}
	}
	if len(data) >= 6 && data[0]&0x0f == 8 && (uint(data[0])<<8|uint(data[1]))%31 == 0 {
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if over(zr, err) {
			return true
		}
	}
	// Raw deflate has no header: any body may be one, named by Content-Encoding or not.
	return len(data) > 0 && over(flate.NewReader(bytes.NewReader(data)), nil)
}
