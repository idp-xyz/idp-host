package guard

// D279 (design v2, appendix 2, item 1): the redactions of a delivered file.
//
// In a chat message a redaction masks what it finds, which costs nothing when it is wrong. In a file it refuses the whole file, which costs a great deal, so a
// file is held to precise rules, and the chat's rules (Redact) are not changed. A phone number is one of three shapes (a "+" and a country code; a mainland
// mobile number; a mainland landline with its hyphen); a card number has a grouping the issuers use, a known issuer prefix and a valid check digit; neither has
// a digit next to it. The residual: a local number of another country without a "+", and a card of an issuer that is not listed, are masked in a chat and can
// be in a file.

import (
	"regexp"
	"strings"
)

var (
	// plusPhoneRE: a plus, a country code and the number, with spaces, hyphens, dots and brackets between the digits.
	plusPhoneRE = regexp.MustCompile(`\+\d[\d \-.()]{6,24}\d`)
	// digitChainRE: runs of digits, each separated from the next by one space or one hyphen.
	digitChainRE = regexp.MustCompile(`\d+(?:[ \-]\d+)*`)
	groupRE      = regexp.MustCompile(`\d+`)
)

// FileRedactHits counts what the release's redactions find in the text of a delivered file, by the precise rules of a file. Nothing is rewritten.
func (o *Output) FileRedactHits(text string) int {
	if o == nil || len(o.redact) == 0 {
		return 0
	}
	n := 0
	for _, r := range o.redact {
		switch r {
		case RedactEmail:
			n += len(emailRE.FindAllStringIndex(text, -1))
		case RedactPhone:
			n += filePhoneHits(text)
		case RedactCard:
			n += fileCardHits(text)
		}
	}
	return n
}

func digitCount(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

// chain is a run of digit groups, each joined to the next by one space or one hyphen, and what joined them.
type chain struct {
	groups []string
	seps   []byte // seps[i] joins groups[i] and groups[i+1]
	before byte   // the character before the chain, 0 at the start of the text
}

func chainsOf(text string) []chain {
	var out []chain
	for _, loc := range digitChainRE.FindAllStringIndex(text, -1) {
		s := text[loc[0]:loc[1]]
		var c chain
		if loc[0] > 0 {
			c.before = text[loc[0]-1]
		}
		for _, g := range groupRE.FindAllStringIndex(s, -1) {
			c.groups = append(c.groups, s[g[0]:g[1]])
			if g[1] < len(s) {
				c.seps = append(c.seps, s[g[1]])
			}
		}
		out = append(out, c)
	}
	return out
}

func filePhoneHits(text string) int {
	n := 0
	for _, loc := range plusPhoneRE.FindAllStringIndex(text, -1) {
		if d := digitCount(text[loc[0]:loc[1]]); d >= 8 && d <= 17 { // a country code of one to three digits, then seven to fourteen
			n++
		}
	}
	for _, c := range chainsOf(text) {
		n += c.phones()
	}
	return n
}

// phones counts the mobile and landline numbers in a chain: a window of whole groups that is a number, with a non-digit (the chain's end) on both sides.
func (c chain) phones() int {
	n := 0
	for i := range c.groups {
		joined := ""
		for j := i; j < len(c.groups); j++ {
			joined += c.groups[j]
			if len(joined) > 11 {
				break
			}
			if len(joined) == 11 && joined[0] == '1' && joined[1] >= '3' && joined[1] <= '9' { // a mainland mobile number, in any grouping
				n++
				break
			}
		}
	}
	// a landline: the first two groups of a chain, joined by a hyphen: 0 and two or three digits, then seven or eight
	// (not after a letter, a digit, a hyphen or an underscore: INV-0123-45678901 is an invoice number)
	if len(c.groups) >= 2 && c.seps[0] == '-' && !(c.before >= 'A' && c.before <= 'Z' || c.before >= 'a' && c.before <= 'z' || c.before == '-' || c.before == '_') {
		a, b := c.groups[0], c.groups[1]
		if a[0] == '0' && (len(a) == 3 || len(a) == 4) && (len(b) == 7 || len(b) == 8) {
			n++
		}
	}
	return n
}

func fileCardHits(text string) int {
	n := 0
	for _, c := range chainsOf(text) {
		for i := range c.groups {
			for j := i; j < len(c.groups); j++ {
				if isCardWindow(c.groups[i : j+1]) {
					n++
					break
				}
			}
		}
	}
	return n
}

// isCardWindow: 13 to 19 digits, one run or groups the issuers use (fours with a last group of one to four; an American Express card in 4-6-5), an issuer
// prefix that is known, and a valid check digit.
func isCardWindow(groups []string) bool {
	digits := strings.Join(groups, "")
	if len(digits) < 13 || len(digits) > 19 || !knownIssuer(digits) || !luhn(digits) {
		return false
	}
	switch len(groups) {
	case 1:
		return true
	case 3:
		if len(groups[0]) == 4 && len(groups[1]) == 6 && len(groups[2]) == 5 {
			return true
		}
	}
	for i, g := range groups {
		if i < len(groups)-1 && len(g) != 4 || i == len(groups)-1 && (len(g) < 1 || len(g) > 4) {
			return false
		}
	}
	return true
}

// knownIssuer: UnionPay 62, Visa 4, Mastercard 51-55 and 2221-2720, American Express 34 and 37, JCB 3528-3589, Discover 6011 and 65.
func knownIssuer(d string) bool {
	p := func(n int) int {
		v := 0
		for i := 0; i < n; i++ {
			v = v*10 + int(d[i]-'0')
		}
		return v
	}
	switch {
	case strings.HasPrefix(d, "62"), strings.HasPrefix(d, "4"), strings.HasPrefix(d, "34"), strings.HasPrefix(d, "37"), strings.HasPrefix(d, "6011"), strings.HasPrefix(d, "65"):
		return true
	case p(2) >= 51 && p(2) <= 55, p(4) >= 2221 && p(4) <= 2720, p(4) >= 3528 && p(4) <= 3589:
		return true
	}
	return false
}
