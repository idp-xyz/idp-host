package imagein

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
)

// Structure walk: a bounded, read-only pass over the container that runs
// BEFORE any decoding. It finds the dimensions and the variant (for the size
// caps and the memory estimate), records which metadata the input carried
// (for Result.Removed) and rejects anything out of shape. It never decodes
// entropy-coded or compressed data and never allocates in proportion to the
// input.

const (
	maxJPEGSegments = 512
	maxJPEGScans    = 64
	maxPNGChunks    = 16384
)

type info struct {
	format  string
	w, h    int
	removed map[string]bool
	exif    []byte // TIFF part of the FIRST APP1 Exif (JPEG only), a sub-slice of the input

	// JPEG
	progressive bool
	nComp       int
	hs, vs      [4]int
	jfif        bool

	// PNG
	depth, colorType, interlace byte
	trns                        bool
}

func (i *info) removedList() []string { return sortedUnique(i.removed) }

func walk(declared string, in []byte) (*info, error) {
	i := &info{removed: map[string]bool{}}
	var err error
	if declared == typePNG {
		i.format = "png"
		err = walkPNG(in, i)
	} else {
		i.format = "jpeg"
		err = walkJPEG(in, i)
	}
	if err != nil {
		return nil, refuse("malformed")
	}
	return i, nil
}

type walkErr struct{}

func (walkErr) Error() string { return "malformed" }

var errMalformed error = walkErr{}

// ---- JPEG ----

func walkJPEG(in []byte, o *info) error {
	n := int64(len(in))
	if n < 4 || in[0] != 0xFF || in[1] != 0xD8 {
		return errMalformed
	}
	pos := int64(2)
	segments, scans := 0, 0
	sawSOF := false
	for {
		// outside a scan every marker starts with FF; any number of FF fill bytes may precede it
		if pos >= n || in[pos] != 0xFF {
			return errMalformed
		}
		for pos < n && in[pos] == 0xFF {
			pos++
		}
		if pos >= n {
			return errMalformed
		}
		m := in[pos]
		pos++
		if m == 0xD9 { // EOI
			if !sawSOF || scans == 0 {
				return errMalformed
			}
			if pos < n {
				o.removed["trailing"] = true
			}
			return nil
		}
		// markers without a length that may not appear here: SOI, TEM, RSTn, 0x00
		if m == 0x00 || m == 0x01 || m == 0xD8 || (m >= 0xD0 && m <= 0xD7) {
			return errMalformed
		}
		segments++
		if segments > maxJPEGSegments {
			return errMalformed
		}
		if pos+2 > n {
			return errMalformed
		}
		l := int64(binary.BigEndian.Uint16(in[pos:]))
		if l < 2 || l > n-pos { // the length counts its own two bytes and must fit what remains
			return errMalformed
		}
		payload := in[pos+2 : pos+l]
		pos += l

		switch {
		case m == 0xC0 || m == 0xC1 || m == 0xC2:
			if sawSOF || scans > 0 { // exactly one SOF, before the first SOS
				return errMalformed
			}
			sawSOF = true
			if err := jpegSOF(payload, m == 0xC2, o); err != nil {
				return err
			}
		case unsupportedSOF(m):
			// lossless, hierarchical, arithmetic-coded and reserved SOFs
			return errMalformed
		case m == 0xDC: // DNL
			return errMalformed
		case m == 0xDA: // SOS
			if !sawSOF {
				return errMalformed
			}
			scans++
			if scans > maxJPEGScans {
				return errMalformed
			}
			if len(payload) < 4 || payload[0] < 1 || payload[0] > 4 || len(payload) != 4+2*int(payload[0]) {
				return errMalformed
			}
			// entropy-coded data: FF00 is a stuffed byte, FFD0..FFD7 are RSTn, FF FF is fill;
			// any other FFxx ends the scan
			for {
				k := bytes.IndexByte(in[pos:], 0xFF)
				if k < 0 {
					return errMalformed
				}
				pos += int64(k)
				if pos+1 >= n {
					return errMalformed
				}
				b := in[pos+1]
				if b == 0x00 || (b >= 0xD0 && b <= 0xD7) {
					pos += 2
					continue
				}
				if b == 0xFF {
					pos++
					continue
				}
				break
			}
		case m == 0xE0: // APP0
			if len(payload) >= 5 { // as Go's decoder: the LAST APP0 of 5 bytes or more decides whether the file is JFIF (processApp0Marker)
				o.jfif = bytes.HasPrefix(payload, []byte("JFIF\x00"))
			}
			if bytes.HasPrefix(payload, []byte("JFIF\x00")) {
				if len(payload) >= 14 && (payload[12] != 0 || payload[13] != 0) {
					o.removed["thumbnail"] = true
				}
			} else if bytes.HasPrefix(payload, []byte("JFXX\x00")) {
				o.removed["thumbnail"] = true
			}
		case m == 0xE1: // APP1
			if bytes.HasPrefix(payload, []byte("Exif\x00\x00")) {
				o.removed["exif"] = true
				if o.exif == nil {
					o.exif = payload[6:]
				}
			} else if bytes.HasPrefix(payload, []byte("http://ns.adobe.com/xap/1.0/\x00")) ||
				bytes.HasPrefix(payload, []byte("http://ns.adobe.com/xmp/extension/\x00")) {
				o.removed["xmp"] = true
			}
		case m == 0xE2: // APP2
			if bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")) {
				o.removed["icc"] = true
			} else if bytes.HasPrefix(payload, []byte("MPF\x00")) {
				o.removed["thumbnail"] = true // multi-picture: further images ride along
			}
		case m == 0xED: // APP13: Photoshop / IPTC
			o.removed["iptc"] = true
		case m == 0xFE: // COM
			o.removed["comment"] = true
		}
	}
}

