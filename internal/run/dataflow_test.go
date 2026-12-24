package run_test

import (
	"strings"
	"testing"

	"idp-host/internal/run"
)

// D348: what is internal is said by the names of the tools whose results are public and by nothing else.
func TestWhatCountsAsAnInternalCall(t *testing.T) {
	public := []string{"web__*", "browser__*"}
	for _, c := range []struct {
		tool     string
		frontend bool
		want     bool
	}{
		{"web__web_search", false, false},
		{"browser__browser_follow", false, false},
		{"github__issue_read", false, true}, // sends content out, and its results may be private
		{"thirdparty__list_orders", false, true},
		{"sandbox__sandbox_run", false, true},
		{"knowledge__search", false, true},
		{"knowledge__read", false, true},
		{"agent__browse", false, true},
		{"resource__read", false, true},
		{"web__x", true, true}, // the caller chose this name
	} {
		if got := run.InternalCall(public, c.tool, c.frontend); got != c.want {
			t.Errorf("%s (frontend %v): internal %v", c.tool, c.frontend, got)
		}
	}
	// what the HOST serves is internal whatever the list says; with no list everything is
	for _, tool := range []string{"knowledge__search", "agent__a", "resource__read"} {
		if !run.InternalCall([]string{"knowledge__*", "agent__*", "resource__*"}, tool, false) {
			t.Errorf("%s was listed as public and believed", tool)
		}
	}
	if !run.InternalCall(nil, "web__web_search", false) {
		t.Error("without the list no result is known to be public")
	}
}

// D353: a stored value this version does not know, or none at all, counts as marked.
func TestTheStoredMarkIsReadClosed(t *testing.T) {
	for stored, want := range map[string]string{run.InternalNone: "", "": run.InternalUnknown, "Clean": run.InternalUnknown, "something a later version writes": run.InternalUnknown,
		run.InternalAttachments: run.InternalAttachments, run.InternalContext: run.InternalContext, run.InternalRefresh: run.InternalRefresh, run.InternalExecution: run.InternalExecution,
		run.InternalPeer: run.InternalPeer, run.InternalMessages: run.InternalMessages, run.InternalThread: run.InternalThread, run.InternalParent: run.InternalParent} {
		if got := (run.Input{InternalData: stored}).InternalDataRead(); got != want {
			t.Errorf("%q: %q, want %q", stored, got, want)
		}
	}
}

