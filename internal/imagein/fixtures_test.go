package imagein

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

const (
	pngT  = "image/png"
	jpegT = "image/jpeg"
)

func mustPNG(t testing.TB, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func mustJPEG(t testing.TB, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// solid returns a w x h opaque image of one colour.
func solid(w, h int, c color.Color) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			m.Set(x, y, c)
		}
	}
	return m
}

var (
	cRed    = color.RGBA{220, 30, 30, 255}
	cGreen  = color.RGBA{30, 200, 30, 255}
	cBlue   = color.RGBA{30, 30, 220, 255}
	cYellow = color.RGBA{230, 220, 20, 255}
)

// quadrants: TL red, TR green, BL blue, BR yellow.
func quadrants(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			switch {
			case y < h/2 && x < w/2:
				m.SetRGBA(x, y, cRed)
			case y < h/2:
				m.SetRGBA(x, y, cGreen)
			case x < w/2:
				m.SetRGBA(x, y, cBlue)
			default:
				m.SetRGBA(x, y, cYellow)
			}
		}
	}
	return m
}

func noise(w, h int, seed int64) *image.RGBA {
	r := rand.New(rand.NewSource(seed))
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(m.Pix); i += 4 {
		m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256)), 255
	}
	return m
}

// seg builds a JPEG marker segment.
func seg(marker byte, payload []byte) []byte {
	out := []byte{0xFF, marker, 0, 0}
	binary.BigEndian.PutUint16(out[2:], uint16(len(payload)+2))
	return append(out, payload...)
}

// spliceJPEG inserts segments right after SOI.
func spliceJPEG(j []byte, segs ...[]byte) []byte {
	out := append([]byte{}, j[:2]...)
	for _, s := range segs {
		out = append(out, s...)
	}
	return append(out, j[2:]...)
}

// chunk builds a PNG chunk with a correct CRC.
func chunk(typ string, data []byte) []byte {
	out := make([]byte, 8, 12+len(data))
	binary.BigEndian.PutUint32(out, uint32(len(data)))
	copy(out[4:], typ)
	out = append(out, data...)
	c := crc32.NewIEEE()
	c.Write(out[4:])
	return binary.BigEndian.AppendUint32(out, c.Sum32())
}

// splicePNG inserts chunks right after IHDR.
func splicePNG(p []byte, chunks ...[]byte) []byte {
	const at = 8 + 25
	out := append([]byte{}, p[:at]...)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(out, p[at:]...)
}

// pngSized builds a structurally valid PNG whose header claims w x h but whose
// pixel data is a few bytes only (never decodable): for header-cap tests.
func pngSized(w, h uint32, depth, ct byte) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr, w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = depth, ct
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	out = append(out, chunk("IDAT", []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01})...)
	return append(out, chunk("IEND", nil)...)
}

// jpegSized builds a structurally valid baseline JPEG header-only file claiming
// w x h (decoding it fails or is far too large): for header-cap tests.
func jpegSized(w, h uint16, nComp int, progressive bool, hs, vs byte) []byte {
	sof := []byte{8, 0, 0, 0, 0, byte(nComp)}
	binary.BigEndian.PutUint16(sof[1:], h)
	binary.BigEndian.PutUint16(sof[3:], w)
	for i := 0; i < nComp; i++ {
		hv := byte(0x11)
		if i == 0 {
			hv = hs<<4 | vs
		}
		sof = append(sof, byte(i+1), hv, 0)
	}
	m := byte(0xC0)
	if progressive {
		m = 0xC2
	}
	out := []byte{0xFF, 0xD8}
	out = append(out, seg(m, sof)...)
	out = append(out, sosSeg(nComp)...)
	out = append(out, 0x12, 0x34)
	return append(out, 0xFF, 0xD9)
}

func sosSeg(nComp int) []byte {
	p := []byte{byte(nComp)}
	for i := 0; i < nComp; i++ {
		p = append(p, byte(i+1), 0)
	}
	p = append(p, 0, 63, 0)
	return seg(0xDA, p)
}

// progressiveDC builds a decodable progressive JPEG (SOF2) with one interleaved
// DC-first scan whose entropy data is all zero bits (every DC difference 0).
// The standard library has no progressive encoder; this is a minimal one.
func progressiveDC(w, h int, hs, vs byte) []byte {
	return progressiveDCWith(w, h, hs, vs, [3]byte{1, 2, 3})
}

