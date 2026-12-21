package harness

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"idp-host/internal/guard"
	"os"
	"strings"
	"testing"
)

// The shared vectors of the file-name rules (platform docs/adr/name-vectors-design.md). testdata/names.json is a byte-for-byte copy of idp-sandbox's
// internal/files/testdata/names.json, which that repository generates from its implementation; tools/platform.py check compares the copies.

type sharedNames struct {
	NotShown [][2]int `json:"notShown"`
	SafeName []struct {
		InHex, OutHex, Note string
	} `json:"safeName"`
	ExportName []struct {
		InHex  string `json:"inHex"`
		Ext    string `json:"ext"`
		OutHex string `json:"outHex"`
		Note   string `json:"note"`
	} `json:"exportName"`
}

func readSharedNames(t *testing.T) sharedNames {
	t.Helper()
	raw, err := os.ReadFile("testdata/names.json")
	if err != nil {
		t.Fatal(err)
	}
	var f sharedNames
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func unhexName(t *testing.T, h string) string {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestTheNotShownSetIsTheSharedOne (N1): over every code point, the characters this repository takes out of a name are the shared set.
func TestTheNotShownSetIsTheSharedOne(t *testing.T) {
	f := readSharedNames(t)
	inFile := func(cp int) bool {
		for _, iv := range f.NotShown {
			if cp >= iv[0] && cp <= iv[1] {
				return true
			}
		}
		return false
	}
	var diff []string
	for cp := 0; cp <= 0x10FFFF; cp++ {
		if cp >= 0xD800 && cp <= 0xDFFF {
			continue
		}
		if mine := guard.NotShown(rune(cp)); mine != inFile(cp) {
			diff = append(diff, fmt.Sprintf("U+%04X (this repository drops it: %v, the shared file: %v)", cp, mine, inFile(cp)))
		}
	}
	if len(diff) > 0 {
		if len(diff) > 20 {
			diff = append(diff[:20], fmt.Sprintf("... and %d more", len(diff)-20))
		}
		t.Fatalf("the not-shown set differs from names.json:\n%s", strings.Join(diff, "\n"))
	}
}

// TestSafeNameFollowsTheSharedVectors (N2).
func TestSafeNameFollowsTheSharedVectors(t *testing.T) {
	for _, v := range readSharedNames(t).SafeName {
		if got := safeName(unhexName(t, v.InHex)); got != unhexName(t, v.OutHex) {
			t.Errorf("SafeName(%s) = %x, want %s (%s)", v.InHex, got, v.OutHex, v.Note)
		}
	}
}

// TestExportNameFollowsTheSharedVectors (N3): exportName is idp-sandbox's ExportName, rule for rule.
func TestExportNameFollowsTheSharedVectors(t *testing.T) {
	for _, v := range readSharedNames(t).ExportName {
		if got := exportName(unhexName(t, v.InHex), v.Ext); got != unhexName(t, v.OutHex) {
			t.Errorf("exportName(%s, %q) = %x, want %s (%s)", v.InHex, v.Ext, got, v.OutHex, v.Note)
		}
	}
}
