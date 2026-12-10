//go:build !unix

package host

import "net"

func isIPv6OnlyListener(net.Listener) bool { return false }
