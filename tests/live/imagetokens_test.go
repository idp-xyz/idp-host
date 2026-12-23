package live

// What an image really costs in prompt tokens, beside what the HOST estimates (ADR-0001 D205, D338). Skipped unless its own switch is set (a model
// named for the other live tests may not see at all):
//
//	IDP_LIVE_IMAGE_KIND   openai | openai-responses
//	IDP_LIVE_IMAGE_URL    the provider's base URL (.../v1)
//	IDP_LIVE_IMAGE_MODEL  a model that can see
//	IDP_LIVE_IMAGE_KEY    optional
//	IDP_LIVE_IMAGE_MAX_TOKENS_FIELD  optional, kind openai: max_completion_tokens where the server wants that name
//
// Six sizes, two requests each: the same request with the image and without it. The provider's prompt tokens count what it read from its cache as
// well, so a warm cache does not bend the difference.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/internal/agui"
	"idp-host/internal/imagein"
	"idp-host/internal/model"
)

// tokenSizes are the images that are measured, all under the pipeline's output cap (2,000,000 pixels), so that what is measured is what a run sends.
// The smallest is where the estimate is its floor (256 tokens), whatever the pixels.
var tokenSizes = []image.Point{{X: 256, Y: 256}, {X: 512, Y: 512}, {X: 768, Y: 768}, {X: 1024, Y: 1024}, {X: 1400, Y: 1400}, {X: 600, Y: 2400}}

// tokenRow is one size: the prompt tokens the provider counted with and without the image, and the HOST's estimate of the image.
type tokenRow struct {
	W, H                    int
	With, Without, Estimate int
	Floor                   bool // the estimate is the policy's minimum: the row says nothing of imagePixelsPerToken
}

func (r tokenRow) measured() int { return r.With - r.Without }

// pixelsPerToken is the imagePixelsPerToken with which the formula (pixels / it + 32) gives what was measured; 0 when nothing can be said.
func (r tokenRow) pixelsPerToken() float64 {
	if n := r.measured() - 32; n > 0 && !r.Floor {
		return float64(r.W*r.H) / float64(n)
	}
	return 0
}

