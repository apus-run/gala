package ssrf

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackedBody struct {
	io.Reader
	closed int
}

func (r *trackedBody) Close() error { r.closed++; return nil }

func TestPreflight(t *testing.T) {
	g := newGuard(t, WithAllowedHosts("service.test", "other.test"))
	calls := 0
	g.transport.next = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" {
			t.Fatal("scheme not normalized")
		}
		r.Body.Close()
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	c := g.Client()
	for _, tc := range []struct {
		uri, host string
		want      error
	}{
		{"http://service.test/", "", ErrSchemeNotAllowed}, {"https://service.test:80/", "", ErrPortNotAllowed},
		{"https://bad.test/", "", ErrHostNotAllowed}, {"https://u@service.test/", "", ErrHostNotAllowed},
		{"https://service.test/", "other.test", ErrHostNotAllowed}, {"https://service.test/", "service.test:8443", ErrHostNotAllowed},
		{"https://service.test/", "非.test", ErrHostNotAllowed}, {"https://service.test/", "SERVICE.test.:443", nil},
	} {
		body := &trackedBody{Reader: strings.NewReader("abc")}
		r, err := http.NewRequestWithContext(t.Context(), "POST", tc.uri, body)
		if err != nil {
			t.Fatal(err)
		}
		r.Host = tc.host
		if tc.want == nil {
			r.URL.Scheme = "HTTPS"
		}
		resp, err := c.Do(r)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, tc.want) || body.closed != 1 {
			t.Errorf("%s Host=%q: %v, closed=%v", tc.uri, tc.host, err, body.closed)
		}
		if tc.want == nil && r.URL.Scheme != "HTTPS" {
			t.Fatal("caller request mutated")
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestLoopback(t *testing.T) {
	var received atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	defer srv.Close()
	g := newGuard(t)
	if _, err := g.Client().Get(srv.URL); !errors.Is(err, ErrSchemeNotAllowed) {
		t.Fatal(err)
	}
	g = newGuard(t, WithAllowedSchemes("http"), WithAllowedPorts(srv.Listener.Addr().(*net.TCPAddr).Port))
	if _, err := g.Client().Get(srv.URL); !errors.Is(err, ErrIPBlocked) {
		t.Fatal(err)
	}
	if received.Load() != 0 {
		t.Fatal("request reached server")
	}
}

func TestRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		code, limit, hops int
		target            string
		want              error
		calls             int
	}{
		{302, 0, 1, "/next", ErrTooManyRedirects, 1},
		{302, 2, 2, "/next", nil, 3}, {302, 2, 3, "/next", ErrTooManyRedirects, 3},
		{302, 5, 1, "https://bad.test/", ErrHostNotAllowed, 1},
		{302, 5, 1, "https://user@a.test/", ErrHostNotAllowed, 1},
		{302, 5, 1, "https://a.test:90/", ErrPortNotAllowed, 1},
		{302, 5, 1, "http://a.test/", ErrSchemeNotAllowed, 1},
		{302, 5, 1, "https://中文.test/", ErrHostNotAllowed, 1},
		{304, 0, 1, "/next", nil, 1}, {302, 0, 1, "", nil, 1},
		{307, 0, 1, "/next", ErrTooManyRedirects, 1}, {308, 0, 1, "/next", ErrTooManyRedirects, 1},
	} {
		g := newGuard(t, WithMaxRedirects(tc.limit), WithAllowedHosts("a.test"))
		calls := 0
		g.transport.next = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				r.Body.Close()
			}
			calls++
			code := 200
			if calls <= tc.hops {
				code = tc.code
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Location": {tc.target}}, Body: http.NoBody}, nil
		})
		req, _ := http.NewRequestWithContext(t.Context(), "POST", "https://a.test/", strings.NewReader("a"))
		var replay *trackedBody
		req.GetBody = func() (io.ReadCloser, error) {
			replay = &trackedBody{Reader: strings.NewReader("a")}
			return replay, nil
		}
		resp, err := g.Client().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, tc.want) || calls != tc.calls || replay != nil && replay.closed != 1 {
			t.Errorf("%+v got %v calls=%d", tc, err, calls)
		}
	}
}

func TestSharedPoolAndTimeouts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	g := newGuard(t, WithAllowedSchemes("http"))
	base := g.transport.next.(*http.Transport)
	if base.Proxy != nil || base.TLSHandshakeTimeout != 10*time.Second || base.IdleConnTimeout != 90*time.Second || base.MaxIdleConns != 100 || g.cfg.redirects != 5 {
		t.Fatal("transport defaults")
	}
	var calls atomic.Int32
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "allowed.test:80" {
			t.Errorf("unexpected dial %s", address)
		}
		calls.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	c := g.Client()
	defer c.CloseIdleConnections()
	c.Timeout = time.Second
	get := func() {
		resp, err := g.Client().Get("http://allowed.test/")
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}
	get()
	get()
	if calls.Load() != 1 {
		t.Fatal("pool not reused")
	}
	c.CloseIdleConnections()
	get()
	if calls.Load() != 2 {
		t.Fatal("idle connections not closed")
	}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			cc := g.Client()
			if cc.Timeout != 30*time.Second || cc.Transport != c.Transport {
				t.Error("client isolation")
			}
			cc.Timeout = time.Duration(i) * time.Second
			get()
		})
	}
	wg.Wait()
}

func TestClientTimeout(t *testing.T) {
	g := newGuard(t)
	done := make(chan struct{})
	g.transport.next = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer close(done)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	c := g.Client()
	c.Timeout = 50 * time.Millisecond
	if _, err := c.Get("https://example.test/"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	<-done
}

func TestReadBody(t *testing.T) {
	for _, limit := range []int64{0, -1, 3, 4, math.MaxInt64} {
		b, err := ReadBody(strings.NewReader("abc"), limit)
		if string(b) != "abc" || err != nil {
			t.Errorf("%s: %v", strconv.FormatInt(limit, 10), err)
		}
	}
	if b, err := ReadBody(strings.NewReader("abcd"), 3); b != nil || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatal(err)
	}
	if b, err := ReadBody(iotest.ErrReader(io.ErrUnexpectedEOF), 4); b != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}