// D355: an address counts as seen only where the text has the whole of it, as it is.
func TestAnAddressIsSeenOnlyWhole(t *testing.T) {
	const a = "https://x.example/p/item?id=7"
	seen := map[string]string{
		"alone":                      a,
		"in a sentence":              "please open " + a + " and read it",
		"at the end of a sentence":   "please open " + a + ".",
		"in brackets":                "the page (" + a + ") has it",
		"in brackets, then a stop":   "the page (" + a + ").",
		"in quotes":                  `{"url":"` + a + `","n":1}`,
		"in single quotes":           "open '" + a + "'",
		"in a tag":                   `<a href="` + a + `">x</a> <` + a + `>`,
		"in backquotes":              "`" + a + "`",
		"a link in Markdown":         "[the item](" + a + ")",
		"two links in a row":         "[one](https://x.example/1)[two](" + a + ")[three](https://x.example/3)",
		"bold in Markdown":           "**" + a + "**",
		"after a label":              "address:" + a + "\nref: r1",
		"on a line of its own":       "address: https://y.example/\n" + a + "\n",
		"between Chinese words":      "请打开" + a + "，然后告诉我",
		"right before Chinese words": "打开" + a + "看看",
		"in a list":                  "https://x.example/1, " + a + ", https://x.example/2",
		"the second time":            a + "&more=1 and " + a,
		"at the end of a whole page": "[1] T (bytes 0–40 of 40)\naddress: https://y.example/\n\nsee " + a,
		"the page a part is of":      "[1] T (bytes 0–40 of 90; the rest: web__web_fetch with offset 40)\naddress: " + a + "\n\ntext",
		"inside a part of a page":    "[1] T (bytes 0–40 of 90; the rest: web__web_fetch with offset 40)\naddress: https://y.example/\n\nsee " + a + "\nand",
		"a resource of a tool":       "[resource_link " + a + "]",
	}
	for name, text := range seen {
		if !run.HasAddress(text, a) {
			t.Errorf("%s: not seen in %q", name, text)
		}
	}
	unseen := map[string]string{
		"nothing":                         "",
		"another address":                 "https://x.example/p/item?id=8",
		"a longer one":                    a + "0",
		"a longer query":                  a + "&token=1",
		"an anchor more":                  a + "#top",
		"a longer path after a stop":      a + ".html",
		"inside another address":          "https://r.example/?u=" + a,
		"inside another, in brackets":     "https://r.example/(" + a + ")",
		"inside an address with no http":  "r.example/go?u=" + a,
		"other capitals":                  "HTTPS://x.example/p/item?id=7",
		"cut by the HOST's limit":         "see " + a + "\n[truncated: 40 of 90 bytes shown; narrow the output]",
		"cut by the limit of a web page":  "see " + a + "\n[truncated here: 40 of 90 bytes shown; do not continue]",
		"cut right after a stop":          "see " + a + ".\n[truncated: 40 of 90 bytes shown; narrow the output]",
		"at the end of a part of a page":  "[1] T (bytes 0–40 of 90; the rest: web__web_fetch with offset 40)\naddress: https://y.example/\nref: r\n\nsee " + a,
		"at the end of the first part":    "[1] T (bytes 0–40 of 90; the rest: web__web_fetch with offset 40)\naddress: https://y.example/\n\nsee " + a + "\n\n[2] U",
		"cut by the limit of a passage":   "see " + a + "\n[the passage is cut here]\n",
		"shortened for show":              "see " + a + "... and more",
		"shortened with one character":    "see " + a + "… and more",
		"an escaped character follows it": `{"url":"` + a + `\u0026more=1"}`,
		"an entity follows it":            a + "&amp;more=1",
	}
	for name, text := range unseen {
		if run.HasAddress(text, a) {
			t.Errorf("%s: seen in %q", name, text)
		}
	}
	// the trick of the review: what was seen is a beginning, and the call adds to it
	if run.HasAddress("open https://x.example/?d= please", "https://x.example/?d=SECRET") {
		t.Error("the beginning of an address made the whole count as seen")
	}
	if !run.HasAddress("open https://x.example/?d= please", "https://x.example/?d=") {
		t.Error("the beginning itself was there")
	}
	// a bracket that belongs to the address is not the one that closes the sentence's
	const w = "https://w.example/wiki/A_(b)"
	if !run.HasAddress("see "+w+" now", w) || !run.HasAddress("(see "+w+")", w) || run.HasAddress("see "+w+" now", "https://w.example/wiki/A_(b") {
		t.Error("an address with brackets")
	}
	if run.HasAddress("x", "") {
		t.Error("no address is never seen")
	}
}

func TestWhatIsAnAddress(t *testing.T) {
	for _, yes := range []string{"https://x.example/", "http://x.example", "HTTPS://X.example/a", " https://x.example/a", "https:x.example"} {
		if !run.IsAddress(yes) {
			t.Errorf("%q", yes)
		}
	}
	for _, no := range []string{"", "e12", "x.example/a", "ftp://x.example", "see https://x.example", "httpsx"} {
		if run.IsAddress(no) {
			t.Errorf("%q", no)
		}
	}
}

// D355: of several addresses the one with the weakest origin is the one that is said.
func TestTheWeakestOriginIsSaid(t *testing.T) {
	order := []string{run.AddressAgent, run.AddressInternal, run.AddressPage, run.AddressMember}
	for i, a := range order {
		for j, b := range order {
			if got := run.WeakerOrigin(a, b); got != order[min(i, j)] {
				t.Errorf("%s and %s: %s", a, b, got)
			}
		}
		if run.WeakerOrigin("", a) != a || run.WeakerOrigin(a, "") != a {
			t.Errorf("%s alone", a)
		}
	}
	if strings.Join(order, " ") != "agent internal page member" {
		t.Fatal(order)
	}
}
