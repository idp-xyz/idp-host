package model

import "testing"

func TestImageTokensAreEstimatedFromThePixelsThatAreSent(t *testing.T) {
	p := ImagePolicy{Vision: true}
	for _, c := range []struct{ w, h, want int }{
		{1920, 1080, 2_073_600/784 + 1 + 32}, // ceil(2644.9) + 32
		{28, 28, 256},                        // 1 + 32 is below the minimum
		{0, 0, 256},
		{8192, 8192, 16384}, // 85,000+ tokens is above the maximum
		{1000, 784, 1000 + 32},
	} {
		if got := p.Tokens(c.w, c.h); got != c.want {
			t.Errorf("%dx%d: %d, want %d", c.w, c.h, got, c.want)
		}
	}
	q := ImagePolicy{Vision: true, PixelsPerToken: 100, MinTokens: 10, MaxTokens: 500}
	if q.Tokens(100, 100) != 132 || q.Tokens(10, 10) != 33 || q.Tokens(1000, 1000) != 500 {
		t.Errorf("%d %d %d", q.Tokens(100, 100), q.Tokens(10, 10), q.Tokens(1000, 1000))
	}
	if d := (ImagePolicy{}).WithDefaults(); d.PixelsPerToken != 784 || d.MaxTokens != 16384 || d.MinTokens != 256 || d.MaxPixels != 2_000_000 {
		t.Errorf("%+v", d)
	}
}
