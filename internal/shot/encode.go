package shot

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"

	"github.com/sahilparekh/reya-browser/internal/action"
	xdraw "golang.org/x/image/draw"
)

// fits reports whether a w×h image is within the size caps of o.
func fits(o Options, w, h int) bool {
	return (o.MaxWidth == 0 || w <= o.MaxWidth) && (o.MaxHeight == 0 || h <= o.MaxHeight)
}

// fitSize returns the largest size within the caps of o with the aspect
// ratio of w×h (never larger than w×h).
func fitSize(o Options, w, h int) (int, int) {
	s := 1.0
	if o.MaxWidth > 0 && w > o.MaxWidth {
		s = math.Min(s, float64(o.MaxWidth)/float64(w))
	}
	if o.MaxHeight > 0 && h > o.MaxHeight {
		s = math.Min(s, float64(o.MaxHeight)/float64(h))
	}
	if s >= 1 {
		return w, h
	}
	nw, nh := max(1, int(math.Floor(float64(w)*s))), max(1, int(math.Floor(float64(h)*s)))
	return nw, nh
}

// resize scales src to w×h with a Catmull-Rom filter (bilinear for very
// large images, where the better filter costs seconds).
func resize(src *image.RGBA, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	var k xdraw.Interpolator = xdraw.CatmullRom
	if src.Bounds().Dx()*src.Bounds().Dy() > 24<<20 {
		k = xdraw.ApproxBiLinear
	}
	k.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
	return dst
}

// minSide is the smallest side encodeWithin scales down to.
const minSide = 64

// encodeWithin encodes img as format, and when maxBytes is set and the
// result is larger: a PNG becomes a JPEG, a JPEG loses quality down to
// 40, then the image is scaled down by a quarter at a time. It returns
// the data, the format used, the image encoded and notes on what changed.
func encodeWithin(img *image.RGBA, format Format, quality, maxBytes int) ([]byte, Format, *image.RGBA, []string, error) {
	var notes []string
	data, err := encode(img, format, quality)
	if err != nil {
		return nil, "", nil, nil, err
	}
	if maxBytes <= 0 || len(data) <= maxBytes {
		return data, format, img, nil, nil
	}
	if format == PNG {
		format = JPEG
		notes = append(notes, "returned as JPEG: the PNG image was over the byte limit")
		quality = min(quality, DefaultQuality)
		if data, err = encode(img, format, quality); err != nil {
			return nil, "", nil, nil, err
		}
	}
	for quality > 40 && len(data) > maxBytes {
		quality = max(40, quality-20)
		if data, err = encode(img, format, quality); err != nil {
			return nil, "", nil, nil, err
		}
		notes = append(notes, fmt.Sprintf("JPEG quality lowered to %d to fit the byte limit", quality))
	}
	for len(data) > maxBytes {
		// Shrink by a quarter, keeping the aspect ratio; stop only once
		// the longer side is at the minimum (a wide, short image keeps
		// shrinking even when its short side is already small).
		w0, h0 := img.Bounds().Dx(), img.Bounds().Dy()
		if max(w0, h0) <= minSide {
			return nil, "", nil, nil, action.Wrap(ErrTooLarge, CodeFailed,
				fmt.Sprintf("the screenshot stays over %d bytes even at its smallest size", maxBytes),
				"Capture a smaller area (scope viewport or element) or allow more bytes.")
		}
		s := 0.75
		if long := float64(max(w0, h0)); long*s < minSide {
			s = minSide / long
		}
		w, h := max(1, int(float64(w0)*s)), max(1, int(float64(h0)*s))
		img = resize(img, w, h)
		if data, err = encode(img, format, quality); err != nil {
			return nil, "", nil, nil, err
		}
		notes = append(notes, fmt.Sprintf("scaled to %dx%d to fit the byte limit", w, h))
	}
	return data, format, img, notes, nil
}

func encode(img image.Image, format Format, quality int) ([]byte, error) {
	var buf bytes.Buffer
	var err error
	switch format {
	case PNG:
		err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img)
	case JPEG:
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	default:
		err = fmt.Errorf("shot: cannot encode %s", format)
	}
	if err != nil {
		return nil, captureFailed(err)
	}
	return buf.Bytes(), nil
}

// imageSize reads the pixel size from an encoded image's header.
func imageSize(b []byte, f Format) (int, int, bool) {
	switch f {
	case PNG:
		c, err := png.DecodeConfig(bytes.NewReader(b))
		return c.Width, c.Height, err == nil
	case JPEG:
		c, err := jpeg.DecodeConfig(bytes.NewReader(b))
		return c.Width, c.Height, err == nil
	case WebP:
		return webpSize(b)
	}
	return 0, 0, false
}

// webpSize reads the canvas size of a WebP file (VP8X, VP8 or VP8L).
func webpSize(b []byte) (int, int, bool) {
	w, h, ok := webpHeader(b)
	return w, h, ok && w > 0 && h > 0
}

func webpHeader(b []byte) (int, int, bool) {
	if len(b) < 30 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(b[12:16]) {
	case "VP8X":
		w := int(b[24]) | int(b[25])<<8 | int(b[26])<<16
		h := int(b[27]) | int(b[28])<<8 | int(b[29])<<16
		return w + 1, h + 1, true
	case "VP8 ":
		// Frame tag (3 bytes) and start code (3 bytes) precede the size.
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(b[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(b[28:30]) & 0x3fff)
		return w, h, true
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0, false
		}
		v := binary.LittleEndian.Uint32(b[21:25])
		return int(v&0x3fff) + 1, int(v>>14&0x3fff) + 1, true
	}
	return 0, 0, false
}
