package guard

import (
	"strings"
	"testing"
)

func outputOf(t *testing.T, patterns ...string) *Output {
	t.Helper()
	o, err := NewOutput(patterns, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// D236: the patterns see the text as written, without the characters that are not shown, and in NFKC form; the text itself is never changed.
func TestLookalikesAndInvisiblesAreFolded(t *testing.T) {
	o := outputOf(t, "J2BLOCK", "が")
	blocked := map[string]string{
		"a zero-width space":      "J2BL\u200bOCK",
		"a soft hyphen":           "J2BL\u00adOCK",
		"a word joiner and a BOM": "J2\u2060BL\ufeffOCK",
		"a bidi control":          "J2BL\u202eOCK",
		"a tag character":         "J2BL\U000E0041OCK",
		"full-width letters":      "Ｊ２ＢＬＯＣＫ",
		"plain":                   "J2BLOCK",
		"kana and a combining mark after a zero-width space": "か\u200b\u3099",
		"kana with a combining mark":                         "か\u3099",
		"the same, spread by two invisibles":                 "か\u200b\u2060\u3099",
	}
	for name, text := range blocked {
		if o.Check(text) == "" {
			t.Errorf("%s: %q passed", name, text)
		}
	}
	for name, text := range map[string]string{"a space in the word": "J2 BLOCK", "another word": "J2BLOCKS"[:6], "plain": "hello", "emoji with a joiner": "👨\u200d👩"} {
		if rule := o.Check(text); rule != "" {
			t.Errorf("%s: %q was blocked by %s", name, text, rule)
		}
	}
	// what is checked is a form of the text: the text is the caller's, untouched
	text := "ＪＢ，ＬＯ\u200bＣＫ"
	if StripInvisible(text) != "ＪＢ，ＬＯＣＫ" || Fold(text) != "JB,LOCK" {
		t.Errorf("%q %q", StripInvisible(text), Fold(text))
	}
	if StripInvisible("plain") != "plain" || StripInvisible("\u200b\u202e") != "" {
		t.Error("StripInvisible")
	}
}

// D241: the stream's check sees the whole text, in all three forms, and the normalisation is incremental: every byte is normalised once.
func TestTheStreamCheckSeesTheWholeTextAndNormalisesEachByteOnce(t *testing.T) {
	o := outputOf(t, "J2BLOCK", `(?s)START.{900}END`)
	s := o.NewStream()
	for _, d := range []string{"J2", "B", "L\u200b", "O", "CK"} { // a word split by the stream and an invisible
		if rule := s.Add(d); rule != "" {
			if d != "CK" {
				t.Fatalf("blocked early by %s at %q", rule, d)
			}
			return
		}
	}
	t.Fatal("the split word was not caught")
}

func TestALongDistancePatternIsCaughtInAStreamedAnswer(t *testing.T) {
	o := outputOf(t, `(?s)START.{900}END`)
	s := o.NewStream()
	if s.Add("START") != "" {
		t.Fatal()
	}
	for i := 0; i < 90; i++ {
		if s.Add(strings.Repeat("x", 10)) != "" {
			t.Fatalf("early at %d", i)
		}
	}
	if s.Add("END") == "" {
		t.Fatal("a pattern that spans the whole answer was not caught: the check must see the full text")
	}
	// the same text with the invisibles inside is caught the same way
	s = o.NewStream()
	s.Add("ST\u200bART")
	s.Add(strings.Repeat("x", 900))
	if s.Add("E\u200bND") == "" {
		t.Fatal("not caught with invisibles")
	}
}

func TestTheNormalisationOfAStreamIsLinear(t *testing.T) {
	o := outputOf(t, "NEVERMATCHED")
	s := o.NewStream()
	total := 0
	for i := 0; i < 4000; i++ {
		d := strings.Repeat("ａ", 20) // full-width letters: they change under NFKC
		total += len(d)
		if s.Add(d) != "" {
			t.Fatal()
		}
	}
	if got := s.NormalisedBytes(); got > 2*total {
		t.Fatalf("%d bytes went through NFKC for %d bytes of text: the whole text is normalised again at every delta", got, total)
	}
}

// D241: the NFKC form of a stream is made as the pieces arrive, so a word written in full-width letters and spread over pieces is the word.
func TestAStreamedFullWidthWordIsCaught(t *testing.T) {
	o := outputOf(t, "ABC")
	s := o.NewStream()
	if s.Add("\uff21\uff22") != "" {
		t.Fatal("early")
	}
	if s.Add("\uff23") == "" {
		t.Fatal("a full-width word split over two pieces was not caught")
	}
}

// D258: the three forms of a stream are the same bytes for plain text, and the patterns are run over one copy of it, not three.
func TestAPlainStreamIsScannedOnceAndATextWithAnInvisibleInAllItsForms(t *testing.T) {
	o := outputOf(t, "J2BLOCK")
	s := o.NewStream()
	total := 0
	for i := 0; i < 50; i++ {
		s.Add("plain words ")
		total += (i + 1) * len("plain words ")
	}
	if s.ScannedBytes() != total {
		t.Errorf("scanned %d bytes, the text is %d in one copy", s.ScannedBytes(), total)
	}
	s = o.NewStream()
	s.Add("a\u200bb ")
	s.Add("c")
	if s.ScannedBytes() <= len("a\u200bb c") {
		t.Error("the stripped form was not looked at")
	}
	if s.Add("J2BLOCK") == "" {
		t.Error("not caught")
	}
}
