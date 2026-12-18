package host

import (
	"errors"
	"net"
	"reflect"
	"syscall"
	"testing"
)

func TestValidIP(t *testing.T) {
	tests := []struct {
		addr   string
		expect bool
	}{
		{"127.0.0.1", false},
		{"255.255.255.255", false},
		{"0.0.0.0", false},
		{"localhost", false},
		{"10.1.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"9.255.255.255", true},
		{"10.0.0.0", true},
		{"10.255.255.255", true},
		{"11.0.0.0", true},
		{"172.15.255.255", true},
		{"172.16.0.0", true},
		{"172.16.255.255", true},
		{"172.23.18.255", true},
		{"172.31.255.255", true},
		{"172.31.0.0", true},
		{"172.32.0.0", true},
		{"192.167.255.255", true},
		{"192.168.0.0", true},
		{"192.168.255.255", true},
		{"192.169.0.0", true},
		{"fbff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"fc00::", true},
		{"fcff:1200:0:44::", true},
		{"fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"fe00::", true},
	}
	for _, test := range tests {
		t.Run(test.addr, func(t *testing.T) {
			res := isValidIP(net.ParseIP(test.addr))
			if res != test.expect {
				t.Fatalf("expected %t got %t", test.expect, res)
			}
		})
	}
	if isValidIP(nil) {
		t.Fatal("expected nil IP to be invalid")
	}
}

func TestExtractFromInterfaces(t *testing.T) {
	ipAddr := func(s string) net.Addr {
		return &net.IPAddr{IP: net.ParseIP(s)}
	}
	ipNet := func(s string) net.Addr {
		return &net.IPNet{IP: net.ParseIP(s), Mask: net.CIDRMask(24, 32)}
	}

	t.Run("lowest_index_without_valid_ip_does_not_block_next_valid_index", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 5, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.5")}},
			{index: 2, flags: net.FlagUp, addrs: nil},
			{index: 3, flags: net.FlagUp, addrs: []net.Addr{ipAddr("10.0.0.3")}},
		}, ipPreferV4)
		if got == nil || got.String() != "10.0.0.3" {
			t.Fatalf("expected 10.0.0.3, got %v", got)
		}
	})

	t.Run("lowest_index_with_only_loopback_does_not_block_next_valid_index", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 5, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.5")}},
			{index: 2, flags: net.FlagUp, addrs: []net.Addr{ipAddr("127.0.0.1")}},
			{index: 3, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.3")}},
		}, ipPreferV4)
		if got == nil || got.String() != "10.0.0.3" {
			t.Fatalf("expected 10.0.0.3, got %v", got)
		}
	})

	t.Run("down_interface_ignored_and_higher_index_skipped", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 1, flags: 0, addrs: []net.Addr{ipAddr("10.0.0.1")}},
			{index: 3, flags: net.FlagUp, addrs: []net.Addr{ipAddr("10.0.0.3")}},
			{index: 4, flags: net.FlagUp, addrs: []net.Addr{ipAddr("10.0.0.4")}},
		}, ipPreferV4)
		if got == nil || got.String() != "10.0.0.3" {
			t.Fatalf("expected 10.0.0.3, got %v", got)
		}
	})

	t.Run("prefers_ipv4_over_ipv6_within_same_interface", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{
				index: 2,
				flags: net.FlagUp,
				addrs: []net.Addr{
					&net.TCPAddr{IP: net.ParseIP("10.0.0.9"), Port: 80},
					ipAddr("fc00::1"),
					ipNet("10.0.0.2"),
				},
			},
		}, ipPreferV4)
		if got == nil || got.String() != "10.0.0.2" {
			t.Fatalf("expected 10.0.0.2, got %v", got)
		}
	})

	t.Run("ipv6_only_preference_skips_ipv4", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 1, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.1")}},
			{index: 2, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.2"), ipAddr("fc00::2")}},
		}, ipOnlyV6)
		if got == nil || got.String() != "fc00::2" {
			t.Fatalf("expected fc00::2, got %v", got)
		}
	})

	t.Run("ipv4_only_preference_skips_ipv6", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 1, flags: net.FlagUp, addrs: []net.Addr{ipAddr("fc00::1")}},
			{index: 2, flags: net.FlagUp, addrs: []net.Addr{ipNet("10.0.0.2")}},
		}, ipOnlyV4)
		if got == nil || got.String() != "10.0.0.2" {
			t.Fatalf("expected 10.0.0.2, got %v", got)
		}
	})

	t.Run("falls_back_to_ipv6_when_no_ipv4_present", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 2, flags: net.FlagUp, addrs: []net.Addr{ipAddr("fc00::1")}},
		}, ipPreferV4)
		if got == nil || got.String() != "fc00::1" {
			t.Fatalf("expected fc00::1, got %v", got)
		}
	})

	t.Run("returns_nil_when_no_valid_ip_found", func(t *testing.T) {
		got := extractFromInterfaces([]ifaceAddrs{
			{index: 1, flags: net.FlagUp, addrs: []net.Addr{ipAddr("127.0.0.1")}},
			{index: 2, flags: 0, addrs: []net.Addr{ipAddr("10.0.0.2")}},
		}, ipPreferV4)
		if got != nil {
			t.Fatalf("expected nil, got %v", got)
		}
	})
}

