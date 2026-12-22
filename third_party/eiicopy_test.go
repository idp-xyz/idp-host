package thirdparty

// The copy of idp-eii is byte for byte what its manifest says (design docs/adr/host-surface-handler-design.md 2.1, ADR-0001 D298).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheEIICopyMatchesItsManifest(t *testing.T) {
	raw, err := os.ReadFile("idp-eii/SOURCE")
	if err != nil {
		t.Fatal(err)
	}
	commit, want := "", map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		switch f := strings.Fields(line); {
		case strings.HasPrefix(line, "#"):
		case len(f) == 2 && f[0] == "commit":
			commit = f[1]
		case len(f) == 2 && len(f[0]) == 64:
			want[f[1]] = f[0]
		default:
			t.Fatalf("SOURCE line %q", line)
		}
	}
	if len(commit) != 40 || len(want) == 0 {
		t.Fatalf("SOURCE names commit %q and %d files", commit, len(want))
	}
	got := map[string]bool{}
	err = filepath.WalkDir("idp-eii", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, "idp-eii"+string(filepath.Separator)))
		if rel == "SOURCE" {
			return nil
		}
		if !d.Type().IsRegular() {
			t.Errorf("%s is not a regular file", rel)
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if want[rel] != hex.EncodeToString(sum[:]) {
			t.Errorf("%s differs from the manifest (or is not listed)", rel)
		}
		got[rel] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range want {
		if !got[name] {
			t.Errorf("%s is in the manifest and not in the copy", name)
		}
	}
	t.Run("equals the checkout", func(t *testing.T) {
		const checkout = "../../idp-eii"
		if exec.Command("git", "-C", checkout, "cat-file", "-e", commit+"^{commit}").Run() != nil {
			t.Skipf("no idp-eii checkout with commit %s at %s: only the manifest was verified", commit, checkout)
		}
		for name := range want {
			theirs, err := exec.Command("git", "-C", checkout, "show", commit+":"+name).Output()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			ours, _ := os.ReadFile(filepath.Join("idp-eii", name))
			if !bytes.Equal(theirs, ours) {
				t.Errorf("%s differs from idp-eii %s", name, commit)
			}
		}
	})
}
