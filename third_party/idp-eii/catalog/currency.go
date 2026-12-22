package catalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// currencies.json is the one table of the currencies a surface may show as bare integers in minor units, with the number
// of decimal digits of the minor unit (ISO 4217; ADR-0001 D30). Consumers outside Go read the same file. It is
// deliberately small: add a code when a release needs it, from the standard, not from a library's display defaults.
//
//go:embed currencies.json
var currenciesJSON []byte

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

var minorDigits = func() map[string]int {
	table, err := parseCurrencies(currenciesJSON)
	if err != nil {
		panic("catalog: currencies.json: " + err.Error())
	}
	return table
}()

// MinorDigits returns the number of decimal digits of the minor unit of the ISO 4217 code currency, and false (with 0)
// for a code that is not in the table. The code is matched exactly: upper case.
func MinorDigits(currency string) (int, bool) {
	d, ok := minorDigits[currency]
	return d, ok
}

// parseCurrencies reads {"version": 1, "minorDigits": {code: 0|2|3, ...}} and nothing else: exactly those two keys, no
// key twice, at least one code, no text after the object.
func parseCurrencies(raw []byte) (map[string]int, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var table map[string]int
	version := false
	err := members(d, func(key string) error {
		switch key {
		case "version":
			if v, err := d.Token(); err != nil || v != json.Number("1") {
				return errors.New("version is not 1")
			}
			version = true
			return nil
		case "minorDigits":
			table = map[string]int{}
			return members(d, func(code string) error {
				if !currencyCode.MatchString(code) {
					return fmt.Errorf("%q is not a currency code", code)
				}
				v, err := d.Token()
				digits, ok := map[any]int{json.Number("0"): 0, json.Number("2"): 2, json.Number("3"): 3}[v]
				if err != nil || !ok {
					return fmt.Errorf("%s: digits are not 0, 2 or 3", code)
				}
				table[code] = digits
				return nil
			})
		}
		return fmt.Errorf("unknown key %q", key)
	})
	if err != nil {
		return nil, err
	}
	if !version || len(table) == 0 {
		return nil, errors.New("version or minorDigits is missing")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("text after the object")
	}
	return table, nil
}

// members reads one JSON object from d, calling value for each key to read that key's value; a repeated key is an error.
func members(d *json.Decoder, value func(key string) error) error {
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errors.New("not an object")
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		key, ok := t.(string)
		if err != nil || !ok || seen[key] {
			return errors.New("invalid or repeated key")
		}
		seen[key] = true
		if err := value(key); err != nil {
			return err
		}
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return errors.New("unterminated object")
	}
	return nil
}
