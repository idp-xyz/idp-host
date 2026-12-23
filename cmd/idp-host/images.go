package main

import (
	"fmt"
	"math"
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

// checkImageMemory refuses to start a HOST whose workers can together hold more of images than the process has memory for (ADR-0001 D344): raising
// IDP_HOST_WORKERS is how it gets there, and the kernel's answer would be a pod killed in the middle of the runs of every member. limit is the Go
// runtime's memory limit (GOMEMLIMIT; math.MaxInt64 when there is none: nothing is known, so nothing is refused). It is the one number about memory the
// process is really given: the container's limit is above it and is not the Go heap's to use, and a setting of our own would be one more to keep equal to it.
//
// A run holds at most one fetched image and its encoding while it prepares them one after another, and then the base64 text of all it sends, three
// times over at the worst moment: held for the claim, in the data URLs, in the request's body. One decode runs at a time in the whole process. Half
// of the limit is left to everything else: the threads, the tool results, the answers.
func checkImageMemory(cfg *config.File, workers int, limit int64) error {
	if workers <= 0 || limit == math.MaxInt64 || cfg.Files == nil || cfg.Files.ViewURL == "" || len(cfg.ModelImages()) == 0 {
		return nil // no image is ever fetched here, or no limit is set
	}
	im := cfg.ImageLimits()
	sent := min(int64(im.MaxPerRun)*im.MaxOutputBytes, im.MaxRunBytes)
	run := im.MaxBytes + im.MaxOutputBytes + 3*(sent*4/3)
	need, room := int64(workers)*run+im.MaxDecodeBytes, limit/2
	if need <= room {
		return nil
	}
	mib := func(n int64) int64 { return (n + 1<<20 - 1) >> 20 }
	return fmt.Errorf("the images of the runs may need too much memory: %d workers x %d MiB of images a run + %d MiB for decoding one = %d MiB, and half of GOMEMLIMIT (%d MiB) is %d MiB: lower IDP_HOST_WORKERS or the limits under images., or raise GOMEMLIMIT together with the container's memory limit",
		workers, mib(run), mib(im.MaxDecodeBytes), mib(need), limit>>20, room>>20)
}
