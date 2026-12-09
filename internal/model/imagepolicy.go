package model

// ImagePolicy is what the operator says about one model's use of images (D203, D205): whether it can see them, and how many tokens an image
// costs it. The cost depends on the pixels that are sent, so it is estimated from the size of the image the HOST sends, and is not corrected by
// the provider's usage reports (the correction of D52 is for text).
type ImagePolicy struct {
	Vision         bool
	PixelsPerToken int // default 784 (28 x 28), the patch of the Qwen-VL family
	MaxTokens      int // default 16,384
	MinTokens      int // default 256
	MaxPixels      int // the most pixels of an image sent to this model; default 2,000,000
}

// Defaults of ImagePolicy.
const (
	DefaultImagePixelsPerToken = 784
	DefaultImageMaxTokens      = 16384
	DefaultImageMinTokens      = 256
	DefaultImageMaxPixels      = 2_000_000
)

// WithDefaults fills what the operator left out.
func (p ImagePolicy) WithDefaults() ImagePolicy {
	if p.PixelsPerToken == 0 {
		p.PixelsPerToken = DefaultImagePixelsPerToken
	}
	if p.MaxTokens == 0 {
		p.MaxTokens = DefaultImageMaxTokens
	}
	if p.MinTokens == 0 {
		p.MinTokens = DefaultImageMinTokens
	}
	if p.MaxPixels == 0 {
		p.MaxPixels = DefaultImageMaxPixels
	}
	return p
}

// Tokens is the estimate of one image of w x h pixels as it is sent: clamp(ceil(w*h / pixelsPerToken) + 32, min, max).
func (p ImagePolicy) Tokens(w, h int) int {
	p = p.WithDefaults()
	px := int64(max(w, 0)) * int64(max(h, 0))
	n := int((px+int64(p.PixelsPerToken)-1)/int64(p.PixelsPerToken)) + 32
	return min(max(n, p.MinTokens), p.MaxTokens)
}
