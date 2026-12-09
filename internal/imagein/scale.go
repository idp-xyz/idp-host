package imagein

import (
	"image"
	"image/color"
)

// fitSize returns the target size: within maxPix pixels, aspect kept, never
// larger than the source, at least 1x1. Integer arithmetic only.
func fitSize(w, h int, maxPix int64) (int, int) {
	if int64(w)*int64(h) <= maxPix {
		return w, h
	}
	// largest tw with tw*tw*h/w <= maxPix, i.e. tw = isqrt(maxPix*w/h)
	tw := int(isqrt(maxPix * int64(w) / int64(h)))
	if tw < 1 {
		tw = 1
	}
	if tw > w {
		tw = w
	}
	th := int(int64(tw) * int64(h) / int64(w))
	if th < 1 {
		th = 1
	}
	for int64(tw)*int64(th) > maxPix && tw > 1 { // rounding guard
		tw--
		th = max(1, int(int64(tw)*int64(h)/int64(w)))
	}
	return tw, th
}

func isqrt(n int64) int64 {
	if n <= 0 {
		return 0
	}
	x := int64(1)
	for x*x <= n {
		x <<= 1
	}
	lo, hi := x>>1, x
	for lo < hi-1 {
		mid := (lo + hi) / 2
		if mid*mid <= n {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// onWhite composites an 8-bit colour with alpha a (0..255) onto white.
func onWhite(c, a uint32) uint8 {
	return uint8((c*a + 255*(255-a) + 127) / 255)
}

// to8 converts a 16-bit sample to 8 bits with rounding.
func to8(v uint32) uint32 { return (v*255 + 32767) / 65535 }

// scaleToCanvas averages the source into a tw x th opaque 8-bit RGB canvas
// (*image.RGBA with alpha 255): each source pixel is converted to 8 bits,
// composited on white by its alpha, and the integer box (area) average of the
// source pixels falling in a destination pixel is written there. Source
// columns and rows are partitioned by x*tw/W, so every destination pixel owns
// at least one source pixel when tw <= W and th <= H. No floating point.
func scaleToCanvas(src image.Image, tw, th int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	row := make([]uint8, 3*sw)
	acc := make([]uint64, 3*tw)
	colN := make([]uint64, tw)
	xmap := make([]int32, sw)
	for x := 0; x < sw; x++ {
		dx := int(int64(x) * int64(tw) / int64(sw))
		xmap[x] = int32(dx)
		colN[dx]++
	}
	curDy, rows := 0, uint64(0)
	flush := func(dy int) {
		o := dy * dst.Stride
		for dx := 0; dx < tw; dx++ {
			n := colN[dx] * rows
			half := n / 2
			dst.Pix[o+4*dx+0] = uint8((acc[3*dx+0] + half) / n)
			dst.Pix[o+4*dx+1] = uint8((acc[3*dx+1] + half) / n)
			dst.Pix[o+4*dx+2] = uint8((acc[3*dx+2] + half) / n)
			dst.Pix[o+4*dx+3] = 255
		}
		for i := range acc {
			acc[i] = 0
		}
		rows = 0
	}
	for y := 0; y < sh; y++ {
		dy := int(int64(y) * int64(th) / int64(sh))
		if dy != curDy {
			flush(curDy)
			curDy = dy
		}
		rgbRow(src, b.Min.X, b.Min.Y+y, sw, row)
		for x := 0; x < sw; x++ {
			d := 3 * int(xmap[x])
			acc[d] += uint64(row[3*x])
			acc[d+1] += uint64(row[3*x+1])
			acc[d+2] += uint64(row[3*x+2])
		}
		rows++
	}
	flush(curDy)
	return dst
}

// rgbRow fills out[0:3*n] with the 8-bit, white-composited RGB of the n pixels
// starting at (x0, y). Every decoded type has a fast path; anything else goes
// through the colour model.
func rgbRow(src image.Image, x0, y, n int, out []uint8) {
	switch m := src.(type) {
	case *image.YCbCr:
		for i := 0; i < n; i++ {
			yi := m.YOffset(x0+i, y)
			ci := m.COffset(x0+i, y)
			r, g, b := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
			out[3*i], out[3*i+1], out[3*i+2] = r, g, b
		}
	case *image.Gray:
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			v := m.Pix[o+i]
			out[3*i], out[3*i+1], out[3*i+2] = v, v, v
		}
	case *image.Gray16:
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			v := uint8(to8(uint32(m.Pix[o+2*i])<<8 | uint32(m.Pix[o+2*i+1])))
			out[3*i], out[3*i+1], out[3*i+2] = v, v, v
		}
	case *image.RGBA: // premultiplied: c + (255-a) is the composite on white
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			p := m.Pix[o+4*i : o+4*i+4]
			w := 255 - uint32(p[3])
			out[3*i] = uint8(min(255, uint32(p[0])+w))
			out[3*i+1] = uint8(min(255, uint32(p[1])+w))
			out[3*i+2] = uint8(min(255, uint32(p[2])+w))
		}
	case *image.NRGBA:
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			p := m.Pix[o+4*i : o+4*i+4]
			a := uint32(p[3])
			out[3*i] = onWhite(uint32(p[0]), a)
			out[3*i+1] = onWhite(uint32(p[1]), a)
			out[3*i+2] = onWhite(uint32(p[2]), a)
		}
	case *image.NRGBA64:
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			p := m.Pix[o+8*i : o+8*i+8]
			a := to8(uint32(p[6])<<8 | uint32(p[7]))
			out[3*i] = onWhite(to8(uint32(p[0])<<8|uint32(p[1])), a)
			out[3*i+1] = onWhite(to8(uint32(p[2])<<8|uint32(p[3])), a)
			out[3*i+2] = onWhite(to8(uint32(p[4])<<8|uint32(p[5])), a)
		}
	case *image.RGBA64: // premultiplied
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			p := m.Pix[o+8*i : o+8*i+8]
			a := to8(uint32(p[6])<<8 | uint32(p[7]))
			w := 255 - a
			out[3*i] = uint8(min(255, to8(uint32(p[0])<<8|uint32(p[1]))+w))
			out[3*i+1] = uint8(min(255, to8(uint32(p[2])<<8|uint32(p[3]))+w))
			out[3*i+2] = uint8(min(255, to8(uint32(p[4])<<8|uint32(p[5]))+w))
		}
	case *image.CMYK:
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			p := m.Pix[o+4*i : o+4*i+4]
			out[3*i], out[3*i+1], out[3*i+2] = color.CMYKToRGB(p[0], p[1], p[2], p[3])
		}
	case *image.Paletted:
		var lut [256][3]uint8
		for k, c := range m.Palette {
			if k > 255 {
				break
			}
			r, g, b, a := c.RGBA() // premultiplied 16-bit
			a8 := to8(a)
			w := 255 - a8
			lut[k] = [3]uint8{uint8(min(255, to8(r)+w)), uint8(min(255, to8(g)+w)), uint8(min(255, to8(b)+w))}
		}
		// an index beyond the palette reads as transparent: white
		for k := len(m.Palette); k < 256; k++ {
			lut[k] = [3]uint8{255, 255, 255}
		}
		o := m.PixOffset(x0, y)
		for i := 0; i < n; i++ {
			c := lut[m.Pix[o+i]]
			out[3*i], out[3*i+1], out[3*i+2] = c[0], c[1], c[2]
		}
	default:
		for i := 0; i < n; i++ {
			r, g, b, a := src.At(x0+i, y).RGBA()
			w := 255 - to8(a)
			out[3*i] = uint8(min(255, to8(r)+w))
			out[3*i+1] = uint8(min(255, to8(g)+w))
			out[3*i+2] = uint8(min(255, to8(b)+w))
		}
	}
}
