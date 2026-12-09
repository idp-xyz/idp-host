package config

import (
	"strings"
	"testing"

	"idp-host/internal/model"
)

const visionProvider = `providers:
  - name: local
    kind: openai
    baseUrl: http://127.0.0.1:1/v1
    external: false
    models:
      - {name: qwen-vl, contextWindow: 131072, vision: true}
      - {name: text-only, contextWindow: 131072}
`

func TestAVisionModelGetsTheDefaultsAndOthersCannotSee(t *testing.T) {
	f, err := load(t, visionProvider)
	if err != nil {
		t.Fatal(err)
	}
	mi := f.ModelImages()
	want := model.ImagePolicy{Vision: true, PixelsPerToken: 784, MaxTokens: 16384, MinTokens: 256, MaxPixels: 2_000_000}
	if mi["local/qwen-vl"] != want {
		t.Fatalf("%+v", mi["local/qwen-vl"])
	}
	if mi["local/text-only"].Vision || mi["local/unlisted"].Vision {
		t.Fatal("a model that is not declared to see cannot")
	}
	f, err = load(t, strings.Replace(visionProvider, "vision: true", "vision: true, imagePixelsPerToken: 1024, imageMaxTokens: 4096, imageMinTokens: 100, imageMaxPixels: 1000000", 1))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.ModelImages()["local/qwen-vl"]; got != (model.ImagePolicy{Vision: true, PixelsPerToken: 1024, MaxTokens: 4096, MinTokens: 100, MaxPixels: 1_000_000}) {
		t.Fatalf("%+v", got)
	}
	for name, set := range map[string]string{
		"pixels per token too small": "imagePixelsPerToken: 1",
		"pixels per token too large": "imagePixelsPerToken: 100000",
		"max tokens too large":       "imageMaxTokens: 5000000",
		"min above max":              "imageMinTokens: 5000, imageMaxTokens: 4096",
		"negative":                   "imageMinTokens: -1",
		"too few pixels":             "imageMaxPixels: 100",
		"too many pixels":            "imageMaxPixels: 500000000",
	} {
		if _, err := load(t, strings.Replace(visionProvider, "vision: true", "vision: true, "+set, 1)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// the image numbers mean nothing for a model that cannot see
	if _, err := load(t, strings.Replace(visionProvider, "{name: text-only,", "{name: text-only, imageMaxTokens: 100,", 1)); err == nil {
		t.Error("image settings without vision: true accepted")
	}
}

func TestVisionOnANonOpenAIKindFailsStartup(t *testing.T) {
	for _, kind := range []string{"anthropic", "gemini", "harness-worker"} {
		_, err := load(t, "providers:\n  - name: p\n    kind: "+kind+"\n    baseUrl: http://127.0.0.1:1\n    models:\n      - {name: m, vision: true}\n")
		if err == nil || !strings.Contains(err.Error(), "vision") {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if _, err := load(t, "providers:\n  - name: p\n    kind: openai\n    baseUrl: http://127.0.0.1:1/v1\n    models:\n      - {name: m, vision: true}\n"); err != nil {
		t.Fatal(err)
	}
	// a pattern entry cannot declare it either: vision is a property of a named model
	if _, err := load(t, "providers:\n  - name: p\n    kind: openai\n    baseUrl: http://127.0.0.1:1/v1\n    models:\n      - {match: 'qwen*', vision: true}\n"); err == nil {
		t.Error("vision on a match entry accepted")
	}
}

func TestImagesLimitsHaveDefaultsAndRanges(t *testing.T) {
	f, err := load(t, visionProvider)
	if err != nil {
		t.Fatal(err)
	}
	im := f.ImageLimits()
	if im.MaxBytes != 5<<20 || im.MaxPixels != 25_000_000 || im.MaxSide != 8192 || im.MaxDecodeBytes != 192<<20 || im.MaxOutputBytes != 2<<20 || im.MaxPerRun != 4 || im.MaxRunBytes != 20<<20 {
		t.Fatalf("%+v", im)
	}
	f, err = load(t, visionProvider+"images: {maxBytes: 1048576, maxPixels: 4000000, maxSide: 4096, maxDecodeBytes: 100000000, maxOutputBytes: 1048576, maxPerRun: 2, maxRunBytes: 4194304}\n")
	if err != nil {
		t.Fatal(err)
	}
	if im := f.ImageLimits(); im.MaxBytes != 1<<20 || im.MaxPixels != 4_000_000 || im.MaxSide != 4096 || im.MaxDecodeBytes != 100_000_000 || im.MaxOutputBytes != 1<<20 || im.MaxPerRun != 2 || im.MaxRunBytes != 4<<20 {
		t.Fatalf("%+v", im)
	}
	for name, set := range map[string]string{
		"bytes too small":  "maxBytes: 100",
		"bytes too large":  "maxBytes: 1000000000",
		"pixels too small": "maxPixels: 10",
		"pixels too large": "maxPixels: 100000000000",
		"side too small":   "maxSide: 2",
		"side too large":   "maxSide: 100000",
		"decode too small": "maxDecodeBytes: 1000",
		"decode too large": "maxDecodeBytes: 100000000000",
		"output too large": "maxOutputBytes: 1000000000",
		"per run zero is the default, eleven is too many": "maxPerRun: 11",
		"per run negative":                "maxPerRun: -1",
		"run bytes too large":             "maxRunBytes: 10000000000",
		"one image above the run's total": "maxBytes: 8388608, maxRunBytes: 4194304",
		"an output above the run's total": "maxOutputBytes: 8388608, maxRunBytes: 4194304",
		"unknown key":                     "maxMegabytes: 4",
	} {
		if _, err := load(t, visionProvider+"images: {"+set+"}\n"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestHostStartsWithoutViewURL(t *testing.T) {
	// no files section at all, and a vision model: it starts, with nothing to fetch from
	f, err := load(t, visionProvider)
	if err != nil {
		t.Fatal(err)
	}
	if f.Files.ViewURL != "" {
		t.Fatalf("%+v", f.Files)
	}
	f, err = load(t, visionProvider+"files: {externalModelCeiling: confidential}\n")
	if err != nil || f.Files.ViewURL != "" || f.Files.ExternalModelCeiling != "confidential" {
		t.Fatalf("%+v %v", f.Files, err)
	}
	f, err = load(t, visionProvider+"files: {viewUrl: 'https://workspace:8561/internal/v1/files', viewCaFile: /etc/ca.pem}\n")
	if err != nil || f.Files.ViewURL != "https://workspace:8561/internal/v1/files" || f.Files.ViewCAFile != "/etc/ca.pem" || f.Files.ViewInsecure {
		t.Fatalf("%+v %v", f.Files, err)
	}
	// plain http only when the operator says so, and the url must be one
	if _, err := load(t, visionProvider+"files: {viewUrl: 'http://workspace:8561/internal/v1/files'}\n"); err == nil {
		t.Error("plain http without viewInsecure accepted")
	}
	if f, err = load(t, visionProvider+"files: {viewUrl: 'http://workspace:8561/internal/v1/files', viewInsecure: true}\n"); err != nil || !f.Files.ViewInsecure {
		t.Fatalf("%+v %v", f.Files, err)
	}
	for _, bad := range []string{"workspace:8561", "ftp://workspace/x", "https://u:p@workspace/x", "https://workspace/x?a=b", "https://workspace/x#f", "https://"} {
		if _, err := load(t, visionProvider+"files: {viewUrl: '"+bad+"'}\n"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
