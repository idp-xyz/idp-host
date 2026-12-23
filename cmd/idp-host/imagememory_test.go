package main

import (
	"math"
	"strings"
	"testing"

	"idp-host/internal/config"
)

// D344: more workers than the process has memory for, when each holds the images of a run, is said at the start and not by the kernel.
func TestTheImagesOfAllWorkersMustFitTheMemoryLimit(t *testing.T) {
	seeing := func() *config.File {
		return &config.File{Files: &config.Files{ViewURL: "https://workspace/internal/v1/files"},
			Providers: []config.Provider{{Name: "p", Kind: "openai", Models: []config.Model{{Name: "m", Vision: true}}}}}
	}
	const mib = 1 << 20
	// the defaults: 39 MiB a run and 192 MiB for the one decode
	for _, c := range []struct {
		workers int
		limit   int64
		ok      bool
	}{{2, 768 * mib, true}, {4, 768 * mib, true}, {5, 768 * mib, false}, {2, 540 * mib, true}, {2, 539 * mib, false}, {64, math.MaxInt64, true}} {
		err := checkImageMemory(seeing(), c.workers, c.limit)
		if (err == nil) != c.ok {
			t.Errorf("%d workers in %d MiB: %v", c.workers, c.limit/mib, err)
		}
	}
	err := checkImageMemory(seeing(), 8, 768*mib)
	for _, want := range []string{"8 workers", "39 MiB", "192 MiB", "504 MiB", "384 MiB", "GOMEMLIMIT", "768 MiB", "IDP_HOST_WORKERS", "images."} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal does not name %q: %v", want, err)
		}
	}
	// the operator's own limits are what is counted: larger images, or more of them, need more
	cfg := seeing()
	cfg.Images = &config.Images{MaxOutputBytes: 5 * mib}
	if checkImageMemory(cfg, 4, 768*mib) == nil {
		t.Error("images of 5 MiB each were counted as the default's")
	}
	cfg.Images = &config.Images{MaxPerRun: 10, MaxRunBytes: 8 * mib}
	if err := checkImageMemory(cfg, 4, 768*mib); err != nil {
		t.Errorf("the images of a run are at most maxRunBytes together: %v", err)
	}
	cfg.Images = &config.Images{MaxDecodeBytes: 512 * mib}
	if checkImageMemory(cfg, 1, 768*mib) == nil {
		t.Error("the ceiling of the decode was not counted")
	}
	// a HOST that shows no image holds none, whatever its workers
	blind := seeing()
	blind.Providers[0].Models[0].Vision = false
	noURL := seeing()
	noURL.Files.ViewURL = ""
	for name, cfg := range map[string]*config.File{"no model that sees": blind, "nowhere to fetch from": noURL, "no configuration": {Files: &config.Files{}}} {
		if err := checkImageMemory(cfg, 64, 256*mib); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
