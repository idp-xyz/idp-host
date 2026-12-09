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
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countDecodes installs the stage hook and counts decode stages.
func countDecodes(t *testing.T) *int32 {
	t.Helper()
	var n int32
	hookStage = func(s string) {
		if s == "decode" {
			atomic.AddInt32(&n, 1)
		}
	}
	t.Cleanup(func() { hookStage = nil })
	return &n
}

func reason(t *testing.T, err error) string {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) {
		t.Fatalf("want *Refusal, got %T %v", err, err)
	}
	return r.Reason
}

// allowPanics is set by the one test that provokes panics on purpose.
var allowPanics bool

func prep(t *testing.T, declared string, in []byte, lim Limits) (Result, error) {
	t.Helper()
	before := recovered.Load()
	res, err := Prepare(context.Background(), declared, in, lim)
	if !allowPanics && recovered.Load() != before {
		t.Errorf("the pipeline panicked (and recovered) on a %s input", declared)
	}
	return res, err
}

func mustOK(t *testing.T, declared string, in []byte, lim Limits) Result {
	t.Helper()
	res, err := prep(t, declared, in, lim)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return res
}

func TestOnlyPNGAndJPEGAreAccepted(t *testing.T) {
	good := mustPNG(t, solid(4, 4, cRed))
	for _, typ := range []string{"image/svg+xml", "image/gif", "image/webp", "image/heic", "", "application/pdf", "IMAGE/PNG "} {
		_, err := prep(t, typ, good, DefaultLimits())
		if got := reason(t, err); got != "type" {
			t.Errorf("%q: reason %q, want type", typ, got)
		}
	}
	mustOK(t, pngT, good, DefaultLimits())
	mustOK(t, jpegT, mustJPEG(t, solid(8, 8, cRed)), DefaultLimits())
}