// tokenImage is an image of that size as a run would send it: through the pipeline.
func tokenImage(ctx context.Context, size image.Point) (model.Image, error) {
	m := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	for y := 0; y < size.Y; y++ {
		for x := 0; x < size.X; x++ {
			m.SetRGBA(x, y, color.RGBA{uint8(x * 255 / size.X), uint8(y * 255 / size.Y), uint8((x/32 + y/32) % 2 * 90), 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		return model.Image{}, err
	}
	res, err := imagein.Prepare(ctx, "image/png", b.Bytes(), imagein.DefaultLimits())
	if err != nil {
		return model.Image{}, err
	}
	return model.Image{Ref: "attachment:1", Name: "measure.png", MediaType: res.MediaType, Base64: base64.StdEncoding.EncodeToString(res.Data), Width: res.W, Height: res.H}, nil
}

// measureImageTokens asks the model twice for each size and returns the rows.
func measureImageTokens(ctx context.Context, p model.Provider, mdl string, policy model.ImagePolicy, sizes []image.Point) ([]tokenRow, error) {
	var out []tokenRow
	for _, size := range sizes {
		img, err := tokenImage(ctx, size)
		if err != nil {
			return out, fmt.Errorf("%dx%d: %w", size.X, size.Y, err)
		}
		ask := func(images map[string][]model.Image) (int, error) {
			resp, err := p.Complete(ctx, model.Request{Model: mdl, Instructions: "Answer with the one word: ok.", Effort: model.EffortOff, MaxOutputTokens: 32,
				Messages: []agui.Message{{ID: "u1", Role: agui.RoleUser, Content: "Is this readable?"}}, Images: images}, nil)
			if err != nil {
				return 0, err
			}
			if resp.Usage.PromptTokens <= 0 {
				return 0, errors.New("the provider reported no prompt tokens")
			}
			return resp.Usage.PromptTokens, nil
		}
		row := tokenRow{W: img.Width, H: img.Height, Estimate: policy.Tokens(img.Width, img.Height)}
		row.Floor = row.Estimate == policy.WithDefaults().MinTokens
		if row.With, err = ask(map[string][]model.Image{"u1": {img}}); err != nil {
			return out, fmt.Errorf("%dx%d with the image: %w", row.W, row.H, err)
		}
		if row.Without, err = ask(nil); err != nil {
			return out, fmt.Errorf("%dx%d without the image: %w", row.W, row.H, err)
		}
		out = append(out, row)
	}
	return out, nil
}

// tokenTable prints the rows: what was measured beside the estimate.
func tokenTable(rows []tokenRow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-10s %9s %9s %9s %9s %8s  %s\n", "sent", "with", "without", "measured", "estimate", "est/meas", "imagePixelsPerToken that fits")
	for _, r := range rows {
		ratio, fits := "-", "-"
		if m := r.measured(); m > 0 {
			ratio = fmt.Sprintf("%.2f", float64(r.Estimate)/float64(m))
		}
		if v := r.pixelsPerToken(); v > 0 {
			fits = fmt.Sprintf("%.0f", v)
		}
		if r.Floor {
			fits = "(the estimate is its minimum)"
		}
		fmt.Fprintf(&b, "%-10s %9d %9d %9d %9d %8s  %s\n", fmt.Sprintf("%dx%d", r.W, r.H), r.With, r.Without, r.measured(), r.Estimate, ratio, fits)
	}
	return b.String()
}

func TestLiveImageTokens(t *testing.T) {
	kind, base, mdl := os.Getenv("IDP_LIVE_IMAGE_KIND"), os.Getenv("IDP_LIVE_IMAGE_URL"), os.Getenv("IDP_LIVE_IMAGE_MODEL")
	if kind == "" {
		t.Skip("IDP_LIVE_IMAGE_KIND not set")
	}
	if base == "" || mdl == "" {
		t.Fatal("IDP_LIVE_IMAGE_KIND needs IDP_LIVE_IMAGE_URL and IDP_LIVE_IMAGE_MODEL")
	}
	hc, err := model.NewHTTPClient(2*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	var p model.Provider
	switch kind {
	case "openai":
		p, err = openai.New(openai.Config{Name: "live-images", BaseURL: base, APIKey: os.Getenv("IDP_LIVE_IMAGE_KEY"), HTTP: hc, UsageInStream: true, MaxTokensField: os.Getenv("IDP_LIVE_IMAGE_MAX_TOKENS_FIELD")})
	case "openai-responses":
		p, err = openairesponses.New(openairesponses.Config{Name: "live-images", BaseURL: base, APIKey: os.Getenv("IDP_LIVE_IMAGE_KEY"), HTTP: hc, Settings: model.ResponsesSettings(model.ProviderSettings{})})
	default:
		t.Fatalf("IDP_LIVE_IMAGE_KIND is openai or openai-responses, not %q", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
	defer cancel()
	rows, err := measureImageTokens(ctx, p, mdl, model.ImagePolicy{Vision: true}, tokenSizes)
	t.Logf("%s, %s: prompt tokens of one image\n%s", kind, mdl, tokenTable(rows))
	if err != nil {
		t.Fatal(err)
	}
}

// ---- the arithmetic, with a provider that counts by a rule (this part always runs) ----

type countingProvider struct {
	reqs  []model.Request
	count func(w, h int) int // what it charges for an image
	mute  bool               // no usage
}

func (p *countingProvider) Name() string { return "counting" }

func (p *countingProvider) Complete(_ context.Context, req model.Request, _ func(model.Delta)) (*model.Response, error) {
	p.reqs = append(p.reqs, req)
	n := 21
	for _, imgs := range req.Images {
		for _, im := range imgs {
			n += p.count(im.Width, im.Height)
		}
	}
	if p.mute {
		n = 0
	}
	cached := 10 // part of the prompt tokens (D54)
	return &model.Response{Message: agui.Message{Role: agui.RoleAssistant, Content: "ok"}, StopReason: model.StopEnd, Usage: model.Usage{PromptTokens: n, CachedTokens: &cached, CompletionTokens: 1}}, nil
}

func TestTheTableOfImageTokens(t *testing.T) {
	p := &countingProvider{count: func(w, h int) int { return w*h/1000 + 32 }} // a model that takes 1000 pixels to a token, against the estimate's 784
	rows, err := measureImageTokens(context.Background(), p, "m", model.ImagePolicy{Vision: true}, tokenSizes)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 || len(p.reqs) != 12 {
		t.Fatalf("%d rows, %d requests", len(rows), len(p.reqs))
	}
	for i, r := range rows {
		with, without := p.reqs[2*i], p.reqs[2*i+1]
		if len(with.Images["u1"]) != 1 || len(without.Images) != 0 || with.Messages[0].Content != without.Messages[0].Content || with.Instructions != without.Instructions || with.MaxOutputTokens != without.MaxOutputTokens {
			t.Fatalf("row %d: the two requests differ by more than the image", i)
		}
		im := with.Images["u1"][0]
		if _, ok := im.DataURL(); !ok || im.Width != tokenSizes[i].X || im.Height != tokenSizes[i].Y {
			t.Fatalf("row %d: %dx%d (%s), want it sent as it was made", i, im.Width, im.Height, im.MediaType)
		}
		px := r.W * r.H
		if r.Without != 21 || r.measured() != px/1000+32 {
			t.Errorf("row %d: %+v", i, r)
		}
		if want := max((px+783)/784+32, 256); r.Estimate != want {
			t.Errorf("row %d: estimate %d, want %d", i, r.Estimate, want)
		}
		if r.Floor != (i == 0) {
			t.Errorf("row %d: floor %v", i, r.Floor)
		}
		if v := r.pixelsPerToken(); i > 0 && (v < 990 || v > 1010) || i == 0 && v != 0 {
			t.Errorf("row %d: %.1f pixels per token fit, want 1000", i, v)
		}
	}
	table := tokenTable(rows)
	lines := strings.Split(strings.TrimSpace(table), "\n")
	if len(lines) != 7 || !strings.Contains(lines[1], "(the estimate is its minimum)") {
		t.Fatalf("%s", table)
	}
	for _, want := range []string{"1024x1024", "1080", "1370", "1.27"} { // 1048 + 32 measured, 1338 + 32 estimated
		if !strings.Contains(lines[4], want) {
			t.Errorf("the row of 1024x1024 lacks %q: %s", want, lines[4])
		}
	}
	// a provider that reports nothing is an error, not a row of zeros
	if rows, err := measureImageTokens(context.Background(), &countingProvider{count: p.count, mute: true}, "m", model.ImagePolicy{Vision: true}, tokenSizes[:1]); err == nil || len(rows) != 0 {
		t.Fatalf("%v %v", rows, err)
	}
	// an image that costs nothing (a server that drops it) has no ratio and no fit
	if s := tokenTable([]tokenRow{{W: 512, H: 512, With: 21, Without: 21, Estimate: 367}}); !strings.Contains(s, "-  -") {
		t.Fatalf("%s", s)
	}
}
