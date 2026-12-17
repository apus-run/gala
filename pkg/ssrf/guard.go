// Package ssrf restricts outbound HTTP requests to approved origins and IPs.
// Use a Guard's Client for the redirect policy and ReadBody for a bounded read.
// Address filtering complements, but cannot replace, network egress controls.
package ssrf

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

var (
	// ErrSchemeNotAllowed indicates a protocol outside the configured set.
	ErrSchemeNotAllowed = errors.New("ssrf: scheme not allowed")
	// ErrHostNotAllowed indicates a disallowed, ambiguous or mismatched authority.
	ErrHostNotAllowed = errors.New("ssrf: host not allowed")
	// ErrPortNotAllowed indicates a malformed or disallowed port.
	ErrPortNotAllowed = errors.New("ssrf: port not allowed")
	// ErrIPBlocked indicates an invalid or prohibited address at connection time.
	ErrIPBlocked = errors.New("ssrf: ip address blocked")
	// ErrTooManyRedirects indicates that following the next hop would exceed the limit.
	ErrTooManyRedirects = errors.New("ssrf: too many redirects")
	// ErrResponseTooLarge indicates the decoded body exceeded the supplied limit.
	ErrResponseTooLarge = errors.New("ssrf: response body too large")
)

type config struct {
	hosts     []string
	schemes   []string
	ports     []int
	blocked   []netip.Prefix
	redirects int
}

// Option configures a Guard before first use.
type Option func(*config)

// WithAllowedHosts restricts names to exact hosts and *.example.org subdomains,
// replacing any previously configured host list. An empty list permits all
// hosts subject to the remaining checks. Use ASCII (including punycode) and
// specify ports separately.
func WithAllowedHosts(hosts ...string) Option {
	hosts = slices.Clone(hosts)
	return func(c *config) { c.hosts = slices.Clone(hosts) }
}

// WithAllowedSchemes selects http, https or both. The default is https.
func WithAllowedSchemes(schemes ...string) Option {
	schemes = slices.Clone(schemes)
	return func(c *config) { c.schemes = slices.Clone(schemes) }
}

// WithAllowedPorts replaces the scheme defaults with an explicit set.
func WithAllowedPorts(ports ...int) Option {
	ports = slices.Clone(ports)
	return func(c *config) { c.ports = slices.Clone(ports) }
}

// WithBlockedPrefixes adds network restrictions to the mandatory address checks.
func WithBlockedPrefixes(prefixes ...netip.Prefix) Option {
	prefixes = slices.Clone(prefixes)
	return func(c *config) { c.blocked = append(c.blocked, prefixes...) }
}

// WithMaxRedirects limits the number of redirects followed by Client.
// Zero prevents following any redirect. The default is five.
func WithMaxRedirects(n int) Option { return func(c *config) { c.redirects = n } }

// Guard holds an immutable outbound policy and shared connection pool.
// Construct it with New. Its methods may be used concurrently.
type Guard struct {
	cfg       config
	transport *transport
}

// New validates options and constructs a reusable Guard.
func New(opts ...Option) (*Guard, error) {
	c := config{
		schemes:   []string{"https"},
		redirects: 5,
		blocked:   []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}
	if c.redirects < 0 {
		return nil, fmt.Errorf("ssrf: negative redirect limit %d", c.redirects)
	}
	if len(c.schemes) == 0 {
		return nil, ErrSchemeNotAllowed
	}
	for i, s := range c.schemes {
		scheme := strings.ToLower(s)
		if scheme != "https" && scheme != "http" {
			return nil, ErrSchemeNotAllowed
		}
		c.schemes[i] = scheme
	}
	for _, p := range c.ports {
		if p < 1 || p > 65535 {
			return nil, ErrPortNotAllowed
		}
	}
	for i, h := range c.hosts {
		raw, wild := strings.CutPrefix(h, "*.")
		host, err := normalizeHost(raw)
		if err != nil {
			return nil, err
		}
		if wild {
			if _, err := netip.ParseAddr(host); err == nil {
				return nil, ErrHostNotAllowed
			}
			host = "*." + host
		}
		c.hosts[i] = host
	}
	for _, p := range c.blocked {
		if !p.IsValid() || p.Addr().Is4In6() {
			return nil, ErrIPBlocked
		}
	}
	g := &Guard{cfg: c}
	g.transport = g.newTransport()
	return g, nil
}