func unsupportedSOF(m byte) bool {
	switch m {
	case 0xC3, 0xC5, 0xC6, 0xC7, 0xC8, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF:
		return true
	}
	return false
}

func jpegSOF(p []byte, progressive bool, o *info) error {
	if len(p) < 6 || p[0] != 8 { // precision must be 8
		return errMalformed
	}
	o.h = int(binary.BigEndian.Uint16(p[1:]))
	o.w = int(binary.BigEndian.Uint16(p[3:]))
	nc := int(p[5])
	if (nc != 1 && nc != 3 && nc != 4) || len(p) != 6+3*nc {
		return errMalformed
	}
	if o.w == 0 || o.h == 0 {
		return errMalformed
	}
	o.progressive, o.nComp = progressive, nc
	for c := 0; c < nc; c++ {
		hv := p[6+3*c+1]
		h, v := int(hv>>4), int(hv&15)
		if h < 1 || h > 4 || v < 1 || v > 4 {
			return errMalformed
		}
		o.hs[c], o.vs[c] = h, v
	}
	return nil
}

// ---- PNG ----

func walkPNG(in []byte, o *info) error {
	n := int64(len(in))
	if n < 8+25+12 || !bytes.HasPrefix(in, []byte("\x89PNG\r\n\x1a\n")) {
		return errMalformed
	}
	pos := int64(8)
	chunks := 0
	sawIDAT, sawPLTE := false, false
	for {
		if n-pos < 12 {
			return errMalformed
		}
		l := int64(binary.BigEndian.Uint32(in[pos:]))
		if l > 0x7fffffff || l+12 > n-pos { // computed in int64
			return errMalformed
		}
		chunks++
		if chunks > maxPNGChunks {
			return errMalformed
		}
		typ := in[pos+4 : pos+8]
		for _, c := range typ {
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
				return errMalformed
			}
		}
		data := in[pos+8 : pos+8+l]
		want := binary.BigEndian.Uint32(in[pos+8+l:])
		if crc32.ChecksumIEEE(in[pos+4:pos+8+l]) != want {
			return errMalformed
		}
		name := string(typ)
		if chunks == 1 {
			if name != "IHDR" || l != 13 {
				return errMalformed
			}
			if err := pngIHDR(data, o); err != nil {
				return err
			}
		} else if name == "IHDR" {
			return errMalformed
		}
		pos += 12 + l
		switch name {
		case "IDAT":
			sawIDAT = true
		case "PLTE":
			sawPLTE = true
		case "tRNS":
			o.trns = true
		case "tEXt", "zTXt":
			o.removed["text"] = true
		case "iTXt":
			o.removed["text"] = true
			if bytes.HasPrefix(data, []byte("XML:com.adobe.xmp\x00")) {
				o.removed["xmp"] = true
			}
		case "eXIf":
			o.removed["exif"] = true
		case "iCCP":
			o.removed["icc"] = true
		case "IEND":
			if l != 0 || !sawIDAT || (o.colorType == 3 && !sawPLTE) {
				return errMalformed
			}
			if pos < n {
				o.removed["trailing"] = true
			}
			return nil
		}
	}
}

func pngIHDR(d []byte, o *info) error {
	w := binary.BigEndian.Uint32(d)
	h := binary.BigEndian.Uint32(d[4:])
	if w == 0 || h == 0 || w > 0x7fffffff || h > 0x7fffffff {
		return errMalformed
	}
	depth, ct := d[8], d[9]
	ok := false
	switch ct {
	case 0:
		ok = depth == 1 || depth == 2 || depth == 4 || depth == 8 || depth == 16
	case 2, 4, 6:
		ok = depth == 8 || depth == 16
	case 3:
		ok = depth == 1 || depth == 2 || depth == 4 || depth == 8
	}
	if !ok || d[10] != 0 || d[11] != 0 || d[12] > 1 {
		return errMalformed
	}
	o.w, o.h = int(w), int(h)
	o.depth, o.colorType, o.interlace = depth, ct, d[12]
	return nil
}
