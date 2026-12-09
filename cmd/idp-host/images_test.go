package main

import (
	"os"
	"path/filepath"
	"testing"

	"idp-host/internal/api"
	"idp-host/internal/config"
)

func loadCfg(t *testing.T, yaml string) *config.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "host.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestTheImageConfigIsTheConfigurationsImagesOntoImageinLimits(t *testing.T) {
	cfg := loadCfg(t, "providers:\n  - {name: p, kind: openai, baseUrl: 'http://127.0.0.1:1/v1', models: [{name: m, vision: true, imageMaxPixels: 1000000}]}\nimages: {maxBytes: 1048576, maxPixels: 4000000, maxSide: 4096, maxDecodeBytes: 100000000, maxOutputBytes: 1048576, maxPerRun: 2, maxRunBytes: 4194304}\nfiles: {viewUrl: 'http://ws:8561/internal/v1/files', viewInsecure: true}\n")
	ic, err := imageConfig(cfg, api.FilePolicy{})
	if err != nil {
		t.Fatal(err)
	}
	l := ic.Limits
	if l.MaxBytes != 1<<20 || l.MaxPixels != 4_000_000 || l.MaxSide != 4096 || l.MaxDecodeBytes != 100_000_000 || l.MaxOutputBytes != 1<<20 || ic.MaxPerRun != 2 || ic.MaxRunBytes != 4<<20 {
		t.Fatalf("%+v", ic)
	}
	if ic.ViewURL != "http://ws:8561/internal/v1/files" || !ic.Insecure || ic.HTTP == nil || ic.Prepare == nil || ic.Screen == nil {
		t.Fatalf("%+v", ic)
	}
	if got := cfg.ModelImages()["p/m"].MaxPixels; got != 1_000_000 {
		t.Fatalf("%d", got)
	}
	// no viewUrl: it starts, with nothing to fetch from
	ic, err = imageConfig(loadCfg(t, "providers: []\n"), api.FilePolicy{})
	if err != nil || ic.ViewURL != "" || ic.HTTP != nil || ic.MaxPerRun != 4 || ic.MaxRunBytes != 20<<20 {
		t.Fatalf("%+v %v", ic, err)
	}
}
