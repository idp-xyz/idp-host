package imagein

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

var knownReasons = map[string]bool{"type": true, "mismatch": true, "bytes": true, "pixels": true, "side": true, "memory": true, "malformed": true, "busy": true}

func fuzzLimits() Limits {
	return Limits{MaxBytes: 1 << 20, MaxPixels: 1_000_000, MaxSide: 4096, MaxDecodeBytes: 64 << 20, OutMaxPixels: 4096, MaxOutputBytes: 1 << 20}
}

func FuzzPrepare(f *testing.F) {
	q := quadrants(24, 16)
	exif := exifSeg(tiffOrientation(binary.LittleEndian, 6), "GPS")
	gray := image.NewGray(image.Rect(0, 0, 9, 7))
	nr := image.NewNRGBA64(image.Rect(0, 0, 9, 7))
	pm := image.NewPaletted(image.Rect(0, 0, 9, 7), color.Palette{color.Black, color.White})
	seeds := [][]byte{}
	var b bytes.Buffer
	for _, m := range []image.Image{q, gray, nr, pm} {
		b.Reset()
		png.Encode(&b, m)
		seeds = append(seeds, append([]byte{}, b.Bytes()...))
		b.Reset()
		jpeg.Encode(&b, m, nil)
		seeds = append(seeds, append([]byte{}, b.Bytes()...))
	}
	seeds = append(seeds, spliceJPEG(seeds[1], exif, seg(0xFE, []byte("c")), seg(0xED, []byte("iptc"))))
	seeds = append(seeds, splicePNG(seeds[0], chunk("tEXt", []byte("a\x00b")), chunk("eXIf", tiffOrientation(binary.BigEndian, 3))))
	seeds = append(seeds, progressiveDC(40, 30, 2, 2), pngSized(0, 5, 8, 2), jpegSized(10, 10, 4, false, 2, 1), append(append([]byte{}, seeds[1]...), "PKtrail"...))
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		lim := fuzzLimits()
		for _, typ := range []string{pngT, jpegT} {
			checkPrepare(t, typ, in, lim)
		}
	})
}

func checkPrepare(t *testing.T, typ string, in []byte, lim Limits) {
	before := recovered.Load()
	res, err := Prepare(context.Background(), typ, in, lim)
	if recovered.Load() != before {
		t.Fatal("the pipeline panicked and recovered")
	}
	if err != nil {
		var r *Refusal
		if !errors.As(err, &r) || !knownReasons[r.Reason] {
			t.Fatalf("bad error %T %v", err, err)
		}
		return
	}
	if res.W < 1 || res.H < 1 || int64(res.W)*int64(res.H) > lim.OutMaxPixels+int64(res.W+res.H) {
		t.Fatalf("size %dx%d over %d", res.W, res.H, lim.OutMaxPixels)
	}
	if res.Orientation < 1 || res.Orientation > 8 || int64(len(res.Data)) > lim.MaxOutputBytes {
		t.Fatalf("orientation %d, %d bytes", res.Orientation, len(res.Data))
	}
	switch res.MediaType {
	case pngT:
		m, err := png.Decode(bytes.NewReader(res.Data))
		if err != nil {
			t.Fatalf("output png does not decode: %v", err)
		}
		if m.Bounds().Dx() != res.W || m.Bounds().Dy() != res.H {
			t.Fatalf("bounds")
		}
		i, n := 8, 0
		for i < len(res.Data) {
			l := int(binary.BigEndian.Uint32(res.Data[i:]))
			switch string(res.Data[i+4 : i+8]) {
			case "IHDR", "IDAT", "IEND":
			default:
				t.Fatalf("chunk %s in output", res.Data[i+4:i+8])
			}
			i += 12 + l
			n++
		}
		if i != len(res.Data) {
			t.Fatal("bytes after IEND")
		}
	case jpegT:
		m, err := jpeg.Decode(bytes.NewReader(res.Data))
		if err != nil {
			t.Fatalf("output jpeg does not decode: %v", err)
		}
		if m.Bounds().Dx() != res.W || m.Bounds().Dy() != res.H {
			t.Fatalf("bounds")
		}
		ms := outMarkers(t, res.Data)
		if ms[len(ms)-1] != 0xD9 {
			t.Fatal("no EOI")
		}
		for _, mk := range ms {
			if mk == 0xFE || (mk >= 0xE1 && mk <= 0xEF) {
				t.Fatalf("marker %#x in output", mk)
			}
		}
		if bytes.LastIndex(res.Data, []byte{0xFF, 0xD9}) != len(res.Data)-2 {
			t.Fatal("bytes after EOI")
		}
	default:
		t.Fatalf("media type %q", res.MediaType)
	}
}

func FuzzOrientation(f *testing.F) {
	for _, o := range []uint16{1, 3, 6, 8, 9} {
		f.Add(tiffOrientation(binary.LittleEndian, o))
		f.Add(tiffOrientation(binary.BigEndian, o))
	}
	f.Add([]byte("II*\x00\x08\x00\x00\x00"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if o := parseOrientation(b); o < 1 || o > 8 {
			t.Fatalf("orientation %d", o)
		}
	})
}
