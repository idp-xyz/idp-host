package imagein

import (
	"encoding/binary"
	"image"
)

// parseOrientation reads the EXIF orientation from a TIFF block (the bytes
// after "Exif\0\0" of the first APP1 Exif). Only IFD0, at most 64 entries, no
// IFD chain; offsets are relative to the TIFF header and every read is checked
// against the length in int64. Only an entry with tag 0x0112, type SHORT and
// count 1 counts, and only the values 1..8. Anything else is 1.
func parseOrientation(t []byte) int {
	n := int64(len(t))
	if n < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(t[2:]) != 42 {
		return 1
	}
	off := int64(bo.Uint32(t[4:]))
	if off < 8 || off+2 > n {
		return 1
	}
	cnt := int64(bo.Uint16(t[off:]))
	if cnt > 64 || off+2+12*cnt > n {
		return 1
	}
	for i := int64(0); i < cnt; i++ {
		e := t[off+2+12*i : off+2+12*i+12]
		if bo.Uint16(e) != 0x0112 {
			continue
		}
		if bo.Uint16(e[2:]) != 3 || bo.Uint32(e[4:]) != 1 {
			return 1
		}
		if v := int(bo.Uint16(e[8:])); v >= 1 && v <= 8 {
			return v
		}
		return 1
	}
	return 1
}

// orient returns the canvas turned upright for EXIF orientation o (1..8).
// dest(x,y) is read from the source as listed below.
func orient(src *image.RGBA, o int) *image.RGBA {
	if o <= 1 || o > 8 {
		return src
	}
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch o {
			case 2: // mirror horizontally
				sx, sy = w-1-x, y
			case 3: // rotate 180
				sx, sy = w-1-x, h-1-y
			case 4: // mirror vertically
				sx, sy = x, h-1-y
			case 5: // transpose
				sx, sy = y, x
			case 6: // rotate 90 clockwise
				sx, sy = y, h-1-x
			case 7: // transverse
				sx, sy = w-1-y, h-1-x
			case 8: // rotate 90 counter-clockwise
				sx, sy = w-1-y, x
			}
			copy(dst.Pix[y*dst.Stride+4*x:y*dst.Stride+4*x+4], src.Pix[sy*src.Stride+4*sx:sy*src.Stride+4*sx+4])
		}
	}
	return dst
}
