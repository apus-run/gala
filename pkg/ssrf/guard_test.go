package ssrf

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func newGuard(t *testing.T, opts ...Option) *Guard {
	t.Helper()
	g, err := New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestConfiguration(t *testing.T) {
	for _, opt := range []Option{
		WithAllowedSchemes("ftp"), WithAllowedSchemes(), WithAllowedSchemes(""),
		WithAllowedHosts(""), WithAllowedHosts("*.192.0.2.1"), WithAllowedHosts("域名.test"),
		WithAllowedPorts(-1), WithAllowedPorts(65536), WithMaxRedirects(-1),
		WithBlockedPrefixes(netip.Prefix{}), WithBlockedPrefixes(netip.MustParsePrefix("::ffff:192.0.2.0/120")),
	} {
		if g, err := New(opt); err == nil || g != nil {
			t.Fatal("invalid config accepted")
		}
	}
	hosts, schemes, ports := []string{"One.EXAMPLE."}, []string{"HTtp"}, []int{8080}
	blocked := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	opts := []Option{nil, WithAllowedHosts(hosts...), WithAllowedSchemes(schemes...), WithAllowedPorts(ports...), WithBlockedPrefixes(blocked...)}
	clear(hosts)
	clear(schemes)
	clear(ports)
	clear(blocked)
	for range 2 {
		g := newGuard(t, opts...)
		if err := g.CheckURL(&url.URL{Scheme: "http", Host: "one.example:8080"}); err != nil {
			t.Fatal(err)
		}
		if err := g.CheckURL(&url.URL{Scheme: "http", Host: "one.example"}); !errors.Is(err, ErrPortNotAllowed) {
			t.Fatal(err)
		}
		if err := g.CheckAddr(netip.MustParseAddr("192.0.2.1")); !errors.Is(err, ErrIPBlocked) {
			t.Fatal(err)
		}
	}
}

func TestHostRules(t *testing.T) {
	g := newGuard(t, WithAllowedHosts("EXAMPLE.com.", "*.example.net", "2001:db8::1", "192.0.2.1", "*.2.99"))
	for _, h := range []string{"example.com", "eXample.COM.:443", "a.example.NET", "a.b.example.net.", "[2001:db8::1]:443", "[2001:db8::1]", "192.0.2.1"} {
		if err := g.CheckURL(&url.URL{Scheme: "HTTPS", Host: h}); err != nil {
			t.Errorf("%q: %v", h, err)
		}
	}
	for _, h := range []string{"example.net", "badexample.net", "a.example.com", "192.0.2.99", "a.example.net.evil", "example.com.."} {
		if err := g.CheckURL(&url.URL{Scheme: "https", Host: h}); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%q: %v", h, err)
		}
	}
	all := newGuard(t, WithAllowedHosts())
	for _, h := range []string{"", ".", ":443", "bad_name", "a..t", "-test", "bad-.test", "ß.org", "[127.0.0.1]", "[::1", "[::1]junk", "[::1%test]", "user@host", "foo/path", strings.Repeat("a", 64), strings.Repeat("a.", 132)} {
		if err := all.CheckURL(&url.URL{Scheme: "https", Host: h}); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("%q: %v", h, err)
		}
	}
	for _, p := range []string{"0", "-1", "+443", "65536", "22", "443:443", "", "https"} {
		if err := all.CheckURL(&url.URL{Scheme: "https", Host: "example.com:" + p}); !errors.Is(err, ErrPortNotAllowed) {
			t.Errorf("port %q: %v", p, err)
		}
	}
	for _, u := range []*url.URL{nil, {Scheme: "https", Host: "a", User: url.User("u")}, {Scheme: "https", Host: "a", Opaque: "b"}} {
		if err := all.CheckURL(u); !errors.Is(err, ErrHostNotAllowed) {
			t.Error(err)
		}
	}
	if err := all.CheckURL(&url.URL{Scheme: "http", Host: "a"}); !errors.Is(err, ErrSchemeNotAllowed) {
		t.Error(err)
	}
	for _, h := range []string{"a", "a:80"} {
		if err := newGuard(t, WithAllowedSchemes("http")).CheckURL(&url.URL{Scheme: "http", Host: h}); err != nil {
			t.Error(err)
		}
	}
}

func TestCheckAddr(t *testing.T) {
	g := newGuard(t, WithBlockedPrefixes(netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("192.0.2.0/24")))
	for _, ip := range []string{"127.1.2.3", "::1", "0.0.0.0", "::", "10.0.0.1", "172.16.2.1", "192.168.0.1", "fc00::1", "fdff::1", "169.254.1.1", "fe80::1", "255.255.255.255", "ff02::1", "224.0.0.1", "100.64.0.0", "100.127.255.255", "::ffff:10.0.0.1", "::ffff:192.0.2.1", "2001:db8::1", "2001:db8::1%eth0", "2606:4700::1%z"} {
		if err := g.CheckAddr(netip.MustParseAddr(ip)); !errors.Is(err, ErrIPBlocked) {
			t.Errorf("allowed %s", ip)
		}
	}
	if err := g.CheckAddr(netip.Addr{}); !errors.Is(err, ErrIPBlocked) {
		t.Error(err)
	}
	for _, ip := range []string{"1.1.1.1", "::ffff:8.8.8.8", "2606:4700::1111", "100.63.255.255", "100.128.0.0"} {
		if err := g.CheckAddr(netip.MustParseAddr(ip)); err != nil {
			t.Errorf("%s: %v", ip, err)
		}
	}
	// Simulate successive DNS answers passed to the actual dialer's Control.
	for _, answer := range []struct {
		address string
		want    error
	}{{"1.1.1.1:443", nil}, {"127.0.0.1:443", ErrIPBlocked}, {"[::1]:443", ErrIPBlocked}, {"unresolved.test:443", ErrIPBlocked}} {
		if err := g.control("tcp", answer.address, nil); !errors.Is(err, answer.want) {
			t.Fatalf("%s: %v", answer.address, err)
		}
	}
	if _, err := g.DialContext(t.Context(), "unix", "unused"); err == nil {
		t.Fatal("non-TCP accepted")
	}
}
