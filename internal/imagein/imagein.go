// Package imagein validates, decodes, downscales, orients and re-encodes one
// member-supplied image before it is shown to a vision model (ADR
// image-input-design §14.1, §14.4, §15).
//
// The pipeline is: type and magic check; a bounded read-only structure walk
// (no decoding); size caps and a whole-pipeline memory estimate from the walk;
// one decode at a time (process-wide semaphore) with the standard library;
// an integer area-average downscale straight into an 8-bit opaque RGB canvas,
// composited on white; EXIF orientation applied to that small canvas; encoding
// of the canvas only. Nothing of the input except pixels survives.
package imagein

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"sort"
	"sync/atomic"
	"time"
)

// Limits are the caps applied by Prepare. A zero field takes its default.
type Limits struct {
	MaxBytes       int64 // input bytes (default 5 MiB)
	MaxPixels      int64 // input w*h (default 25_000_000)
	MaxSide        int   // input longest side (default 8192)
	MaxDecodeBytes int64 // whole-pipeline memory estimate (default 192 MiB)
	OutMaxPixels   int64 // per-model imageMaxPixels (default 2_000_000)
	MaxOutputBytes int64 // encoded output (default 2 MiB)
}

// DefaultLimits returns the defaults of the design.
func DefaultLimits() Limits {
	return Limits{
		MaxBytes:       5 << 20,
		MaxPixels:      25_000_000,
		MaxSide:        8192,
		MaxDecodeBytes: 192 << 20,
		OutMaxPixels:   2_000_000,
		MaxOutputBytes: 2 << 20,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxBytes <= 0 {
		l.MaxBytes = d.MaxBytes
	}
	if l.MaxPixels <= 0 {
		l.MaxPixels = d.MaxPixels
	}
	if l.MaxSide <= 0 {
		l.MaxSide = d.MaxSide
	}
	if l.MaxDecodeBytes <= 0 {
		l.MaxDecodeBytes = d.MaxDecodeBytes
	}
	if l.OutMaxPixels <= 0 {
		l.OutMaxPixels = d.OutMaxPixels
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = d.MaxOutputBytes
	}
	return l
}

// Result is a prepared image.
type Result struct {
	MediaType    string   // "image/png" or "image/jpeg" (output)
	Data         []byte   // encoded output
	OrigW, OrigH int      // input size from the header
	W, H         int      // sent size, after downscale and orientation
	Orientation  int      // 1..8, 1 if none/unknown
	Removed      []string // sorted, unique: exif, xmp, iptc, icc, text, comment, thumbnail, trailing
}

// Refusal is the only error type Prepare returns. Reason is one of: type,
// mismatch, bytes, pixels, side, memory, malformed, busy, shape.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return "image refused: " + r.Reason }

func refuse(reason string) error { return &Refusal{Reason: reason} }

const (
	typePNG  = "image/png"
	typeJPEG = "image/jpeg"
)

// ---- test hooks: unexported, set by the package tests only ----

// hookStage, when non-nil, is called at the stages "walk", "decode", "scale"
// and "encode" (always inside the recover).
var hookStage func(stage string)

// recovered counts panics caught by Prepare (tests assert it stays put).
var recovered atomic.Int64

// hookOrient, when non-nil, is called with the size of the canvas that the
// orientation is about to be applied to (it must be the small, downscaled one).
var hookOrient func(w, h int)

func stage(s string) {
	if hookStage != nil {
		hookStage(s)
	}
}

// sem is the process-wide decode semaphore: one decode at a time.
var sem = make(chan struct{}, 1)

// semWaitCap bounds the wait for sem when the context has no earlier deadline.
var semWaitCap = 30 * time.Second

func acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	wait := semWaitCap
	if dl, ok := ctx.Deadline(); ok {
		if d := time.Until(dl); d < wait {
			wait = d
		}
	}
	if wait <= 0 {
		return false
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case sem <- struct{}{}:
		return true
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// minSide is the shortest side of an image, original or sent, and maxAspect the ratio of longest to shortest side from which an image is refused
// (a shape no model server decodes well: D219).
var (
	minSide   = 16 // (variables only so that the tests of the other refusals can use the small images they were written with)
	maxAspect = 50
)

// Prepare validates, decodes, downscales, orients and re-encodes one image.
// declared is the descriptor's media type. It waits at most until ctx's
// deadline (and never more than 30 s) for the decode semaphore; on timeout it
// returns busy. The only error type is *Refusal.
func Prepare(ctx context.Context, declared string, in []byte, lim Limits) (res Result, err error) {
	format := "unknown"
	defer func() {
		if r := recover(); r != nil {
			// only the format is logged: never the panic value (it may quote input)
			recovered.Add(1)
			slog.Warn("imagein: panic in the image pipeline", "format", format)
			res, err = Result{}, refuse("malformed")
		}
	}()
	lim = lim.withDefaults()

	switch declared {
	case typePNG:
		format = "png"
	case typeJPEG:
		format = "jpeg"
	default:
		return Result{}, refuse("type")
	}
	if !hasMagic(declared, in) {
		return Result{}, refuse("mismatch")
	}
	if int64(len(in)) > lim.MaxBytes {
		return Result{}, refuse("bytes")
	}

	stage("walk")
	info, werr := walk(declared, in)
	if werr != nil {
		return Result{}, werr
	}
	if info.w <= 0 || info.h <= 0 {
		return Result{}, refuse("malformed")
	}
	if lo, hi := min(info.w, info.h), max(info.w, info.h); lo < minSide || hi >= maxAspect*lo { // D219: before anything is decoded
		return Result{}, refuse("shape")
	}
	if max(info.w, info.h) > lim.MaxSide {
		return Result{}, refuse("side")
	}
	if int64(info.w)*int64(info.h) > lim.MaxPixels {
		return Result{}, refuse("pixels")
	}
	if info.estimate(lim) > lim.MaxDecodeBytes {
		return Result{}, refuse("memory")
	}

	if !acquire(ctx) {
		return Result{}, refuse("busy")
	}
	defer func() { <-sem }()

	stage("decode")
	var img image.Image
	var derr error
	if declared == typePNG {
		img, derr = png.Decode(bytes.NewReader(in))
	} else {
		img, derr = jpeg.Decode(bytes.NewReader(in))
	}
	if derr != nil || img == nil {
		return Result{}, refuse("malformed")
	}
	if b := img.Bounds(); b.Dx() != info.w || b.Dy() != info.h {
		return Result{}, refuse("malformed")
	}

	stage("scale")
	tw, th := fitSize(info.w, info.h, lim.OutMaxPixels)
	if min(tw, th) < minSide { // the size that would be sent is no picture a model can read either
		return Result{}, refuse("shape")
	}
	canvas := scaleToCanvas(img, tw, th)
	img = nil
	orientation := 1
	if declared == typeJPEG && info.exif != nil {
		orientation = parseOrientation(info.exif)
	}
	if hookOrient != nil {
		hookOrient(canvas.Bounds().Dx(), canvas.Bounds().Dy())
	}
	canvas = orient(canvas, orientation)

	stage("encode")
	data, mt, ok := encode(canvas, declared, lim.MaxOutputBytes)
	if !ok {
		return Result{}, refuse("bytes")
	}
	b := canvas.Bounds()
	return Result{
		MediaType: mt, Data: data,
		OrigW: info.w, OrigH: info.h, W: b.Dx(), H: b.Dy(),
		Orientation: orientation, Removed: info.removedList(),
	}, nil
}

func hasMagic(declared string, in []byte) bool {
	if declared == typePNG {
		return bytes.HasPrefix(in, []byte("\x89PNG\r\n\x1a\n"))
	}
	return len(in) >= 3 && in[0] == 0xFF && in[1] == 0xD8 && in[2] == 0xFF
}

// encode writes the canvas: JPEG at quality 90 for JPEG input; PNG for PNG
// input, falling back to JPEG at quality 90 when the PNG exceeds maxOut. ok is
// false when even that is too large.
func encode(canvas *image.RGBA, declared string, maxOut int64) (data []byte, mediaType string, ok bool) {
	if declared == typePNG {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, canvas); err != nil {
			return nil, "", false
		}
		if int64(buf.Len()) <= maxOut {
			return buf.Bytes(), typePNG, true
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 90}); err != nil {
		return nil, "", false
	}
	if int64(buf.Len()) > maxOut {
		return nil, "", false
	}
	return buf.Bytes(), typeJPEG, true
}

func sortedUnique(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
