package guard

import "testing"

// D279 (design v2, appendix 2, item 1): a file is refused whole when a redaction finds anything in it, which costs far more than masking a chat message. So the
// redactions of a delivered file use precise rules: a phone number is one of three shapes and a card number has a known issuer, a known grouping and a valid
// check digit, and neither has a digit next to it. The chat's redaction is not changed.
func TestTheRedactionsOfAFileAreAsPreciseAsTheDesignSays(t *testing.T) {
	o, err := NewOutput(nil, nil, []string{RedactEmail, RedactPhone, RedactCard})
	if err != nil {
		t.Fatal(err)
	}
	hit := map[string]string{
		"an e-mail":                       "mail bob@example.com now",
		"a +86 number":                    "call +86 138 0013 8000 today",
		"a +44 number with brackets":      "tel +44 (0)20 7946 0958",
		"a number with a plus, hyphens":   "+1-415-555-0132",
		"a mobile number as one run":      "13800138000",
		"a mobile number in 3-4-4":        "138 0013 8000",
		"a mobile number with hyphens":    "138-0013-8000",
		"a mobile number grouped 5-6":     "13800 138000",
		"a landline":                      "010-12345678",
		"a landline with four digits":     "0755-8888888",
		"a UnionPay test card 4-4-4-4":    "6222 0202 0000 1235",
		"a UnionPay card, one run":        "6222020200001235",
		"a Visa test card 4-4-4-4":        "4111 1111 1111 1111",
		"a Visa test card with hyphens":   "4111-1111-1111-1111",
		"a Mastercard test card":          "5555 5555 5555 4444",
		"a Mastercard 2-series test card": "2221 0000 0000 0009",
		"an Amex test card 4-6-5":         "3782 822463 10005",
		"an Amex card, one run":           "378282246310005",
		"a JCB test card":                 "3530 1113 3330 0000",
		"a Discover test card":            "6011 1111 1111 1117",
		"a card inside a longer chain":    "订单 20261216-0001 4111 1111 1111 1111 已付",
		"a mobile number after a date":    "2026-12-16 13800138000",
	}
	for name, text := range hit {
		if n := o.FileRedactHits(text); n == 0 {
			t.Errorf("must hit: %s: %q", name, text)
		}
	}
	miss := map[string]string{
		"an ISO date":                               "2026-12-16",
		"a date with a time":                        "2026-12-16 09:30:00",
		"a Chinese date":                            "2026年12月16日",
		"an order number":                           "订单号 20261216-0001",
		"a version string":                          "2052-12.1.0.17827",
		"a build number":                            "KSOProductBuildVer 2052-12.1.0.17827",
		"a 9-digit amount":                          "金额 123456789",
		"a 12-digit amount":                         "123456789012",
		"a 15-digit amount that is not a card":      "123456789012345",
		"a grouped amount":                          "1,234,567,890",
		"a 14-digit id of a record":                 "20261216123456",
		"a Luhn-valid number, unknown issuer":       "9111 1111 1111 1110",
		"a Luhn-valid 16-digit run, unknown issuer": "9999999999999995",
		"an 11-digit run that is not a mobile":      "20261216123",
		"ten digits":                                "1234567890",
		"a mobile number inside a longer run":       "813800138000",
		"a card inside a longer run":                "941111111111111112",
		"a card grouped 5-5-5":                      "41111 11111 11116",
		"a Visa number that fails its check digit":  "4111 1111 1111 1112",
		"a card grouped in pairs":                   "41 11 11 11 11 11 11 11",
		"a landline without its hyphen":             "01012345678x",
		"an invoice number":                         "INV-0123-45678901",
		"a page range":                              "第 3 页 共 9 页",
		"a percentage":                              "同比增长 12.5%",
		"a plus with twenty digits":                 "+12345678901234567890",
		"a plus with few digits":                    "+1234567",
		"a long number with dots":                   "1.2.3.4.5.6.7.8.9.10.11",
		"an IPv4 address":                           "192.168.100.200",
	}
	for name, text := range miss {
		if n := o.FileRedactHits(text); n != 0 {
			t.Errorf("must not hit: %s: %q", name, text)
		}
	}
	// only what the release asks for: with no redaction at all nothing hits
	none, _ := NewOutput(nil, nil, nil)
	if none.FileRedactHits("bob@example.com 4111 1111 1111 1111 13800138000") != 0 {
		t.Error("a release with no redaction was refused a file")
	}
	only, _ := NewOutput(nil, nil, []string{RedactEmail})
	if only.FileRedactHits("4111 1111 1111 1111 13800138000") != 0 || only.FileRedactHits("bob@example.com") == 0 {
		t.Error("the kinds of the release are not kept apart")
	}
	var nilOut *Output
	if nilOut.FileRedactHits("bob@example.com") != 0 {
		t.Error("a nil output")
	}
	// the chat's redaction is the same as before: a card with a grouping the file profile does not know is still masked there
	if _, n := o.Redact("5-5-5: 41111 11111 11111"); n == 0 {
		t.Error("the redaction of the chat was changed")
	}
}
