//go:build windows

package redirector

import (
	"fmt"
	"net"
	"slices"
	"testing"
	"time"
)

func TestPortConflicts(t *testing.T) {
	for _, tc := range []struct{ network, address, host string }{
		{"tcp4", "127.0.0.1:0", "0.0.0.0"},
		{"tcp6", "[::1]:0", "::"},
	} {
		t.Run(tc.network, func(t *testing.T) {
			ln, err := net.Listen(tc.network, tc.address)
			if err != nil && tc.network == "tcp6" {
				t.Skipf("IPv6 loopback unavailable: %v", err)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			port := ln.Addr().(*net.TCPAddr).Port
			want := fmt.Sprintf("TCP %d（%s）", port, tc.host)
			if busy := portConflicts(port); !slices.Contains(busy, want) {
				t.Fatalf("portConflicts(%d) = %v, want %q", port, busy, want)
			}

			client, err := net.DialTimeout(tc.network, ln.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ln.Close()
			if busy := portConflicts(port); slices.Contains(busy, want) {
				t.Fatalf("portConflicts(%d) = %v with only an established connection", port, busy)
			}
		})
	}
}

func TestUDPRelayPortConflicts(t *testing.T) {
	for _, tc := range []struct{ network, host string }{{"udp4", "127.0.0.1"}, {"udp6", "::1"}} {
		t.Run(tc.network, func(t *testing.T) {
			socket, err := net.ListenPacket(tc.network, net.JoinHostPort(tc.host, "34011"))
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			busy := RelayPortConflicts()
			if !slices.Contains(busy, "UDP 34011（"+tc.host+"）") {
				t.Fatalf("missing %s: %v", tc.network, busy)
			}
		})
	}
}
