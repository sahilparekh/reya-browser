package network

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

func utf16Bytes(s string, big bool, bom bool) []byte {
	var out []byte
	var order binary.AppendByteOrder = binary.LittleEndian
	if big {
		order = binary.BigEndian
	}
	units := utf16.Encode([]rune(s))
	if bom {
		units = append([]uint16{0xFEFF}, units...)
	}
	for _, u := range units {
		out = order.AppendUint16(out, u)
	}
	return out
}

func TestTextBodyDecodesUTF16(t *testing.T) {
	const text = "welcome Rev1ew-Pass 🔑"
	for _, c := range []struct {
		name string
		data []byte
		ct   string
	}{
		{"charset le", utf16Bytes(text, false, false), "text/plain; charset=utf-16le"},
		{"charset utf-16", utf16Bytes(text, false, false), "text/plain; charset=UTF-16"},
		{"charset be", utf16Bytes(text, true, false), "text/plain; charset=utf-16be"},
		{"bom le", utf16Bytes(text, false, true), "text/plain"},
		{"bom be", utf16Bytes(text, true, true), "application/json"},
	} {
		got, bin := textBody(c.data, c.ct, true, false)
		if bin || string(got) != text {
			t.Errorf("%s: got %q binary=%v", c.name, got, bin)
		}
	}
}

func TestTextBodyRefusesWhatItCannotRead(t *testing.T) {
	for _, c := range []struct {
		name string
		data []byte
		ct   string
		raw  bool
	}{
		{"odd length", []byte{'a', 0, 'b'}, "text/plain; charset=utf-16le", true},
		{"unpaired surrogate", []byte{0x00, 0xD8, 'a', 0}, "text/plain; charset=utf-16le", true},
		{"utf-32", []byte{'a', 0, 0, 0}, "text/plain; charset=utf-32", true},
		{"undeclared utf-16", utf16Bytes("secret", false, false), "text/plain", true},
		{"nul in decoded text", []byte("a\x00b"), "application/json", false},
	} {
		if _, bin := textBody(c.data, c.ct, c.raw, false); !bin {
			t.Errorf("%s: shown as text", c.name)
		}
	}
	if got, bin := textBody([]byte("plain ascii"), "text/plain; charset=iso-8859-1", true, false); bin || string(got) != "plain ascii" {
		t.Errorf("an ASCII-compatible charset is taken as it is: %q %v", got, bin)
	}
}
