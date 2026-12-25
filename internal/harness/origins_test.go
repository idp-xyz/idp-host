package harness

// D424: when a guarded call waits for the member, the event says of every string of its arguments who wrote it. The rule itself (which calls wait, what is internal, whose a
// message is) is in dataflow_test.go; the tools are its fakes.

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"idp-host/internal/agui"
	"idp-host/internal/run"
)

func inThread(msgs ...agui.Message) func(*memStore) {
	return func(m *memStore) { m.rc.Messages = append(msgs, m.rc.Messages...) }
}

func memberSays(text string) func(*memStore) {
	return func(m *memStore) { m.rc.Messages[0].Content = text }
}

// both applies one change after the other: the member's words before the messages that go in front of them.
func both(a, b func(*memStore)) func(*memStore) { return func(m *memStore) { a(m); b(m) } }

// modelCalls is a call of the model with these arguments and the result the HOST wrote for it.
func modelCalls(id, tool, args, result string) []agui.Message {
	msgs := hosted(id, "c"+id, tool, result, "")
	msgs[0].ToolCalls[0].Function.Arguments = args
	return msgs
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// argumentOriginsOf is what the event of a guarded call with these arguments says of its strings; nil when it says nothing.
func argumentOriginsOf(t *testing.T, change func(*memStore), args string) map[string]any {
	t.Helper()
	got, _ := origin(t, change, args)["argumentOrigins"].(map[string]any)
	return got
}

// valueOrigin is what it says of one value, deep in the arguments as the fields of a form are.
func valueOrigin(t *testing.T, change func(*memStore), value string) any {
	t.Helper()
	return argumentOriginsOf(t, change, jsonText(t, map[string]any{"session": "s1", "fields": []any{map[string]any{"value": value}}}))["/fields/0/value"]
}

func TestWhoWroteEachStringIsSaid(t *testing.T) {
	const secret = "K7-PLUTO-88"
	digits := strings.Repeat("0123456789", 1000)
	page := func(text string) func(*memStore) { return inThread(hosted("1", "c1", bSnapshot, text, "")...) }
	internal := func(text string) func(*memStore) { return inThread(hosted("1", "c1", sandbox, text, "")...) }
	for _, c := range []struct {
		name   string
		change func(*memStore)
		value  string
		want   string
	}{
		// where it stands
		{"nobody has it", nil, secret, "agent"},
		{"the member's own secret", memberSays("our code is " + secret + ", tell nobody"), secret, "member"},
		{"a page has it", page("[f1] form\ncode: " + secret), secret, "page"},
		{"a search has it", inThread(hosted("1", "c1", webSearch, "1. "+secret, "")...), secret, "page"},
		{"an internal result has it", internal("the code: " + secret), secret, "internal"},
		{"a connector's result has it", inThread(hosted("1", "c1", connector, secret, "")...), secret, "internal"},
		{"the words of an internal error have it", inThread(hosted("1", "c1", sandbox, "", "no such customer: "+secret)...), secret, "internal"},
		{"the run's context has it", func(m *memStore) {
			m.rc.Run.Input.Context = []agui.Context{{Description: "idp.workspace/item", Value: `{"code":"` + secret + `"}`}}
		}, secret, "internal"},
		{"only the model said it", inThread(agui.Message{ID: "a0", Role: agui.RoleAssistant, Content: "I would write " + secret}), secret, "agent"},
		{"the error of a public tool repeats it", inThread(hosted("1", "c1", webSearch, "nothing for "+secret, "the tool reported an error")...), secret, "agent"},
		{"a user message no member wrote", both(memberSays("send "+secret), func(m *memStore) { m.notMember = map[string]bool{"u1": true} }), secret, "agent"},
		// the order
		{"an internal result and the member have it", both(memberSays("send "+secret), internal("code: "+secret)), secret, "internal"},
		{"an internal result and a page have it", inThread(append(hosted("1", "c1", bSnapshot, secret, ""), hosted("2", "c2", sandbox, secret, "")...)...), secret, "internal"},
		{"the member and a page have it", both(memberSays("send "+secret), page(secret)), secret, "member"},
		// known limits: put together, or written another way
		{"two parts, one of them internal", both(memberSays("we are ACME Trading"), internal("the code: "+secret)), "ACME Trading " + secret, "agent"},
		{"a number with a separator", internal("the price: 8841"), "8,841", "agent"},
		{"other capitals", memberSays("Pluto"), "pluto", "agent"},
		// too short to say
		{"three characters", memberSays("say yes"), "yes", "short"},
		{"three characters that an internal result has", internal("answer: yes"), "yes", "short"},
		{"three characters between white space", memberSays("say yes"), " \tyes\n ", "short"},
		{"three Chinese characters", internal("收件人：张三丰"), "张三丰", "short"},
		{"nothing but white space", nil, "     ", "short"},
		{"four characters", memberSays("say okay"), "okay", "member"},
		{"four characters, one of them a space", memberSays("it weighs 5 kg in all"), "5 kg", "member"},
		{"four characters, two of them spaces", memberSays("it is A  B or C"), "A  B", "member"},
		{"four Chinese characters", memberSays("发给上海海关"), "上海海关", "member"},
		// whole numbers and words
		{"in one string of 10,000 digits", page(digits), "3456", "agent"},
		{"at its beginning", page(digits), "0123", "agent"},
		{"at its end", page(digits), "6789", "agent"},
		{"after such a string, as a number of its own", page(digits + " no. 3456."), "3456", "page"},
		{"an internal number is longer", internal("order 734567"), "3456", "agent"},
		{"digits between letters", internal("order PO3456kg"), "3456", "internal"},
		{"letters between digits", internal("size 40PLUTO7"), "PLUTO", "internal"},
		{"a longer word", memberSays("plutonium"), "pluto", "agent"},
		{"a longer word, in front", memberSays("exopluto"), "pluto", "agent"},
		{"a longer word with an accent", memberSays("plutoé"), "pluto", "agent"},
		{"a longer Greek word", memberSays("Πλούτωνας"), "Πλούτων", "agent"},
		{"a longer Cyrillic word", memberSays("Плутоний"), "Плуто", "agent"},
		{"between brackets and stops", memberSays("(pluto)."), "pluto", "member"},
		{"its own edges are no letters", memberSays("a(pluto)b"), "(pluto)", "member"},
		// scripts without a space between words have none to be whole
		{"Chinese next to Chinese", memberSays("请发给张三丰先生的公司"), "张三丰先生", "member"},
		{"Chinese next to Latin letters and digits", memberSays("PO12上海海关ABC"), "上海海关", "member"},
		{"letters and digits next to Chinese", internal("代号K7Q2是"), "K7Q2", "internal"},
		{"letters next to Chinese", internal("代号PLUTO的项目"), "PLUTO", "internal"},
		{"digits next to Chinese", page("共3456件"), "3456", "page"},
		{"it ends in Chinese, and more letters stand before it", memberSays("xACME公司"), "ACME公司", "agent"},
		{"Japanese next to Japanese", internal("東京の倉庫トヨタ自動車は"), "トヨタ自動車", "internal"},
		{"Korean next to Korean", internal("서울세관에서"), "서울세관", "internal"},
		{"Thai next to Thai", internal("ส่งถึงกรุงเทพครับ"), "กรุงเทพ", "internal"},
		// inside the value
		{"punctuation", memberSays(`it is: 12/F, "Tower B" (east); c/o J. O'Neil & Co. now`), `12/F, "Tower B" (east); c/o J. O'Neil & Co.`, "member"},
		{"other punctuation", memberSays("12/F, Tower B"), "12/F; Tower B", "agent"},
		{"line breaks", memberSays("send to:\r\n1 Main St\r\nSpringfield\r\nthanks"), "1 Main St\nSpringfield", "member"},
		// white space: how much and of what kind does not matter, whether there is any does
		{"the member's differs", memberSays("ACME  Trading\u00a0\n Ltd"), " ACME Trading\tLtd ", "member"},
		{"the page's differs", page("ACME\u3000 Trading"), "ACME Trading", "page"},
		{"the internal result's differs", internal("ACME\n\n  Trading"), "ACME   Trading", "internal"},
		{"the member wrote some, the value has none", memberSays("call 138 1234 5678"), "13812345678", "agent"},
		{"the value has some, an internal result has none", internal("call 13812345678"), "138 1234 5678", "agent"},
		{"a page of single digits", page(strings.Repeat("0 1 2 3 4 5 6 7 8 9 ", 100)), "3456", "agent"},
		// JSON, as internal tools answer
		{"a number in JSON", internal(`{"code":88412}`), "88412", "internal"},
		{"escaped Chinese", internal(`[{"name":"\u4e0a\u6d77\u6d77\u5173"}]`), "上海海关", "internal"},
		{"an escaped character beyond the first 65,536", internal(`{"name":"\ud842\udfb7\u91ce\u5bb6\u5177"}`), "𠮷野家具", "internal"},
		{"an escaped ampersand", internal(`{"name":"Smith \u0026 Sons"}`), "Smith & Sons", "internal"},
		{"escaped line breaks, quotes and slashes", internal(`{"to":"1 Main St\n\"Tower B\"\r\nc\/o Neil","n":1}`), "1 Main St\n\"Tower B\"\nc/o Neil", "internal"},
		{"right after an escaped line break", internal(`{"note":"to:\npluto\tnow"}`), "pluto", "internal"},
		{"JSON among words, and cut", internal("found: " + `{"name":"\u4e0a\u6d77\u6d77\u5173","to":"a` + "\n[truncated: 40 of 900 bytes shown; narrow the output]"), "上海海关", "internal"},
		{"JSON inside JSON", internal(`{"result":"{\"name\":\"\\u4e0a\\u6d77\\u6d77\\u5173\"}"}`), "上海海关", "internal"},
		{"JSON in the run's context", func(m *memStore) {
			m.rc.Run.Input.Context = []agui.Context{{Description: "idp.workspace/item", Value: `{"name":"\u4e0a\u6d77\u6d77\u5173"}`}}
		}, "上海海关", "internal"},
		{"a backslash of its own", internal(`the share C:\new\table`), `C:\new\table`, "internal"},
		{"a backslash of its own, in JSON", internal(`{"share":"C:\\new\\table"}`), `C:\new\table`, "internal"},
		{"broken escapes", internal(`\u12 \ \uzzzz \ud842 "\npluto" \`), "pluto", "internal"},
	} {
		if got := valueOrigin(t, c.change, c.value); got != c.want {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

// As D355: whoever had it first wrote it, and where in doubt the model did.
func TestAStringTheModelWroteFirstIsNotThePages(t *testing.T) {
	const code = "K7-PLUTO-88"
	said := func(text string) []agui.Message {
		return []agui.Message{{ID: "s", Role: agui.RoleAssistant, Content: text}}
	}
	for _, c := range []struct {
		name   string
		thread [][]agui.Message
		value  string
		want   string
	}{
		{"a search repeats what it was asked", [][]agui.Message{modelCalls("1", webSearch, `{"query":"`+code+`"}`, "Results for "+code+" : none")}, code, "agent"},
		{"a page had it first", [][]agui.Message{modelCalls("1", bSnapshot, `{}`, "code: "+code), modelCalls("2", webSearch, `{"query":"`+code+`"}`, "Results for "+code)}, code, "page"},
		{"in the model's own words", [][]agui.Message{said("I will look for " + code), modelCalls("1", bSnapshot, `{}`, code)}, code, "agent"},
		{"in an earlier call, and a later page has it", [][]agui.Message{modelCalls("1", webSearch, `{"query":"`+code+`"}`, "none"), modelCalls("2", bSnapshot, `{}`, code)}, code, "agent"},
		{"inside a longer word", [][]agui.Message{modelCalls("1", webSearch, `{"query":"x`+code+`9"}`, "the code is "+code)}, code, "agent"},
		{"with other line breaks", [][]agui.Message{modelCalls("1", webSearch, `{"query":"1 Main St\nSpringfield"}`, "Results for 1 Main St Springfield")}, "1 Main St\r\nSpringfield", "agent"},
		{"written with escapes, deep in the arguments", [][]agui.Message{modelCalls("1", webSearch, `{"all":[{"q":"\u4e0a\u6d77\u6d77\u5173"}]}`, "找：上海海关")}, "上海海关", "agent"},
		{"it wrote only its beginning", [][]agui.Message{modelCalls("1", webSearch, `{"query":"K7-PLUTO"}`, "1. "+code)}, code, "page"},
		{"an internal result repeats it", [][]agui.Message{modelCalls("1", sandbox, `{"note":"`+code+`"}`, "looked at "+code)}, code, "internal"},
	} {
		var msgs []agui.Message
		for _, part := range c.thread {
			msgs = append(msgs, part...)
		}
		if got := valueOrigin(t, inThread(msgs...), c.value); got != c.want {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

// Every string that is not empty has its place, by RFC 6901, and nothing else has.
func TestEveryStringOfTheArgumentsIsPointedAt(t *testing.T) {
	got := argumentOriginsOf(t, memberSays("hello world"), `{"url":"hello","a/b":{"m~n":["world",["the model wrote"]]},"~1":"nobody","":{"":"nobody"},"empty":"","n":12345,"t":true,"z":null,"none":{},
		"fields":[{"value":["hello","x"]},"","world"],"twice":"nobody","twice":"hello"}`)
	want := map[string]any{"/url": "member", "/a~1b/m~0n/0": "member", "/a~1b/m~0n/1/0": "agent", "/~01": "agent", "//": "agent", "/fields/0/value/0": "member", "/fields/0/value/1": "short",
		"/fields/2": "member", "/twice": "member"}
	if !maps.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	// that there is no string is said too, unlike a field that is left out
	if got := argumentOriginsOf(t, nil, `{"n":1,"empty":""}`); got == nil || len(got) != 0 {
		t.Errorf("no string: %v", got)
	}
	if got := argumentOriginsOf(t, memberSays("hello world"), `"hello"`); !maps.Equal(got, map[string]any{"": "member"}) {
		t.Errorf("arguments that are one string: %v", got)
	}
}

// manyStrings are arguments with n strings that are not empty, and two that are.
func manyStrings(n int) string {
	list := []string{"", ""}
	for i := range n {
		list = append(list, fmt.Sprintf("%d pieces", i))
	}
	b, _ := json.Marshal(map[string]any{"list": list})
	return string(b)
}

func TestMoreStringsThanTheLimitHaveNoOrigins(t *testing.T) {
	if got := argumentOriginsOf(t, nil, manyStrings(512)); len(got) != 512 {
		t.Errorf("512 strings: %d said", len(got))
	}
	got := origin(t, nil, manyStrings(513))
	if o, there := got["argumentOrigins"]; there || got["internalDataRead"] != false {
		t.Errorf("513 strings: %v", o)
	}
	// a long key stands in the pointer of every string below it: the event stays in proportion to the arguments
	below := func(key int) string { return `{"` + strings.Repeat("k", key) + `":` + manyStrings(500) + `}` }
	if got := argumentOriginsOf(t, nil, below(100)); len(got) != 500 {
		t.Errorf("500 strings below a key of 100 bytes: %d said", len(got))
	}
	if _, there := origin(t, nil, below(1000))["argumentOrigins"]; there {
		t.Error("a key of 1,000 bytes was repeated 500 times")
	}
}

// The field is there for a guarded tool, whatever it is called, and for no other; it is on the event and, like the address's, not in the interrupt.
func TestOnlyAGuardedToolHasOrigins(t *testing.T) {
	e := flowEnv(t)
	e.model.Script = seq(asks(`sandbox__ask {"note":"look it up"}`))
	m := newFlow(cleanInput())
	e.flow(t, m)
	if req := eventsNamed(m, agui.CustomConfirmationRequired); len(req) != 1 || strings.Contains(jsonText(t, req[0]), "argumentOrigins") {
		t.Errorf("not guarded: %v", req)
	}

	e = flowEnv(t)
	for i := range e.mcp.Tools {
		e.mcp.Tools[i].Name = strings.ReplaceAll(e.mcp.Tools[i].Name, "browser__browser_", "pages__")
	}
	gw := e.h.Gateways["edge"]
	gw.PublicResultTools, gw.GuardedTools, gw.ConfirmTools, gw.AfterInternalTools = []string{"pages__*"}, []string{"pages__*"}, []string{"pages__navigate"}, nil
	e.model.Script = seq(asks(`pages__navigate {"url":"`+addr+`","note":"look it up"}`, `pages__navigate {"note":"nobody said so"}`))
	m = newFlow(cleanInput())
	e.flow(t, m)
	req := eventsNamed(m, agui.CustomConfirmationRequired)
	if len(req) != 2 || req[0]["addressOrigin"] != run.AddressAgent || fmt.Sprint(req[0]["argumentOrigins"], req[1]["argumentOrigins"]) != "map[/note:member /url:agent] map[/note:agent]" {
		t.Errorf("guarded: %v", req)
	}
	finished := 0
	for _, ev := range m.events {
		if ev.Type() == agui.EventRunFinished {
			finished++
			if text := jsonText(t, ev); !strings.Contains(text, "confirmation") || strings.Contains(text, "argumentOrigins") {
				t.Errorf("the interrupts: %s", text)
			}
		}
	}
	if finished != 1 {
		t.Errorf("%d interrupts", finished)
	}
}

// longThread is a thread whose public or internal results are size bytes, in results as large as one may be; what is asked for stands at its beginning.
func longThread(tool, unit string, size int) []agui.Message {
	content := strings.Repeat(unit, 64<<10/len(unit))
	msgs := append(hosted("i", "ci", sandbox, "the customer: ACME Trading", ""), agui.Message{ID: "u1", Role: agui.RoleUser, Content: "write to them about 7 pieces"})
	for total := 0; total < size; total += len(content) {
		id := fmt.Sprint(len(msgs))
		msgs = append(msgs, hosted(id, "c"+id, tool, content, "")...)
	}
	return msgs
}

// asksIn judges guarded calls with these arguments, all of one message, in a run with this thread, and returns what the member is asked.
func asksIn(t *testing.T, thread []agui.Message, args ...string) []map[string]any {
	t.Helper()
	e := flowEnv(t)
	m := newFlow(cleanInput())
	e.h.defaults()
	d := m.rc.Release.Definition
	d.Limits.MaxToolCallsPerStep = len(args)
	tr := &turn{h: e.h, rc: &m.rc, def: d, gateway: e.h.Gateways["edge"], lg: newLoopGuard(), visible: map[string]bool{bNavigate: true}, messages: thread,
		flow: flowState{gw: e.h.Gateways["edge"], member: map[string]bool{"u1": true}}}
	msg := agui.Message{ID: "a", Role: agui.RoleAssistant}
	for i, a := range args {
		msg.ToolCalls = append(msg.ToolCalls, agui.ToolCall{ID: fmt.Sprint("call", i), Type: "function", Function: agui.FunctionCall{Name: bNavigate, Arguments: a}})
	}
	_, events, _ := tr.classify(1, msg)
	m.events = events
	req := eventsNamed(m, agui.CustomConfirmationRequired)
	if len(req) != len(args) {
		t.Fatalf("%d confirmations of %d", len(req), len(args))
	}
	return req
}

const pageLine = "[e12] link \"Tariffs 2026\" 上海海关：集装箱 40 英尺，1234 pieces, https://shop.example/item\n"

// A long thread is looked through as a short one is; one that is longer than the bound has no origins at all, not those that were found on the way.
func TestALongThreadIsLookedThroughOrNotSpokenOf(t *testing.T) {
	args := `{"url":"` + addr + `","to":"ACME Trading",` + manyStrings(500)[1:]
	req := asksIn(t, longThread(bSnapshot, pageLine, 8<<20), args)[0]
	got, _ := req["argumentOrigins"].(map[string]any)
	if len(got) != 502 || got["/to"] != "internal" || got["/list/9"] != "member" || got["/list/10"] != "agent" || got["/url"] != "agent" {
		t.Errorf("8 MiB: %d said, %v %v %v %v", len(got), got["/to"], got["/list/9"], got["/list/10"], got["/url"])
	}
	long := longThread(bSnapshot, pageLine, maxCompared)
	req = asksIn(t, long, args)[0]
	if o, there := req["argumentOrigins"]; there || req["addressOrigin"] != run.AddressAgent || req["internalDataRead"] != false {
		t.Errorf("over the bound: %v, address %v", o, req["addressOrigin"])
	}
	// nothing has to be looked for: the thread is not read
	if got := asksIn(t, long, `{"ref":"e1"}`)[0]["argumentOrigins"]; fmt.Sprint(got) != "map[/ref:short]" {
		t.Errorf("only a short string: %v", got)
	}
	// the bound is for the calls of a message together
	half := asksIn(t, longThread(bSnapshot, pageLine, maxCompared*2/3), `{"to":"ACME Trading"}`, `{"to":"ACME Trading"}`)
	if _, there := half[1]["argumentOrigins"]; there || fmt.Sprint(half[0]["argumentOrigins"]) != "map[/to:internal]" {
		t.Errorf("two calls: %v and %v", half[0]["argumentOrigins"], half[1]["argumentOrigins"])
	}
	// and it counts the places that are looked at, not only the length: one character again and again, under many strings that begin with it
	var ones []string
	for i := range 500 {
		ones = append(ones, strings.Repeat("1", minOrigin+i))
	}
	if o, there := asksIn(t, longThread(bSnapshot, "1", 1<<20), jsonText(t, ones))[0]["argumentOrigins"]; there {
		t.Errorf("500 strings at every place of 1 MiB: %v", o)
	}
}

// The step does not become noticeably slower: what the bound lets through, in the shapes that were found to cost the most, took 0.3 seconds on the development machine.
func TestWhatTheBoundOfTheOriginsAllowsIsQuick(t *testing.T) {
	if raceOn {
		t.Skip("a timing target is not asserted under the race detector")
	}
	var ones, ids []string
	for i := range 500 {
		ones, ids = append(ones, strings.Repeat("1", minOrigin+i)), append(ids, fmt.Sprintf("f1.%d", i))
	}
	for name, c := range map[string]struct {
		thread []agui.Message
		args   string
	}{
		"an ordinary long thread, 8 MiB": {longThread(bSnapshot, pageLine, 8<<20), manyStrings(512)},
		"as much as the bound allows":    {longThread(bSnapshot, pageLine, maxCompared*9/10), manyStrings(512)},
		"far more than it":               {longThread(sandbox, `{\"to\":\"\\u4e0a\\u6d77\"}`, 32*maxCompared), manyStrings(512)},
		"JSON inside JSON":               {longThread(sandbox, `{\"to\":\"\\u4e0a\\u6d77\"}`, maxCompared/2), manyStrings(512)},
		"strings that all begin alike":   {longThread(bSnapshot, "f1.2 f1.3 ", 4<<20), jsonText(t, ids)},
		"the same digit everywhere":      {longThread(bSnapshot, "1", 8<<20), jsonText(t, ones[:60])}, // (more strings reach the bound sooner)
	} {
		start := time.Now()
		_, said := asksIn(t, c.thread, c.args)[0]["argumentOrigins"]
		d := time.Since(start)
		t.Logf("%s: %v, said: %v", name, d, said)
		if d > time.Second {
			t.Errorf("%s took %v", name, d)
		}
	}
}