func normalizeHost(raw string) (string, error) {
	if ip, err := netip.ParseAddr(raw); err == nil {
		if ip.Zone() != "" {
			return "", ErrHostNotAllowed
		}
		return ip.Unmap().String(), nil
	}
	name := strings.TrimSuffix(raw, ".")
	if len(name) > 253 {
		return "", ErrHostNotAllowed
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrHostNotAllowed
		}
		for i := range len(label) {
			b := label[i]
			if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-') {
				return "", ErrHostNotAllowed
			}
		}
	}
	return strings.ToLower(name), nil
}

type authority struct {
	host string
	port int
}

func parseAuthority(raw string, defaultPort int) (authority, error) {
	var a authority
	host, port, explicit := strings.Cut(raw, ":")
	if strings.HasPrefix(raw, "[") {
		inner, tail, ok := strings.Cut(raw[1:], "]")
		ip, err := netip.ParseAddr(inner)
		if !ok || err != nil || !ip.Is6() {
			return a, ErrHostNotAllowed
		}
		host = inner
		port, explicit = strings.CutPrefix(tail, ":")
		if tail != "" && !explicit {
			return a, ErrHostNotAllowed
		}
	}
	normalized, err := normalizeHost(host)
	if err != nil {
		return a, err
	}
	a.host = normalized
	a.port = defaultPort
	if explicit {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return a, ErrPortNotAllowed
		}
		a.port = int(n)
	}
	return a, nil
}

func (g *Guard) allowsHost(host string) bool {
	for _, pattern := range g.cfg.hosts {
		if pattern == host {
			return true
		}
		if suffix, wild := strings.CutPrefix(pattern, "*"); wild && strings.HasSuffix(host, suffix) {
			if _, err := netip.ParseAddr(host); err != nil {
				return true
			}
		}
	}
	return len(g.cfg.hosts) == 0
}

// CheckURL checks a complete HTTP(S) URL without resolving DNS.
// Use Transport to also check the actual connection and Host override.
func (g *Guard) CheckURL(u *url.URL) error {
	_, err := g.checkAuthority(u, "")
	return err
}

func (g *Guard) checkAuthority(u *url.URL, override string) (string, error) {
	if u == nil || u.Opaque != "" || u.User != nil {
		return "", ErrHostNotAllowed
	}
	scheme := strings.ToLower(u.Scheme)
	if !slices.Contains(g.cfg.schemes, scheme) {
		return "", ErrSchemeNotAllowed
	}
	port := 443
	if scheme == "http" {
		port = 80
	}
	a, err := parseAuthority(u.Host, port)
	if err != nil {
		return "", err
	}
	if !g.allowsHost(a.host) {
		return "", ErrHostNotAllowed
	}
	if override != "" && override != u.Host {
		other, err := parseAuthority(override, port)
		if err != nil || a != other {
			return "", ErrHostNotAllowed
		}
	}
	if len(g.cfg.ports) == 0 && a.port != port || len(g.cfg.ports) > 0 && !slices.Contains(g.cfg.ports, a.port) {
		return "", ErrPortNotAllowed
	}
	return scheme, nil
}

// CheckAddr rejects scoped, invalid, non-global-unicast, private, carrier
// grade NAT and explicitly blocked addresses, including mapped IPv4.
func (g *Guard) CheckAddr(addr netip.Addr) error {
	if !addr.IsValid() || addr.Zone() != "" {
		return ErrIPBlocked
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return ErrIPBlocked
	}
	for _, p := range g.cfg.blocked {
		if p.Contains(addr) {
			return ErrIPBlocked
		}
	}
	return nil
}
