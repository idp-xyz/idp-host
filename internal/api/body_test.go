package api

// A request's body is read to its end before anything is done with it (ADR-0001 D337): net/http looks out for a client that leaves only from there on.

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rawChunked sends a request with a chunked body over a connection of its own: the document whole in one chunk, and the end of the body when end is called.
func rawChunked(t *testing.T, addr, doc string) (c net.Conn, end func()) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _ = fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: host\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(doc), doc)
	return c, func() { _, _ = fmt.Fprint(c, "0\r\n\r\n") }
}

func TestAClientThatLeavesIsNoticedAlthoughTheLastChunkCameLate(t *testing.T) {
	const limit = 5 * time.Second
	for name, read := range map[string]func(*http.Request) error{
		"decode":       func(r *http.Request) error { var v map[string]any; return decode(r, &v) },
		"readDocument": func(r *http.Request) error { var v map[string]any; return readDocument(r, &v) }, // A2A's
	} {
		began, noticed := make(chan error, 1), make(chan bool, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			began <- read(r)
			select {
			case <-r.Context().Done():
				noticed <- true
			case <-time.After(limit):
				noticed <- false
			}
		}))
		c, end := rawChunked(t, strings.TrimPrefix(srv.URL, "http://"), `{"a":1}`)
		early := false
		select {
		case <-began:
			early = true
		case <-time.After(300 * time.Millisecond):
		}
		end()
		if !early {
			if err := <-began; err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		_ = c.Close()
		if !<-noticed {
			t.Errorf("%s: the client left %s ago and the request goes on (it began before its body ended: %v)", name, limit, early)
		}
		srv.Close()
	}
}

// What a body may be is what it was: text after the document is passed over, and the bound is of the whole body.
func TestWhatABodyMayBe(t *testing.T) {
	for _, c := range []struct {
		name, body, want string // want: in the error; "" is accepted
	}{
		{"a document", `{"a":1}`, ""},
		{"white space after it", "{\"a\":1}\n \n", ""},
		{"text after it", `{"a":1} and more`, ""},
		{"another document after it", `{"a":1}{"b":2}`, ""},
		{"an unknown field", `{"b":1}`, "unknown field"},
		{"no document", ``, "EOF"},
		{"half a document", `{"a":`, "unexpected EOF"},
		{"a document over the bound", `{"a":1,` + strings.Repeat(" ", MaxBody) + `"a":2}`, "too large"},
		{"a body of exactly the bound", `{"a":1}` + strings.Repeat(" ", MaxBody-7), ""},
		{"a body over the bound after its document", `{"a":1}` + strings.Repeat(" ", MaxBody-6), "too large"},
	} {
		var v struct {
			A int `json:"a"`
		}
		err := decode(httptest.NewRequest("POST", "/", strings.NewReader(c.body)), &v)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if err == nil && v.A != 1 {
			t.Errorf("%s: %+v", c.name, v)
		}
	}
}
