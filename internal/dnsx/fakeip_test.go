package dnsx

import (
	"net"
	"testing"
)

func TestIsFakeIP(t *testing.T) {
	for _, c := range []struct {
		ip   string
		fake bool
	}{
		{"198.18.0.1", true},
		{"198.19.255.254", true},
		{"::ffff:198.18.3.4", true},
		{"fc00::1", true},
		{"fdfe:dcba:9876::1", true},
		{"198.17.255.255", false},
		{"198.20.0.0", false},
		{"35.155.204.207", false},
		{"2001:4860:4860::8888", false},
		{"fe80::1", false},
		{"100.64.0.1", false},
	} {
		if got := IsFakeIP(net.ParseIP(c.ip)); got != c.fake {
			t.Errorf("IsFakeIP(%s) = %v, want %v", c.ip, got, c.fake)
		}
	}
}

func TestIsNonPublicEntranceAddsCGNAT(t *testing.T) {
	for _, c := range []struct {
		ip   string
		want bool
	}{
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"198.18.0.9", true},
		{"fd00::9", true},
		{"100.128.0.1", false},
		{"203.0.113.10", false},
	} {
		if got := IsNonPublicEntrance(net.ParseIP(c.ip)); got != c.want {
			t.Errorf("IsNonPublicEntrance(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

func TestFilterFakeIP(t *testing.T) {
	in := []net.IP{net.ParseIP("198.18.0.2"), net.ParseIP("203.0.113.7"), net.IPv4zero, net.IPv6unspecified, net.ParseIP("fc00::2"), net.ParseIP("2001:db8::7")}
	got := FilterFakeIP(in)
	if len(got) != 2 || got[0].String() != "203.0.113.7" || got[1].String() != "2001:db8::7" {
		t.Fatalf("FilterFakeIP = %v", got)
	}
	if !ContainsFakeIP(in) || ContainsFakeIP(got) {
		t.Fatal("ContainsFakeIP disagrees with FilterFakeIP")
	}
}