// progressiveDCWith is progressiveDC with the component ids of the frame and segments (APPn, COM, ...) put right after SOI.
func progressiveDCWith(w, h int, hs, vs byte, ids [3]byte, pre ...[]byte) []byte {
	out := []byte{0xFF, 0xD8}
	for _, p := range pre {
		out = append(out, p...)
	}
	dqt := append([]byte{0}, bytes.Repeat([]byte{1}, 64)...)
	out = append(out, seg(0xDB, dqt)...)
	sof := []byte{8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), 3,
		ids[0], hs<<4 | vs, 0, ids[1], 0x11, 0, ids[2], 0x11, 0}
	out = append(out, seg(0xC2, sof)...)
	// one DC table: a single 1-bit code "0" for symbol 0 (difference size 0)
	dht := []byte{0x00, 1}
	dht = append(dht, make([]byte, 15)...)
	dht = append(dht, 0)
	out = append(out, seg(0xC4, dht)...)
	sos := []byte{3, ids[0], 0, ids[1], 0, ids[2], 0, 0, 0, 0}
	out = append(out, seg(0xDA, sos)...)
	mcusX := (w + 8*int(hs) - 1) / (8 * int(hs))
	mcusY := (h + 8*int(vs) - 1) / (8 * int(vs))
	blocks := mcusX * mcusY * (int(hs)*int(vs) + 2)
	out = append(out, make([]byte, (blocks+7)/8+1)...)
	return append(out, 0xFF, 0xD9)
}

// tiffOrientation builds a TIFF header + IFD0 with one orientation entry.
func tiffOrientation(order binary.ByteOrder, o uint16) []byte {
	b := make([]byte, 8+2+12+4)
	if order == binary.BigEndian {
		copy(b, "MM")
	} else {
		copy(b, "II")
	}
	order.PutUint16(b[2:], 42)
	order.PutUint32(b[4:], 8)
	order.PutUint16(b[8:], 1)
	order.PutUint16(b[10:], 0x0112)
	order.PutUint16(b[12:], 3)
	order.PutUint32(b[14:], 1)
	order.PutUint16(b[18:], o)
	return b
}

func exifSeg(tiff []byte, extra string) []byte {
	return seg(0xE1, append(append([]byte("Exif\x00\x00"), tiff...), extra...))
}

// outMarkers lists the JPEG markers before the first scan's data, in order.
func outMarkers(t testing.TB, b []byte) []byte {
	t.Helper()
	var ms []byte
	i := 2
	for i+2 <= len(b) {
		if b[i] != 0xFF {
			t.Fatalf("bad marker walk at %d", i)
		}
		m := b[i+1]
		ms = append(ms, m)
		if m == 0xD9 {
			return ms
		}
		if i+4 > len(b) {
			return ms
		}
		l := int(binary.BigEndian.Uint16(b[i+2:]))
		i += 2 + l
		if m == 0xDA {
			// skip entropy data
			for i+1 < len(b) {
				if b[i] == 0xFF && b[i+1] != 0 && !(b[i+1] >= 0xD0 && b[i+1] <= 0xD7) {
					break
				}
				i++
			}
		}
	}
	return ms
}

// outChunks lists PNG chunk types.
func outChunks(t testing.TB, b []byte) []string {
	t.Helper()
	var cs []string
	i := 8
	for i+8 <= len(b) {
		l := int(binary.BigEndian.Uint32(b[i:]))
		cs = append(cs, string(b[i+4:i+8]))
		i += 12 + l
	}
	return cs
}

func zlibWriter(w *bytes.Buffer) interface {
	Write([]byte) (int, error)
	Close() error
} {
	return zlib.NewWriter(w)
}

// softNoise is a gradient with a little noise: PNG-hostile, JPEG-friendly.
func softNoise(w, h int, seed int64) *image.RGBA {
	r := rand.New(rand.NewSource(seed))
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*m.Stride + 4*x
			m.Pix[o] = byte(x*200/w + r.Intn(24))
			m.Pix[o+1] = byte(y*200/h + r.Intn(24))
			m.Pix[o+2] = byte((x+y)*100/(w+h) + r.Intn(24))
			m.Pix[o+3] = 255
		}
	}
	return m
}
