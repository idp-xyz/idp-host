package main

import (
	"time"

	"idp-host/internal/api"
	"idp-host/internal/config"
	"idp-host/internal/harness"
	"idp-host/internal/imagein"
)

// imageConfig maps the configuration's images and files.view* onto what the harness needs to show images (D202-D204). With no files.viewUrl
// the harness has nothing to fetch from: every image is refused as unavailable, and the HOST starts as before.
func imageConfig(cfg *config.File, files api.FilePolicy) (harness.ImageConfig, error) {
	im := cfg.ImageLimits()
	out := harness.ImageConfig{
		ViewURL:  cfg.Files.ViewURL,
		Insecure: cfg.Files.ViewInsecure,
		Limits: imagein.Limits{MaxBytes: im.MaxBytes, MaxPixels: im.MaxPixels, MaxSide: im.MaxSide, MaxDecodeBytes: im.MaxDecodeBytes,
			MaxOutputBytes: im.MaxOutputBytes}, // (OutMaxPixels is the smallest imageMaxPixels of the models that see, set per run)
		MaxPerRun:    im.MaxPerRun,
		MaxRunBytes:  im.MaxRunBytes,
		FetchTimeout: 60 * time.Second,
		Prepare:      imagein.Prepare,
		Screen:       files,
	}
	if out.ViewURL != "" {
		c, err := harness.NewImageClient(cfg.Files.ViewCAFile, 30*time.Second)
		if err != nil {
			return out, err
		}
		out.HTTP = c
	}
	return out, nil
}