func TestExtract(t *testing.T) {
	tests := []struct {
		addr   string
		expect string
	}{
		{"127.0.0.1:80", "127.0.0.1:80"},
		{"10.0.0.1:80", "10.0.0.1:80"},
		{"172.16.0.1:80", "172.16.0.1:80"},
		{"192.168.1.1:80", "192.168.1.1:80"},
		{"0.0.0.0:80", ""},
		{"[::]:80", ""},
		{":80", ""},
	}
	for _, test := range tests {
		t.Run(test.addr, func(t *testing.T) {
			res, err := Extract(test.addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res != test.expect && (test.expect == "" && test.addr == test.expect) {
				t.Fatalf("expected %s got %s", test.expect, res)
			}
		})
	}
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0")
	if err != nil {
		t.Errorf("expected: %v got %v", nil, err)
	}
	res, err := Extract("", lis)
	if err != nil {
		t.Errorf("expected: %v got %v", nil, err)
	}
	expect, err := Extract(lis.Addr().String(), nil)
	if err != nil {
		t.Errorf("expected: %v got %v", nil, err)
	}
	if !reflect.DeepEqual(res, expect) {
		t.Errorf("expected %s got %s", expect, res)
	}
}

func TestExtract2(t *testing.T) {
	addr := "localhost:9001"
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Errorf("expected: %v got %v", nil, err)
	}
	res, err := Extract(addr, lis)
	if err != nil {
		t.Errorf("expected: %v got %v", nil, err)
	}
	if !reflect.DeepEqual(res, "localhost:9001") {
		t.Errorf("expected %s got %s", "localhost:9001", res)
	}
}

func TestPort(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port, ok := Port(lis)
	if !ok || port == 0 {
		t.Fatalf("expected: %s got %d", lis.Addr().String(), port)
	}
}

func TestExtractHostPort(t *testing.T) {
	host, port, err := ExtractHostPort("127.0.0.1:8000")
	if err != nil {
		t.Fatalf("expected: %v got %v", nil, err)
	}
	t.Logf("host port: %s,  %d", host, port)

	host, port, err = ExtractHostPort("www.bilibili.com:80")
	if err != nil {
		t.Fatalf("expected: %v got %v", nil, err)
	}
	t.Logf("host port: %s,  %d", host, port)

	host, port, err = ExtractHostPort("consul://2/33")
	if err == nil {
		t.Fatalf("expected: not nil got %v", nil)
	}
	t.Logf("host port: %s,  %d", host, port)
}

func TestIpIsUp(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fail()
	}
	for i := range interfaces {
		println(interfaces[i].Name, interfaces[i].Flags&net.FlagUp)
	}
}

type fakeAddr string

func (a fakeAddr) Network() string { return "unix" }
func (a fakeAddr) String() string  { return string(a) }

type nonTCPListener struct {
	net.Listener
}

func (l nonTCPListener) Addr() net.Addr { return fakeAddr("/tmp/test.sock") }

func TestHostCoverageEdgeCases(t *testing.T) {
	if _, _, err := ExtractHostPort("missing-port"); err == nil {
		t.Fatal("expected SplitHostPort error")
	}
	if _, _, err := ExtractHostPort("127.0.0.1:notaport"); err == nil {
		t.Fatal("expected parse error for non-numeric port")
	}
	if _, _, err := ExtractHostPort("127.0.0.1:99999"); err == nil {
		t.Fatal("expected overflow error for port > 65535")
	}
	if port, ok := Port(nonTCPListener{}); ok || port != 0 {
		t.Fatalf("Port(nonTCPListener) = (%d, %v), want (0, false)", port, ok)
	}
	if _, err := Extract("missing-port", nil); err == nil {
		t.Fatal("expected error for invalid hostPort with nil listener")
	}
	if _, err := Extract("127.0.0.1:0", nonTCPListener{}); err == nil {
		t.Fatal("expected error when listener Addr is not *net.TCPAddr")
	}
	if lis6, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::]:0"); err == nil {
		addr6, err := Extract("", lis6)
		if err != nil {
			lis6.Close()
			t.Fatalf("Extract(tcp6) = %v", err)
		}
		h, _, err := net.SplitHostPort(addr6)
		if err != nil {
			lis6.Close()
			t.Fatalf("SplitHostPort(%q) = %v", addr6, err)
		}
		ip := net.ParseIP(h)
		if ip == nil || ip.To4() != nil {
			lis6.Close()
			t.Fatalf("Extract(tcp6) = %q, want IPv6 address", addr6)
		}
		// Closed listener exercises SyscallConn/Control error path.
		lis6.Close()
		if isIPv6OnlyListener(lis6) {
			t.Fatal("expected closed tcp6 listener to return false")
		}
	}
	if isIPv6OnlyListener(tcp6StubListener{}) {
		t.Fatal("expected non-syscall.Conn listener to return false")
	}
	if isIPv6OnlyListener(errSyscallListener{}) {
		t.Fatal("expected failing SyscallConn listener to return false")
	}
	if isIPv6OnlyListener(unwrapListener{inner: nil}) {
		t.Fatal("expected nil unwrapped listener to return false")
	}
}

type tcp6StubListener struct{ net.Listener }

func (tcp6StubListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv6unspecified, Port: 80} }

type errSyscallListener struct{ tcp6StubListener }

func (errSyscallListener) SyscallConn() (syscall.RawConn, error) {
	return nil, errors.New("no raw conn")
}

type unwrapListener struct {
	tcp6StubListener
	inner net.Listener
}

func (u unwrapListener) Unwrap() net.Listener { return u.inner }
