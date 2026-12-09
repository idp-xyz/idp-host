// Package readcount counts the bytes a CLIENT reads of response bodies, for tests that bound how far an adapter read an endless stream. What a test
// server managed to write is not that: the double writes as fast as it can, and how far it gets ahead of the reader (into socket buffers) depends on
// the load of the machine. It is a test helper, never a product component.
package readcount

import (
	"io"
	"net/http"
	"sync/atomic"
)

// Wrap makes hc count what it reads of response bodies and returns the counter.
func Wrap(hc *http.Client) *atomic.Int64 {
	var n atomic.Int64
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = counting{base, &n}
	return &n
}

type counting struct {
	base http.RoundTripper
	n    *atomic.Int64
}

func (c counting) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.base.RoundTrip(r)
	if resp != nil {
		resp.Body = body{resp.Body, c.n}
	}
	return resp, err
}

type body struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b body) Read(p []byte) (int, error) {
	k, err := b.ReadCloser.Read(p)
	b.n.Add(int64(k))
	return k, err
}
