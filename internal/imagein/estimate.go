package imagein

// Whole-pipeline memory estimate, computed from the structure walk BEFORE any
// decoding. It follows what Go's decoders actually allocate (GOROOT
// src/image/jpeg and src/image/png, go1.26):
//
// JPEG (image/jpeg/scan.go makeImg, processSOS; reader.go convertToRGB,
// applyBlack):
//   - 1 component: image.NewGray(8*mxx x 8*myy)  -> one plane.
//   - 3/4 components: image.NewYCbCr(8*h0*mxx x 8*v0*myy, ratio): a Y plane and
//     two chroma planes, each ceil(Yw/hRatio) x ceil(Yh/vRatio); a 4th
//     component adds blackPix = 8*h3*mxx x 8*v3*myy bytes.
//   - progressive (SOF2): processSOS allocates, per component of a scan,
//     make([]block, mxx*myy*h*v) where block is [64]int32: 256 bytes per
//     8x8 block, i.e. 4 bytes per sample.
//   - 3 components without a JFIF segment may be RGB (isRGB): convertToRGB
//     allocates a full image.RGBA (4 B/px); 4 components allocate a full
//     RGBA/CMYK (4 B/px) in applyBlack. We charge it whenever it can happen.
//
// PNG (image/png/reader.go readImagePass):
//   - one image of the whole size at its decoded model: Gray 1 B/px (bit depths
//     1-8; NRGBA 4 B/px when tRNS is present), Gray16 2, NRGBA (gray+alpha 8,
//     RGBA 8, RGB 8 with tRNS) 4, Paletted 1, NRGBA64/RGBA64 (16-bit with alpha
//     or RGB, and 16-bit gray with tRNS) 8.
//   - Adam7 (interlace 1): the full image is allocated first (allocateOnly) and
//     every pass additionally allocates its own image, whose sizes sum to about
//     one more full image: charged as 2x.
//   - cr and pr row buffers: 2 * (1 + ceil(bitsPerPixel*w/8)).
//
// Then the output stage (ours): a small RGBA canvas (4 B/px), a second one for
// the orientation, and the encoder's output buffer (up to 3 B/px raw, allocated about twice by growth), all on
// min(OutMaxPixels, w*h) pixels, plus a fixed slack for zlib/huffman state and
// small slices. The design asks for OutMaxPixels x 3; the canvas here is a
// *image.RGBA, and bytes.Buffer growth by doubling costs about twice the final
// size in total allocation, so 4 + 4 + 2*3 = 14 B/px are charged instead. The result is an upper
// bound of the bytes allocated by one Prepare (see
// TestTheEstimateIsAtLeastTheMeasuredAllocation).

const estimateSlack = 3 << 20 // zlib window and tables, huffman tables, bufio, walk map

// mulSat multiplies without overflowing int64 (saturating).
func mulSat(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > (1<<62)/b {
		return 1 << 62
	}
	return a * b
}

func addSat(a, b int64) int64 {
	if a+b < 0 || a+b > 1<<62 {
		return 1 << 62
	}
	return a + b
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

func (o *info) estimate(lim Limits) int64 {
	var total int64
	w, h := int64(o.w), int64(o.h)
	if o.format == "jpeg" {
		total = o.jpegDecodeBytes(w, h)
	} else {
		total = o.pngDecodeBytes(w, h)
	}
	outPix := min(lim.OutMaxPixels, mulSat(w, h))
	total = addSat(total, mulSat(outPix, 14))
	return addSat(total, estimateSlack)
}

func (o *info) jpegDecodeBytes(w, h int64) int64 {
	h0, v0 := int64(o.hs[0]), int64(o.vs[0])
	mxx := ceilDiv(w, 8*h0)
	myy := ceilDiv(h, 8*v0)
	yw, yh := mulSat(8*h0, mxx), mulSat(8*v0, myy)
	var planes int64
	if o.nComp == 1 {
		planes = mulSat(yw, yh)
	} else {
		hr, vr := h0/int64(o.hs[1]), v0/int64(o.vs[1])
		hr, vr = max(hr, 1), max(vr, 1)
		planes = mulSat(yw, yh)
		planes = addSat(planes, 2*mulSat(ceilDiv(yw, hr), ceilDiv(yh, vr)))
		if o.nComp == 4 {
			planes = addSat(planes, mulSat(mulSat(8*int64(o.hs[3]), mxx), mulSat(8*int64(o.vs[3]), myy)))
		}
	}
	total := planes
	if o.progressive {
		for c := 0; c < o.nComp; c++ {
			blocks := mulSat(mulSat(mxx, myy), int64(o.hs[c]*o.vs[c]))
			total = addSat(total, mulSat(blocks, 256))
		}
	}
	if o.nComp == 4 || (o.nComp == 3 && !o.jfif) {
		total = addSat(total, mulSat(mulSat(w, h), 4))
	}
	return total
}

func (o *info) pngDecodeBytes(w, h int64) int64 {
	var bpp, bitsPP int64
	switch o.colorType {
	case 0:
		if o.depth == 16 {
			bpp, bitsPP = 2, 16
			if o.trns {
				bpp = 8
			}
		} else {
			bpp, bitsPP = 1, int64(o.depth)
			if o.trns {
				bpp = 4
			}
		}
	case 2:
		bitsPP = 3 * int64(o.depth)
		bpp = 4
		if o.depth == 16 {
			bpp = 8
		}
	case 3:
		bpp, bitsPP = 1, int64(o.depth)
	case 4:
		bitsPP = 2 * int64(o.depth)
		bpp = 4
		if o.depth == 16 {
			bpp = 8
		}
	default: // 6
		bitsPP = 4 * int64(o.depth)
		bpp = 4
		if o.depth == 16 {
			bpp = 8
		}
	}
	img := mulSat(mulSat(w, h), bpp)
	total := img
	if o.interlace == 1 {
		total = addSat(total, img)
	}
	row := 1 + ceilDiv(mulSat(bitsPP, w), 8)
	return addSat(total, 2*row)
}

// estimateDecodeBytes is the exported-for-test estimate of Prepare's memory
// (after the walk) for one input.
func estimateDecodeBytes(declared string, in []byte, lim Limits) (int64, error) {
	o, err := walk(declared, in)
	if err != nil {
		return 0, err
	}
	return o.estimate(lim.withDefaults()), nil
}
