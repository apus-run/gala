package ssrf

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// DialContext applies IP checks to each TCP connection attempt. It does not
// enforce the HTTP scheme, hostname, port or redirect policy by itself.
func (g *Guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, net.UnknownNetworkError(network)
	}
	d := net.Dialer{Timeout: 10 * time.Second, Control: g.control}
	return d.DialContext(ctx, network, addr)
}

// Control receives the resolved endpoint before connect, including retries
// of a different DNS answer. No separate DNS check is relied on.
func (g *Guard) control(_, addr string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return ErrIPBlocked
	}
	return g.CheckAddr(ap.Addr())
}

type transport struct {
	guard *Guard
	next  http.RoundTripper
}

func (g *Guard) newTransport() *transport {
	return &transport{guard: g, next: &http.Transport{
		Proxy: nil, DialContext: g.DialContext, ForceAttemptHTTP2: true,
		MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	scheme, err := t.guard.checkAuthority(req.URL, req.Host)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if scheme != req.URL.Scheme {
		req = req.Clone(req.Context())
		req.URL.Scheme = scheme
	}
	return t.next.RoundTrip(req)
}

func (t *transport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// Transport returns the shared guarded transport. Redirect counts are a
// property of Client, not individual RoundTrip calls.
func (g *Guard) Transport() http.RoundTripper { return g.transport }

// Client creates an independent client with the shared transport, a 30s
// total timeout and the configured redirect policy.
func (g *Guard) Client() *http.Client {
	return &http.Client{Transport: g.Transport(), Timeout: 30 * time.Second, CheckRedirect: g.checkRedirect}
}

func (g *Guard) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > g.cfg.redirects {
		return ErrTooManyRedirects
	}
	// Client owns the prospective request body until RoundTrip is called.
	return g.CheckURL(req.URL)
}

// ReadBody reads at most maxBytes and rejects larger bodies without returning
// a partial result. Nonpositive limits select 10 MiB. The caller closes r.
func ReadBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	if maxBytes < math.MaxInt64 {
		r = io.LimitReader(r, maxBytes+1)
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, ErrResponseTooLarge
	}
	return body, nil
}