func TestMagicBytesMustMatchTheDeclaredType(t *testing.T) {
	p := mustPNG(t, solid(8, 8, cRed))
	j := mustJPEG(t, solid(8, 8, cRed))
	cases := []struct {
		name, typ string
		in        []byte
	}{
		{"png as jpeg", jpegT, p},
		{"jpeg as png", pngT, j},
		{"gif as png", pngT, []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		{"empty", pngT, nil},
		{"short", jpegT, []byte{0xFF}},
		{"svg as png", pngT, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")},
	}
	for _, c := range cases {
		_, err := prep(t, c.typ, c.in, DefaultLimits())
		if got := reason(t, err); got != "mismatch" {
			t.Errorf("%s: reason %q, want mismatch", c.name, got)
		}
	}
	// a JPEG with a ZIP appended: shown, trailing reported and dropped
	zip := append([]byte("PK\x03\x04"), bytes.Repeat([]byte("secret-zip-payload"), 5)...)
	res := mustOK(t, jpegT, append(append([]byte{}, j...), zip...), DefaultLimits())
	if !contains(res.Removed, "trailing") {
		t.Errorf("Removed %v lacks trailing", res.Removed)
	}
	if bytes.Contains(res.Data, []byte("PK\x03\x04")) || bytes.Contains(res.Data, []byte("secret-zip")) {
		t.Error("zip survived")
	}
	res = mustOK(t, pngT, append(append([]byte{}, p...), zip...), DefaultLimits())
	if !contains(res.Removed, "trailing") || bytes.Contains(res.Data, []byte("PK\x03\x04")) {
		t.Errorf("png trailing: %v", res.Removed)
	}
	// over MaxBytes
	lim := DefaultLimits()
	lim.MaxBytes = int64(len(p) - 1)
	_, err := prep(t, pngT, p, lim)
	if got := reason(t, err); got != "bytes" {
		t.Errorf("over MaxBytes: %q", got)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestHeaderDimensionsAboveTheCapsAreRefused(t *testing.T) {
	n := countDecodes(t)
	lim := DefaultLimits()
	cases := []struct {
		name, typ string
		in        []byte
		want      string
	}{
		{"png 6000x6000", pngT, pngSized(6000, 6000, 8, 6), "pixels"},
		{"png 30000x30000 side before pixels", pngT, pngSized(30000, 30000, 8, 6), "side"},
		{"png 9000x10 side", pngT, pngSized(9000, 10, 8, 2), "side"},
		{"jpeg 6000x6000", jpegT, jpegSized(6000, 6000, 3, false, 1, 1), "pixels"},
		{"jpeg 30000x30000", jpegT, jpegSized(30000, 30000, 3, false, 2, 2), "side"},
		{"jpeg 9000x20", jpegT, jpegSized(9000, 20, 1, false, 1, 1), "side"},
	}
	for _, c := range cases {
		_, err := prep(t, c.typ, c.in, lim)
		if got := reason(t, err); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if *n != 0 {
		t.Errorf("%d decodes happened", *n)
	}
}

func TestZeroOrMissingDimensionsFailClosed(t *testing.T) {
	n := countDecodes(t)
	cases := []struct {
		name, typ string
		in        []byte
	}{
		{"png 0 wide", pngT, pngSized(0, 10, 8, 2)},
		{"png 0 high", pngT, pngSized(10, 0, 8, 2)},
		{"jpeg 0 wide", jpegT, jpegSized(0, 10, 3, false, 1, 1)},
		{"jpeg 0 high", jpegT, jpegSized(10, 0, 3, false, 1, 1)},
		{"jpeg without SOF", jpegT, []byte{0xFF, 0xD8, 0xFF, 0xD9}},
		{"png without IHDR", pngT, append([]byte("\x89PNG\r\n\x1a\n"), chunk("IEND", nil)...)},
		{"png signature only", pngT, []byte("\x89PNG\r\n\x1a\n")},
	}
	for _, c := range cases {
		_, err := prep(t, c.typ, c.in, DefaultLimits())
		if got := reason(t, err); got != "malformed" {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if *n != 0 {
		t.Errorf("%d decodes", *n)
	}
}

func TestTruncatedImagesFailClosedAtEveryLength(t *testing.T) {
	for _, c := range []struct {
		typ string
		in  []byte
	}{
		{pngT, mustPNG(t, quadrants(8, 8))},
		{jpegT, mustJPEG(t, quadrants(8, 8))},
		{jpegT, spliceJPEG(mustJPEG(t, quadrants(8, 8)), exifSeg(tiffOrientation(binary.LittleEndian, 6), ""), seg(0xFE, []byte("hi")))},
	} {
		mustOK(t, c.typ, c.in, DefaultLimits())
		for n := 0; n < len(c.in); n++ {
			_, err := prep(t, c.typ, c.in[:n], DefaultLimits())
			if err == nil {
				t.Fatalf("%s prefix %d/%d accepted", c.typ, n, len(c.in))
			}
			reason(t, err)
		}
	}
}

func TestSegmentLengthsBeyondTheDataFailClosed(t *testing.T) {
	base := mustJPEG(t, solid(8, 8, cRed))
	for _, l := range []uint16{0, 1, 0x0100, 0xFFFF} {
		bad := append([]byte{}, base[:2]...)
		bad = append(bad, 0xFF, 0xFE, byte(l>>8), byte(l))
		bad = append(bad, base[2:]...)
		if l == 0x0100 {
			// make it long but still past the end
			bad = bad[:len(bad)-0]
		}
		_, err := prep(t, jpegT, bad, DefaultLimits())
		if l >= 2 && int(l) <= len(bad)-4+2 {
			continue // a length that happens to fit is a different test
		}
		if got := reason(t, err); got != "malformed" {
			t.Errorf("jpeg len %d: %q", l, got)
		}
	}
	// length exactly one more than remaining
	short := append(append([]byte{}, base[:2]...), 0xFF, 0xFE, 0x00, 0x0A, 'a', 'b')
	if _, err := prep(t, jpegT, short, DefaultLimits()); reason(t, err) != "malformed" {
		t.Error("short COM accepted")
	}
	// PNG chunk lengths
	p := mustPNG(t, solid(8, 8, cRed))
	for _, l := range []uint32{0xFFFFFFFF, 0x7FFFFFFF, 0x80000000, 1 << 20} {
		bad := append([]byte{}, p[:33]...)
		bad = binary.BigEndian.AppendUint32(bad, l)
		bad = append(bad, "tEXt"...)
		bad = append(bad, "abc"...)
		bad = append(bad, p[33:]...)
		_, err := prep(t, pngT, bad, DefaultLimits())
		if got := reason(t, err); got != "malformed" {
			t.Errorf("png len %#x: %q", l, got)
		}
	}
}

func TestHugeCountsOfChunksSegmentsOrScansAreRefusedQuickly(t *testing.T) {
	n := countDecodes(t)
	base := mustJPEG(t, solid(8, 8, cRed))
	// 65 SOS
	many := append([]byte{}, base[:len(base)-2]...)
	for i := 0; i < 64; i++ {
		many = append(many, sosSeg(1)...)
		many = append(many, 0x12, 0x34)
	}
	many = append(many, 0xFF, 0xD9)
	// 513 segments
	var segs [][]byte
	for i := 0; i < 513; i++ {
		segs = append(segs, seg(0xFE, []byte("x")))
	}
	manySegs := spliceJPEG(base, segs...)
	// 16385 chunks
	p := mustPNG(t, solid(8, 8, cRed))
	var chunks [][]byte
	for i := 0; i < 16385; i++ {
		chunks = append(chunks, chunk("teXt", nil))
	}
	manyChunks := splicePNG(p, chunks...)
	for _, c := range []struct {
		name, typ string
		in        []byte
	}{{"65 SOS", jpegT, many}, {"513 segments", jpegT, manySegs}, {"16385 chunks", pngT, manyChunks}} {
		start := time.Now()
		_, err := prep(t, c.typ, c.in, DefaultLimits())
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("%s took %v", c.name, d)
		}
		if got := reason(t, err); got != "malformed" {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if *n != 0 {
		t.Errorf("%d decodes", *n)
	}
	// the caps themselves are inclusive: 64 SOS-free segments below the cap pass the walk
	ok := spliceJPEG(base, segs[:100]...)
	mustOK(t, jpegT, ok, DefaultLimits())
}

func TestTheMemoryEstimateRefusesBeforeDecoding(t *testing.T) {
	n := countDecodes(t)
	lim := DefaultLimits()
	lim.MaxDecodeBytes = 1 << 20
	prog := progressiveDC(1500, 1000, 1, 1) // progressive 4:4:4
	img16 := image.NewNRGBA64(image.Rect(0, 0, 600, 600))
	p16 := mustPNG(t, img16)
	for _, c := range []struct {
		name, typ string
		in        []byte
	}{{"progressive 4:4:4", jpegT, prog}, {"16-bit RGBA png", pngT, p16}} {
		_, err := prep(t, c.typ, c.in, lim)
		if got := reason(t, err); got != "memory" {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if *n != 0 {
		t.Errorf("%d decodes", *n)
	}
	// the same inputs pass under the default limit (and the progressive one decodes)
	mustOK(t, jpegT, prog, DefaultLimits())
	mustOK(t, pngT, p16, DefaultLimits())
}

// Method: the highest heap-objects size sampled during a whole Prepare call, with the input already in memory and a GC before (peakLiveHeap); the
// estimate must be at least that. (TotalAlloc, the cumulative allocation, is not used: it counts garbage that was never live together.)
//
// bypassJPEG makes the file the Go decoder takes for RGB although it has a JFIF segment: a JFIF APP0, then another APP0 of 5 bytes ("XXXXX", which
// is the one that decides), then the component ids R, G, B (in the frame and in the scan). convertToRGB then allocates a whole RGBA image.
func bypassJPEG(t testing.TB, j []byte) []byte {
	t.Helper()
	out := spliceJPEG(j, seg(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")), seg(0xE0, []byte("XXXXX")))
	ids := [3]byte{'R', 'G', 'B'}
	for i := 2; i+4 < len(out); {
		if out[i] != 0xFF {
			t.Fatal("bad marker walk")
		}
		m, l := out[i+1], int(out[i+2])<<8|int(out[i+3])
		switch m {
		case 0xC0: // precision, height, width, n, then (id, sampling, table) per component
			for c := 0; c < 3; c++ {
				out[i+4+6+3*c] = ids[c]
			}
		case 0xDA: // n, then (id, tables) per component
			for c := 0; c < 3; c++ {
				out[i+4+1+2*c] = ids[c]
			}
			return out
		}
		i += 2 + l
	}
	t.Fatal("no scan")
	return nil
}

// peakLiveHeap runs f and returns the highest heap-objects size sampled while it ran, above what was there before. The collector is made eager
// (GOGC 10) so that what is sampled is close to what is live and not what is waiting for a cycle.
func peakLiveHeap(f func()) int64 {
	old := debug.SetGCPercent(10)
	defer debug.SetGCPercent(old)
	runtime.GC()
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	base := s[0].Value.Uint64()
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		g := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		for {
			metrics.Read(g)
			if v := g[0].Value.Uint64(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	if p := peak.Load(); p > base {
		return int64(p - base)
	}
	return 0
}

func TestTheEstimateIsAtLeastTheMeasuredAllocation(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector inflates allocation")
	}
	rgbaJPEGNoJFIF := func() []byte { // 3-component JPEG whose first component is not JFIF-tagged: Go writes no APP0 at all
		return mustJPEG(t, noise(700, 500, 3))
	}
	gray := image.NewGray(image.Rect(0, 0, 900, 700))
	for i := range gray.Pix {
		gray.Pix[i] = byte(i * 7)
	}
	paletted := image.NewPaletted(image.Rect(0, 0, 800, 800), color.Palette{color.White, color.Black, cRed, cBlue})
	for i := range paletted.Pix {
		paletted.Pix[i] = byte(i % 4)
	}
	nr64 := image.NewNRGBA64(image.Rect(0, 0, 700, 600))
	for i := range nr64.Pix {
		nr64.Pix[i] = byte(i * 31)
	}
	cases := []struct {
		name, typ string
		in        []byte
	}{
		{"jpeg 4:2:0 700x500", jpegT, rgbaJPEGNoJFIF()},
		// a JFIF APP0 followed by another APP0 of 5 or more bytes: Go's decoder lets the LAST one decide, so the file is not JFIF, and the component
		// ids R, G, B make it RGB: convertToRGB allocates a whole RGBA image
		{"jpeg progressive 4:4:4 3800x2950, two APP0, RGB ids", jpegT, progressiveDCWith(3800, 2950, 1, 1, [3]byte{'R', 'G', 'B'},
			seg(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")), seg(0xE0, []byte("XXXXX")))},
		{"jpeg baseline 4:2:0 25 MP", jpegT, mustJPEG(t, softNoise(5000, 5000, 9))},
		{"jpeg baseline 4:2:0 25 MP, bypassing JFIF (RGB conversion)", jpegT, bypassJPEG(t, mustJPEG(t, softNoise(5000, 5000, 9)))},
		{"jpeg baseline 4:2:0 25 MP, JFIF", jpegT, spliceJPEG(mustJPEG(t, softNoise(5000, 5000, 9)), seg(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")))},
		{"jpeg gray 900x700", jpegT, mustJPEG(t, gray)},
		{"jpeg progressive 4:4:4 1200x900", jpegT, progressiveDC(1200, 900, 1, 1)},
		{"jpeg progressive 4:2:0 1200x900", jpegT, progressiveDC(1200, 900, 2, 2)},
		{"png nrgba 700x700", pngT, mustPNG(t, noise(700, 700, 5))},
		{"png gray 900x700", pngT, mustPNG(t, gray)},
		{"png paletted 800x800", pngT, mustPNG(t, paletted)},
		{"png nrgba64 700x600", pngT, mustPNG(t, nr64)},
		{"png noise 1500x1300 (PNG too big, JPEG fallback)", pngT, mustPNG(t, softNoise(1500, 1300, 6))},
		{"jpeg noise 1500x1300", jpegT, mustJPEG(t, softNoise(1500, 1300, 7))},
		{"png noise 2400x1800 (downscaled)", pngT, mustPNG(t, softNoise(2400, 1800, 8))},
	}
	for _, c := range cases {
		lim := DefaultLimits()
		lim.MaxBytes = 32 << 20
		lim.MaxDecodeBytes, lim.MaxPixels = 1<<30, 30_000_000 // the estimate is what is judged here, not the cap
		est, err := estimateDecodeBytes(c.typ, c.in, lim)
		if err != nil {
			t.Fatalf("%s: estimate: %v", c.name, err)
		}
		var perr error
		got := peakLiveHeap(func() { _, perr = prep(t, c.typ, c.in, lim) })
		if perr != nil {
			t.Fatalf("%s: %v", c.name, perr)
		}
		t.Logf("%-34s estimate %9d  measured %9d  ratio %.2f", c.name, est, got, float64(est)/float64(got))
		if est < got {
			t.Errorf("%s: estimate %d < measured %d", c.name, est, got)
		}
	}
}

func TestGPSAndAuthorsAreGoneFromTheOutput(t *testing.T) {
	secrets := []string{"GPSLatitude-SECRET", "Author-SECRET-Name", "IPTC-SECRET", "COMMENT-SECRET", "JFXX-THUMB-SECRET", "ICC-SECRET", "xmp-SECRET"}
	exif := exifSeg(tiffOrientation(binary.LittleEndian, 1), "GPSLatitude-SECRET")
	xmp := seg(0xE1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta><dc:creator>Author-SECRET-Name</dc:creator></x:xmpmeta>"))
	iptc := seg(0xED, []byte("Photoshop 3.0\x008BIM\x04\x04IPTC-SECRET"))
	com := seg(0xFE, []byte("COMMENT-SECRET"))
	jfxx := seg(0xE0, []byte("JFXX\x00\x10JFXX-THUMB-SECRET"))
	icc := seg(0xE2, []byte("ICC_PROFILE\x00\x01\x01ICC-SECRET"))
	j := spliceJPEG(mustJPEG(t, quadrants(32, 32)), exif, xmp, iptc, com, jfxx, icc)
	j = append(j, "trailing-xmp-SECRET"...)
	res := mustOK(t, jpegT, j, DefaultLimits())
	for _, s := range secrets {
		if bytes.Contains(res.Data, []byte(s)) {
			t.Errorf("jpeg output still holds %q", s)
		}
	}
	want := []string{"comment", "exif", "icc", "iptc", "thumbnail", "trailing", "xmp"}
	if !equalStrings(res.Removed, want) {
		t.Errorf("jpeg Removed %v, want %v", res.Removed, want)
	}

	p := splicePNG(mustPNG(t, quadrants(32, 32)),
		chunk("tEXt", []byte("Author\x00Author-SECRET-Name")),
		chunk("zTXt", []byte("Comment\x00\x00\x78\x9c\x03\x00\x00\x00\x00\x01")),
		chunk("iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00<x:xmpmeta>xmp-SECRET</x:xmpmeta>")),
		chunk("eXIf", append(tiffOrientation(binary.BigEndian, 1), "GPSLatitude-SECRET"...)),
		chunk("iCCP", []byte("icc\x00\x00\x78\x9c\x03\x00\x00\x00\x00\x01")),
	)
	res = mustOK(t, pngT, p, DefaultLimits())
	for _, s := range secrets {
		if bytes.Contains(res.Data, []byte(s)) {
			t.Errorf("png output still holds %q", s)
		}
	}
	want = []string{"exif", "icc", "text", "xmp"}
	if !equalStrings(res.Removed, want) {
		t.Errorf("png Removed %v, want %v", res.Removed, want)
	}
	for _, c := range outChunks(t, res.Data) {
		switch c {
		case "IHDR", "IDAT", "IEND":
		default:
			t.Errorf("png output chunk %s", c)
		}
	}
	if !sort.StringsAreSorted(res.Removed) {
		t.Error("Removed not sorted")
	}
}

func equalStrings(a, b []string) bool {
	return strings.Join(a, ",") == strings.Join(b, ",")
}

func rgbAt(t *testing.T, m image.Image, x, y int) (r, g, b uint8) {
	t.Helper()
	cr, cg, cb, ca := m.At(x, y).RGBA()
	if ca != 0xffff {
		t.Fatalf("pixel %d,%d not opaque", x, y)
	}
	return uint8(cr >> 8), uint8(cg >> 8), uint8(cb >> 8)
}

func TestTransparentPixelsDoNotKeepTheirHiddenColour(t *testing.T) {
	// NRGBA: transparent pixels carry red; the left half is opaque blue
	nr := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			if x < 8 {
				nr.SetNRGBA(x, y, color.NRGBA{0, 0, 255, 255})
			} else {
				nr.SetNRGBA(x, y, color.NRGBA{255, 0, 0, 0})
			}
		}
	}
	res := mustOK(t, pngT, mustPNG(t, nr), DefaultLimits())
	out, err := png.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b := rgbAt(t, out, 12, 8); r != 255 || g != 255 || b != 255 {
		t.Errorf("transparent pixel came out %d,%d,%d", r, g, b)
	}
	if r, g, b := rgbAt(t, out, 3, 8); r != 0 || g != 0 || b != 255 {
		t.Errorf("opaque pixel came out %d,%d,%d", r, g, b)
	}
	// half-transparent black over white is mid grey
	half := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < len(half.Pix); i += 4 {
		half.Pix[i+3] = 128
	}
	out2, _ := png.Decode(bytes.NewReader(mustOK(t, pngT, mustPNG(t, half), DefaultLimits()).Data))
	if r, _, _ := rgbAt(t, out2, 1, 1); r < 125 || r > 131 {
		t.Errorf("half alpha black on white = %d", r)
	}

	// Paletted with unused entries (one hides text in a colour) and a transparent used entry
	pal := color.Palette{color.RGBA{0, 0, 0, 0}, color.RGBA{0, 255, 0, 255}, color.RGBA{255, 0, 0, 255}, color.RGBA{1, 2, 3, 255}}
	pm := image.NewPaletted(image.Rect(0, 0, 8, 8), pal)
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			pm.SetColorIndex(x, y, uint8(x/4)) // index 0 and 1 only
		}
	}
	pb := mustPNG(t, pm)
	if !bytes.Contains(pb, []byte("PLTE")) {
		t.Fatal("fixture has no PLTE")
	}
	res = mustOK(t, pngT, pb, DefaultLimits())
	if bytes.Contains(res.Data, []byte("PLTE")) {
		t.Error("output has a PLTE chunk")
	}
	out3, _ := png.Decode(bytes.NewReader(res.Data))
	if r, g, b := rgbAt(t, out3, 1, 1); r != 255 || g != 255 || b != 255 {
		t.Errorf("transparent palette entry came out %d,%d,%d", r, g, b)
	}
	if r, g, b := rgbAt(t, out3, 6, 1); r != 0 || g != 255 || b != 0 {
		t.Errorf("green palette entry came out %d,%d,%d", r, g, b)
	}

	// 16-bit: output is 8-bit RGB
	n64 := image.NewNRGBA64(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			if x < 4 {
				n64.SetNRGBA64(x, y, color.NRGBA64{0x1234, 0x5678, 0x9abc, 0xffff})
			} else {
				n64.SetNRGBA64(x, y, color.NRGBA64{0xffff, 0, 0, 0})
			}
		}
	}
	res = mustOK(t, pngT, mustPNG(t, n64), DefaultLimits())
	if res.Data[24] != 8 || res.Data[25] != 2 {
		t.Errorf("output IHDR depth %d colour type %d, want 8/2", res.Data[24], res.Data[25])
	}
	out4, _ := png.Decode(bytes.NewReader(res.Data))
	if r, g, b := rgbAt(t, out4, 6, 3); r != 255 || g != 255 || b != 255 {
		t.Errorf("16-bit transparent came out %d,%d,%d", r, g, b)
	}
	if r, g, b := rgbAt(t, out4, 1, 3); r < 0x11 || r > 0x13 || g < 0x55 || g > 0x57 || b < 0x9a || b > 0x9c {
		t.Errorf("16-bit opaque came out %d,%d,%d", r, g, b)
	}
}

func TestTheOutputIsAlwaysEightBitOpaqueRGB(t *testing.T) {
	gray16 := image.NewGray16(image.Rect(0, 0, 16, 16))
	gray := image.NewGray(image.Rect(0, 0, 16, 16))
	nr := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	pm := image.NewPaletted(image.Rect(0, 0, 16, 16), color.Palette{color.Black, color.White})
	for _, in := range []struct {
		typ string
		b   []byte
	}{
		{pngT, mustPNG(t, gray16)}, {pngT, mustPNG(t, gray)}, {pngT, mustPNG(t, nr)}, {pngT, mustPNG(t, pm)}, {pngT, mustPNG(t, quadrants(16, 16))},
		{jpegT, mustJPEG(t, gray)}, {jpegT, mustJPEG(t, quadrants(16, 16))},
	} {
		res := mustOK(t, in.typ, in.b, DefaultLimits())
		if res.MediaType != in.typ {
			t.Errorf("media type %s for %s input", res.MediaType, in.typ)
		}
		if in.typ == pngT {
			if res.Data[24] != 8 || res.Data[25] != 2 {
				t.Errorf("png out depth/colour type %d/%d", res.Data[24], res.Data[25])
			}
			m, err := png.Decode(bytes.NewReader(res.Data))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := m.(*image.RGBA); !ok {
				t.Errorf("decoded as %T", m)
			}
			if m.ColorModel() != color.RGBAModel {
				t.Errorf("colour model %v", m.ColorModel())
			}
			if !m.(*image.RGBA).Opaque() {
				t.Error("not opaque")
			}
		} else {
			m, err := jpeg.Decode(bytes.NewReader(res.Data))
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := m.(*image.YCbCr); !ok {
				t.Errorf("jpeg out decoded as %T (want 3-component YCbCr)", m)
			}
		}
	}
}

func TestDownscaleFitsTheModelLimitAndKeepsTheAspect(t *testing.T) {
	// 4 vertical bands, 1000x500
	src := image.NewRGBA(image.Rect(0, 0, 1000, 500))
	band := []color.RGBA{cRed, cGreen, cBlue, cYellow}
	for y := 0; y < 500; y++ {
		for x := 0; x < 1000; x++ {
			src.SetRGBA(x, y, band[x/250])
		}
	}
	lim := DefaultLimits()
	lim.OutMaxPixels = 20000
	res := mustOK(t, pngT, mustPNG(t, src), lim)
	if res.OrigW != 1000 || res.OrigH != 500 {
		t.Errorf("orig %dx%d", res.OrigW, res.OrigH)
	}
	if int64(res.W)*int64(res.H) > lim.OutMaxPixels {
		t.Errorf("%dx%d exceeds the limit", res.W, res.H)
	}
	if int64(res.W)*int64(res.H) < lim.OutMaxPixels*8/10 {
		t.Errorf("%dx%d is much smaller than needed", res.W, res.H)
	}
	if ar := float64(res.W) / float64(res.H); ar < 1.95 || ar > 2.05 {
		t.Errorf("aspect %.3f", ar)
	}
	out, _ := png.Decode(bytes.NewReader(res.Data))
	if b := out.Bounds(); b.Dx() != res.W || b.Dy() != res.H {
		t.Fatalf("bounds %v vs result %dx%d", b, res.W, res.H)
	}
	for i, want := range band {
		x := res.W*i/4 + res.W/8
		r, g, b := rgbAt(t, out, x, res.H/2)
		if absDiff(r, want.R) > 3 || absDiff(g, want.G) > 3 || absDiff(b, want.B) > 3 {
			t.Errorf("band %d at x=%d: %d,%d,%d want %v", i, x, r, g, b, want)
		}
	}
	// area average: a 2x2 checker of black/white downscaled to one pixel is grey
	chk := image.NewRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			if (x+y)%2 == 0 {
				chk.SetRGBA(x, y, color.RGBA{255, 255, 255, 255})
			} else {
				chk.SetRGBA(x, y, color.RGBA{0, 0, 0, 255})
			}
		}
	}
	lim.OutMaxPixels = 100
	out2, _ := png.Decode(bytes.NewReader(mustOK(t, pngT, mustPNG(t, chk), lim).Data))
	if r, _, _ := rgbAt(t, out2, 4, 4); r < 120 || r > 135 {
		t.Errorf("checker averaged to %d", r)
	}
	// never upscaled
	small := mustOK(t, pngT, mustPNG(t, quadrants(30, 20)), DefaultLimits())
	if small.W != 30 || small.H != 20 {
		t.Errorf("small image became %dx%d", small.W, small.H)
	}
	// extreme aspect still gives a valid, non-empty image
	thin := mustOK(t, pngT, mustPNG(t, solid(3000, 2, cRed)), Limits{OutMaxPixels: 1000})
	if thin.W < 1 || thin.H < 1 || int64(thin.W*thin.H) > 1000 {
		t.Errorf("thin %dx%d", thin.W, thin.H)
	}
}

func absDiff(a, b uint8) uint8 {
	if a > b {
		return a - b
	}
	return b - a
}

// corner colours (TL, TR, BL, BR) of the output per EXIF orientation, in terms
// of the source corners 0=TL 1=TR 2=BL 3=BR.
var orientCorners = map[int][4]int{
	1: {0, 1, 2, 3}, 2: {1, 0, 3, 2}, 3: {3, 2, 1, 0}, 4: {2, 3, 0, 1},
	5: {0, 2, 1, 3}, 6: {2, 0, 3, 1}, 7: {3, 1, 2, 0}, 8: {1, 3, 0, 2},
}

func cornerColours(t *testing.T, res Result) [4]color.RGBA {
	t.Helper()
	m, err := jpeg.Decode(bytes.NewReader(res.Data))
	if err != nil {
		t.Fatal(err)
	}
	px := func(fx, fy int) color.RGBA {
		r, g, b := rgbAt(t, m, res.W*fx/8, res.H*fy/8)
		return color.RGBA{r, g, b, 255}
	}
	return [4]color.RGBA{px(1, 1), px(7, 1), px(1, 7), px(7, 7)}
}

func near(a, b color.RGBA) bool {
	return absDiff(a.R, b.R) < 40 && absDiff(a.G, b.G) < 40 && absDiff(a.B, b.B) < 40
}

func TestOrientationIsAppliedAfterTheDownscale(t *testing.T) {
	src := []color.RGBA{cRed, cGreen, cBlue, cYellow}
	img := quadrants(256, 128) // wide, asymmetric
	lim := DefaultLimits()
	lim.OutMaxPixels = 64 * 32 // forces a downscale to 64x32
	var seen int64
	hookOrient = func(w, h int) { seen = int64(w) * int64(h) }
	defer func() { hookOrient = nil }()
	for o := 1; o <= 8; o++ {
		j := spliceJPEG(mustJPEG(t, img), exifSeg(tiffOrientation(binary.LittleEndian, uint16(o)), ""))
		res := mustOK(t, jpegT, j, lim)
		if res.Orientation != o {
			t.Errorf("o=%d: Orientation %d", o, res.Orientation)
		}
		if res.OrigW != 256 || res.OrigH != 128 {
			t.Errorf("o=%d orig %dx%d", o, res.OrigW, res.OrigH)
		}
		swapped := o >= 5
		if swapped && res.W >= res.H || !swapped && res.W <= res.H {
			t.Errorf("o=%d: sent %dx%d", o, res.W, res.H)
		}
		if int64(res.W)*int64(res.H) > lim.OutMaxPixels {
			t.Errorf("o=%d: %dx%d too big", o, res.W, res.H)
		}
		if seen > lim.OutMaxPixels {
			t.Errorf("o=%d: orientation was applied to a canvas of %d pixels, before the downscale", o, seen)
		}
		got := cornerColours(t, res)
		for i, si := range orientCorners[o] {
			if !near(got[i], src[si]) {
				t.Errorf("o=%d corner %d: %v want %v", o, i, got[i], src[si])
			}
		}
	}
	// big-endian EXIF works too
	j := spliceJPEG(mustJPEG(t, img), exifSeg(tiffOrientation(binary.BigEndian, 3), ""))
	if res := mustOK(t, jpegT, j, lim); res.Orientation != 3 {
		t.Errorf("MM: %d", res.Orientation)
	}
	// PNG eXIf is not read
	pj := splicePNG(mustPNG(t, img), chunk("eXIf", tiffOrientation(binary.BigEndian, 6)))
	if res := mustOK(t, pngT, pj, lim); res.Orientation != 1 || res.W <= res.H {
		t.Errorf("png eXIf was applied: %d %dx%d", res.Orientation, res.W, res.H)
	}
}

func TestMalformedExifMeansOrientationOneAndTheImageIsStillShown(t *testing.T) {
	le := binary.LittleEndian
	good := tiffOrientation(le, 6)
	mut := func(f func(b []byte)) []byte { b := append([]byte{}, good...); f(b); return b }
	cases := map[string][]byte{
		"wrong magic":       mut(func(b []byte) { b[2] = 43 }),
		"bad byte order":    mut(func(b []byte) { b[0], b[1] = 'X', 'X' }),
		"offset loop":       mut(func(b []byte) { le.PutUint32(b[4:], 4) }),
		"offset to self":    mut(func(b []byte) { le.PutUint32(b[4:], 0) }),
		"offset past end":   mut(func(b []byte) { le.PutUint32(b[4:], 0xFFFFFFFF) }),
		"count above 64":    mut(func(b []byte) { le.PutUint16(b[8:], 65) }),
		"count past data":   mut(func(b []byte) { le.PutUint16(b[8:], 64) }),
		"wrong type":        mut(func(b []byte) { le.PutUint16(b[12:], 4) }),
		"count 2":           mut(func(b []byte) { le.PutUint32(b[14:], 2) }),
		"value 0":           mut(func(b []byte) { le.PutUint16(b[18:], 0) }),
		"value 9":           mut(func(b []byte) { le.PutUint16(b[18:], 9) }),
		"value 65535":       mut(func(b []byte) { le.PutUint16(b[18:], 65535) }),
		"other tag":         mut(func(b []byte) { le.PutUint16(b[10:], 0x0111) }),
		"MM bytes under II": mut(func(b []byte) { copy(b, "MM") }),
		"truncated":         good[:15],
	}
	img := quadrants(64, 32)
	for name, tiff := range cases {
		if got := parseOrientation(tiff); got != 1 {
			t.Errorf("%s: parseOrientation = %d", name, got)
		}
		res := mustOK(t, jpegT, spliceJPEG(mustJPEG(t, img), exifSeg(tiff, "")), DefaultLimits())
		if res.Orientation != 1 || res.W != 64 || res.H != 32 {
			t.Errorf("%s: orientation %d, sent %dx%d", name, res.Orientation, res.W, res.H)
		}
	}
	// only the FIRST Exif APP1 counts
	j := spliceJPEG(mustJPEG(t, img), exifSeg(tiffOrientation(le, 1), ""), exifSeg(tiffOrientation(le, 6), ""))
	if res := mustOK(t, jpegT, j, DefaultLimits()); res.Orientation != 1 || res.W != 64 {
		t.Errorf("second Exif was used: %d %dx%d", res.Orientation, res.W, res.H)
	}
	if parseOrientation(good) != 6 {
		t.Error("good TIFF not read")
	}
}

func TestOversizedPNGOutputFallsBackToJPEGOrIsRefused(t *testing.T) {
	img := noise(300, 300, 9)
	pngLen := len(mustPNG(t, img))
	jpgLen := len(mustJPEG(t, img))
	if jpgLen >= pngLen {
		t.Skipf("fixture: jpeg %d >= png %d", jpgLen, pngLen)
	}
	lim := DefaultLimits()
	lim.MaxOutputBytes = int64(pngLen) - 1000 // below any PNG of noise, above its q90 JPEG
	if int64(jpgLen)*12/10 > lim.MaxOutputBytes {
		t.Skipf("fixture: jpeg %d too close to png %d", jpgLen, pngLen)
	}
	res := mustOK(t, pngT, mustPNG(t, img), lim)
	if res.MediaType != jpegT {
		t.Errorf("media type %s", res.MediaType)
	}
	if _, err := jpeg.Decode(bytes.NewReader(res.Data)); err != nil {
		t.Errorf("fallback does not decode: %v", err)
	}
	if int64(len(res.Data)) > lim.MaxOutputBytes {
		t.Errorf("fallback is %d bytes over cap %d", len(res.Data), lim.MaxOutputBytes)
	}
	// still too large: bytes
	lim.MaxOutputBytes = 500
	_, err := prep(t, pngT, mustPNG(t, img), lim)
	if got := reason(t, err); got != "bytes" {
		t.Errorf("png: %q", got)
	}
	// a JPEG input over the cap: bytes (no fallback)
	_, err = prep(t, jpegT, mustJPEG(t, img), lim)
	if got := reason(t, err); got != "bytes" {
		t.Errorf("jpeg: %q", got)
	}
	// within the cap, PNG stays PNG
	small := mustOK(t, pngT, mustPNG(t, solid(40, 40, cRed)), DefaultLimits())
	if small.MediaType != pngT {
		t.Errorf("small png became %s", small.MediaType)
	}
}

func TestThePipelineIsDeterministic(t *testing.T) {
	lim := DefaultLimits()
	lim.OutMaxPixels = 5000
	for _, c := range []struct {
		typ string
		b   []byte
	}{
		{pngT, mustPNG(t, noise(200, 150, 1))},
		{jpegT, spliceJPEG(mustJPEG(t, noise(200, 150, 2)), exifSeg(tiffOrientation(binary.LittleEndian, 8), ""))},
	} {
		a := mustOK(t, c.typ, c.b, lim)
		for i := 0; i < 3; i++ {
			b := mustOK(t, c.typ, c.b, lim)
			if !bytes.Equal(a.Data, b.Data) || a.W != b.W || a.H != b.H || !equalStrings(a.Removed, b.Removed) {
				t.Fatalf("%s run %d differs", c.typ, i)
			}
		}
	}
}

func TestAPanicInsideThePipelineIsARefusal(t *testing.T) {
	allowPanics = true
	defer func() { allowPanics = false }()
	for _, stage := range []string{"decode", "scale", "encode", "walk"} {
		hookStage = func(s string) {
			if s == stage {
				panic("boom in " + s)
			}
		}
		_, err := prep(t, pngT, mustPNG(t, solid(8, 8, cRed)), DefaultLimits())
		hookStage = nil
		if got := reason(t, err); got != "malformed" {
			t.Errorf("%s: %q", stage, got)
		}
	}
	// the semaphore was released by every panic
	mustOK(t, pngT, mustPNG(t, solid(8, 8, cRed)), DefaultLimits())
}

func TestTheSemaphoreWaitIsBoundedAndSaysBusy(t *testing.T) {
	p := mustPNG(t, solid(8, 8, cRed))
	sem <- struct{}{}
	released := false
	release := func() {
		if !released {
			released = true
			<-sem
		}
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Prepare(ctx, pngT, p, DefaultLimits())
	if got := reason(t, err); got != "busy" {
		t.Errorf("deadline: %q", got)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Errorf("waited %v", d)
	}

	// no deadline: bounded by the 30 s cap (lowered here)
	old := semWaitCap
	semWaitCap = 200 * time.Millisecond
	defer func() { semWaitCap = old }()
	start = time.Now()
	_, err = Prepare(context.Background(), pngT, p, DefaultLimits())
	if got := reason(t, err); got != "busy" {
		t.Errorf("no deadline: %q", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("waited %v", d)
	}

	// a cancelled context returns at once
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	start = time.Now()
	_, err = Prepare(cctx, pngT, p, DefaultLimits())
	if got := reason(t, err); got != "busy" || time.Since(start) > time.Second {
		t.Errorf("cancelled: %q", got)
	}

	// and once free, it works
	release()
	mustOK(t, pngT, p, DefaultLimits())
	if len(sem) != 0 {
		t.Error("semaphore leaked")
	}
}

func TestOnlyOneDecodeRunsAtATime(t *testing.T) {
	var cur, peak int32
	hookStage = func(s string) {
		if s == "decode" {
			c := atomic.AddInt32(&cur, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if c <= p || atomic.CompareAndSwapInt32(&peak, p, c) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			atomic.AddInt32(&cur, -1)
		}
	}
	defer func() { hookStage = nil }()
	p := mustPNG(t, solid(8, 8, cRed))
	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func() { Prepare(context.Background(), pngT, p, DefaultLimits()); done <- struct{}{} }()
	}
	for i := 0; i < 6; i++ {
		<-done
	}
	if peak != 1 {
		t.Errorf("peak concurrent decodes %d", peak)
	}
}

func TestJPEGVariantsAreWalked(t *testing.T) {
	// unsupported SOF types, 12-bit precision, DNL, second SOF, SOF after SOS: malformed
	base := mustJPEG(t, solid(8, 8, cRed))
	sofAt := bytes.Index(base, []byte{0xFF, 0xC0})
	mk := func(f func(b []byte) []byte) []byte { return f(append([]byte{}, base...)) }
	cases := map[string][]byte{
		"SOF3 lossless":   mk(func(b []byte) []byte { b[sofAt+1] = 0xC3; return b }),
		"SOF9 arithmetic": mk(func(b []byte) []byte { b[sofAt+1] = 0xC9; return b }),
		"12-bit":          mk(func(b []byte) []byte { b[sofAt+4] = 12; return b }),
		"5 components":    mk(func(b []byte) []byte { b[sofAt+9] = 5; return b }),
		"DNL":             spliceJPEG(base, seg(0xDC, []byte{0, 8})),
		"second SOF": mk(func(b []byte) []byte {
			return spliceJPEG(b, b[sofAt:sofAt+2+int(binary.BigEndian.Uint16(b[sofAt+2:]))])
		}),
		"no SOS":           {0xFF, 0xD8, 0xFF, 0xD9},
		"RST outside scan": spliceJPEG(base, []byte{0xFF, 0xD0}),
		"second SOI":       spliceJPEG(base, []byte{0xFF, 0xD8}),
	}
	for name, in := range cases {
		_, err := prep(t, jpegT, in, DefaultLimits())
		if got := reason(t, err); got != "malformed" {
			t.Errorf("%s: %q", name, got)
		}
	}
	// fill bytes between segments are fine; stuffed FF00 and RSTn inside scan data are not markers
	fill := spliceJPEG(base, []byte{0xFF, 0xFF, 0xFF}, seg(0xFE, []byte("c")))
	mustOK(t, jpegT, fill, DefaultLimits())
}

func TestPNGVariantsAreWalked(t *testing.T) {
	n := countDecodes(t)
	defer func() {
		if *n != 1 { // only the valid Adam7 file at the end decodes
			t.Errorf("%d decodes, want 1", *n)
		}
	}()
	p := mustPNG(t, solid(8, 8, cRed))
	flip := func(off int) []byte { b := append([]byte{}, p...); b[off] ^= 0xFF; return b }
	cases := map[string][]byte{
		"crc of IHDR":                        flip(8 + 8 + 13),
		"crc of IDAT":                        func() []byte { b := append([]byte{}, p...); b[len(p)-12-1] ^= 1; return b }(),
		"IHDR length":                        flip(8 + 3),
		"IHDR not first":                     append(append(append([]byte{}, p[:8]...), chunk("tEXt", []byte("a\x00b"))...), p[8:]...),
		"IEND with data":                     append(append([]byte{}, p[:len(p)-12]...), chunk("IEND", []byte{1})...),
		"chunk after IEND not trailing-safe": nil,
	}
	delete(cases, "chunk after IEND not trailing-safe")
	for name, in := range cases {
		_, err := prep(t, pngT, in, DefaultLimits())
		if got := reason(t, err); got != "malformed" {
			t.Errorf("%s: %q", name, got)
		}
	}
	// invalid depth/colour type combos, compression, filter, interlace
	bad := [][2]byte{{16, 3}, {4, 2}, {8, 5}, {3, 0}, {0, 0}, {2, 6}, {1, 4}}
	for _, c := range bad {
		if _, err := prep(t, pngT, pngSized(8, 8, c[0], c[1]), DefaultLimits()); reason(t, err) != "malformed" {
			t.Errorf("depth %d ct %d accepted", c[0], c[1])
		}
	}
	for off, name := range map[int]string{10: "compression", 11: "filter", 12: "interlace"} {
		b := pngSized(8, 8, 8, 2)
		b[8+8+off] = 2
		// fix the CRC
		fixed := append([]byte{}, b[:8]...)
		fixed = append(fixed, chunk("IHDR", b[16:29])...)
		fixed = append(fixed, b[8+25:]...)
		if _, err := prep(t, pngT, fixed, DefaultLimits()); reason(t, err) != "malformed" {
			t.Errorf("%s 2 accepted", name)
		}
	}
	// Adam7 PNG decodes
	mustOK(t, pngT, pngInterlaced(t), DefaultLimits())
}

// pngInterlaced builds a valid interlaced 8x8 grey PNG by hand.
func pngInterlaced(t *testing.T) []byte {
	t.Helper()
	// Adam7 passes of an 8x8 8-bit grey image: sizes 1x1,1x1,2x1,2x2,4x2,4x4,8x4
	sizes := [][2]int{{1, 1}, {1, 1}, {2, 1}, {2, 2}, {4, 2}, {4, 4}, {8, 4}}
	var raw []byte
	for _, s := range sizes {
		for y := 0; y < s[1]; y++ {
			raw = append(raw, 0)
			raw = append(raw, bytes.Repeat([]byte{0x80}, s[0])...)
		}
	}
	var z bytes.Buffer
	zw := zlibWriter(&z)
	zw.Write(raw)
	zw.Close()
	ihdr := []byte{0, 0, 0, 8, 0, 0, 0, 8, 8, 0, 0, 0, 1}
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	out = append(out, chunk("IDAT", z.Bytes())...)
	out = append(out, chunk("IEND", nil)...)
	if _, err := png.Decode(bytes.NewReader(out)); err != nil {
		t.Fatalf("interlaced fixture: %v", err)
	}
	return out
}

// D219: a shape no model server decodes well is refused before it is decoded: a side under 16 pixels, or an aspect ratio of 50:1 and over, on
// the original size; and a sent size with a side under 16 after the downscale.
func TestTheShapeIsCheckedBeforeDecoding(t *testing.T) {
	minSide, maxAspect = 16, 50
	defer func() { minSide, maxAspect = 1, 1<<30 }()
	decoded := 0
	hookStage = func(s string) {
		if s == "decode" {
			decoded++
		}
	}
	defer func() { hookStage = nil }()
	flat := func(w, h int) []byte { return mustPNG(t, solid(w, h, cRed)) }
	for name, c := range map[string]struct {
		in   []byte
		want string
	}{
		"8200x8 (above the side cap as well: the shape is what is said)": {flat(8200, 8), "shape"},
		"2000x40, a ratio of 50":  {flat(2000, 40), "shape"},
		"2100x40":                 {flat(2100, 40), "shape"},
		"15x400, a side under 16": {flat(15, 400), "shape"},
		"400x15":                  {flat(400, 15), "shape"},
		"1x1":                     {flat(1, 1), "shape"},
	} {
		before := decoded
		_, err := prep(t, pngT, c.in, DefaultLimits())
		var rf *Refusal
		if !errors.As(err, &rf) || rf.Reason != c.want {
			t.Errorf("%s: %v", name, err)
		}
		if decoded != before {
			t.Errorf("%s: the image was decoded before it was refused", name)
		}
	}
	for name, in := range map[string][]byte{"1000x100": flat(1000, 100), "16x16": flat(16, 16), "1900x40": flat(1900, 40)} {
		if res, err := prep(t, pngT, in, DefaultLimits()); err != nil || res.W < 16 || res.H < 16 {
			t.Errorf("%s: %v %+v", name, err, res)
		}
	}
	// the sent size is judged too: a thin image that passes the original rule (2400x60 is 40:1) but is cut to fewer than 16 pixels on a side
	lim := DefaultLimits()
	lim.OutMaxPixels = 40_000 // 1264x31
	if res, err := prep(t, pngT, flat(2400, 60), lim); err != nil || res.H < 16 {
		t.Errorf("%v %+v", err, res)
	}
	lim.OutMaxPixels = 10_000 // 632x15
	_, err := prep(t, pngT, flat(2400, 60), lim)
	var rf *Refusal
	if !errors.As(err, &rf) || rf.Reason != "shape" {
		t.Errorf("sent under 16: %v", err)
	}
}

// The tests of the other refusals use images of a few pixels; the shape rule is judged by its own test, which sets it.
func TestMain(m *testing.M) {
	minSide, maxAspect = 1, 1<<30
	os.Exit(m.Run())
}
