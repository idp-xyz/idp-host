package credential

import (
	"bytes"
	"testing"
)

// D174: provider state is sealed with a key derived for the tenant, and bound to its row by additional data.
func TestADerivedBoxSealsWithAdditionalDataAndOpensOnlyWithTheSame(t *testing.T) {
	base, _ := NewBox(bytes.Repeat([]byte{7}, 32))
	a, err := base.Derive("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := base.Derive("tenant-b")
	sealed, err := a.SealAD([]byte("reasoning"), []byte("t\x00thread\x00m1"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.OpenAD(sealed, []byte("t\x00thread\x00m1")); err != nil || string(got) != "reasoning" {
		t.Fatalf("%q %v", got, err)
	}
	for name, open := range map[string]func() ([]byte, error){
		"another message": func() ([]byte, error) { return a.OpenAD(sealed, []byte("t\x00thread\x00m2")) },
		"another tenant":  func() ([]byte, error) { return b.OpenAD(sealed, []byte("t\x00thread\x00m1")) },
		"no data":         func() ([]byte, error) { return a.OpenAD(sealed, nil) },
		"the base key":    func() ([]byte, error) { return base.OpenAD(sealed, []byte("t\x00thread\x00m1")) },
		"too short":       func() ([]byte, error) { return a.OpenAD([]byte("x"), nil) },
	} {
		if _, err := open(); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if bytes.Contains(sealed, []byte("reasoning")) {
		t.Error("plaintext in the sealed value")
	}
}
