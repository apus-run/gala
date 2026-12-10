//go:build unix

package host

import (
	"net"
	"syscall"
)

func isIPv6OnlyListener(lis net.Listener) bool {
	if lis == nil {
		return false
	}
	tcpAddr, ok := lis.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil || tcpAddr.IP.To4() != nil {
		return false
	}
	for {
		if sc, ok := lis.(syscall.Conn); ok {
			raw, err := sc.SyscallConn()
			if err != nil {
				return false
			}
			var v6only int
			var sockErr error
			if err := raw.Control(func(fd uintptr) {
				v6only, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY)
			}); err != nil || sockErr != nil {
				return false
			}
			return v6only != 0
		}
		u, ok := lis.(interface{ Unwrap() net.Listener })
		if !ok {
			return false
		}
		if lis = u.Unwrap(); lis == nil {
			return false
		}
	}
}
