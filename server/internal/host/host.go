// Package host resolves the address a server should advertise to a
// registry; internal to the server tree | host 解析服务应向注册中心通告的地址，为 server 体系内部包.
//
// # Notes | 说明
//
// [Extract] keeps a configured host as-is (0.0.0.0 and :: are wildcards)
// and swaps in the listener's real port; when the host is a wildcard it
// picks the address of the interface with the lowest index. Internal
// package, not for external use.
// [Extract] 原样保留配置的 host（0.0.0.0 与 :: 视为通配地址），端口换成监听器
// 实际端口；host 为通配地址时按接口序号最小原则从网卡选地址。内部包，不对外使用。
package host

import (
	"fmt"
	"net"
	"strconv"
)

// ExtractHostPort from address | ExtractHostPort 从地址中拆出 host 与端口.
func ExtractHostPort(addr string) (host string, port uint64, err error) {
	var ports string
	host, ports, err = net.SplitHostPort(addr)
	if err != nil {
		return
	}
	port, err = strconv.ParseUint(ports, 10, 16) //nolint:gomnd
	if err != nil {
		return
	}
	return
}

func isValidIP(ip net.IP) bool {
	return ip != nil && ip.IsGlobalUnicast() && !ip.IsInterfaceLocalMulticast()
}

type ifaceAddrs struct {
	index int
	flags net.Flags
	addrs []net.Addr
}

type ipPreference uint8

const (
	ipPreferV4 ipPreference = iota
	ipOnlyV4
	ipOnlyV6
)

func firstValidIP(addrs []net.Addr, pref ipPreference) net.IP {
	var fallback net.IP
	for _, rawAddr := range addrs {
		var ip net.IP
		switch addr := rawAddr.(type) {
		case *net.IPAddr:
			ip = addr.IP
		case *net.IPNet:
			ip = addr.IP
		default:
			continue
		}
		if !isValidIP(ip) {
			continue
		}
		isV4 := ip.To4() != nil
		switch pref {
		case ipOnlyV4:
			if isV4 {
				return ip
			}
		case ipOnlyV6:
			if !isV4 {
				return ip
			}
		default:
			if isV4 {
				return ip
			}
			if fallback == nil {
				fallback = ip
			}
		}
	}
	return fallback
}

func extractFromInterfaces(ifaces []ifaceAddrs, pref ipPreference) net.IP {
	lowest := int(^uint(0) >> 1)
	var result net.IP
	for _, iface := range ifaces {
		if (iface.flags & net.FlagUp) == 0 {
			continue
		}
		if result != nil && iface.index >= lowest {
			continue
		}
		ip := firstValidIP(iface.addrs, pref)
		if ip == nil {
			continue
		}
		lowest = iface.index
		result = ip
	}
	return result
}

// Port return a real port | Port 返回监听器的真实端口.
func Port(lis net.Listener) (int, bool) {
	if addr, ok := lis.Addr().(*net.TCPAddr); ok {
		return addr.Port, true
	}
	return 0, false
}

// Extract returns a private addr and port.
// Extract 返回内网地址与端口：配置的 host 有效（非 0.0.0.0/::）时原样使用，
// 否则按接口序号最小原则从网卡地址中选一个.
func Extract(hostPort string, lis net.Listener) (string, error) {
	addr, port, err := net.SplitHostPort(hostPort)
	if err != nil && lis == nil {
		return "", err
	}
	if lis != nil {
		if p, ok := Port(lis); ok {
			port = strconv.Itoa(p)
		} else {
			return "", fmt.Errorf("host: failed to extract port: %v", lis.Addr())
		}
	}
	if len(addr) > 0 && (addr != "0.0.0.0" && addr != "[::]" && addr != "::") {
		return net.JoinHostPort(addr, port), nil
	}
	pref := ipPreferV4
	fallbackHost := "127.0.0.1"
	if addr == "0.0.0.0" {
		pref = ipOnlyV4
	} else if isIPv6OnlyListener(lis) {
		pref = ipOnlyV6
		fallbackHost = "::1"
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	candidates := make([]ifaceAddrs, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		candidates = append(candidates, ifaceAddrs{
			index: iface.Index,
			flags: iface.Flags,
			addrs: addrs,
		})
	}
	if result := extractFromInterfaces(candidates, pref); result != nil {
		return net.JoinHostPort(result.String(), port), nil
	}
	return net.JoinHostPort(fallbackHost, port), nil
}
