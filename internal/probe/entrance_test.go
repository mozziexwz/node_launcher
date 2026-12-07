package probe

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"google.golang.org/protobuf/proto"
)

func binding(port int32, protocol appctlpb.TransportProtocol, portRange string) *appctlpb.PortBinding {
	b := &appctlpb.PortBinding{Protocol: protocol.Enum()}
	if port != 0 {
		b.Port = proto.Int32(port)
	}
	if portRange != "" {
		b.PortRange = proto.String(portRange)
	}
	return b
}

func server(ip, domain string, bindings ...*appctlpb.PortBinding) *appctlpb.ServerEndpoint {
	return &appctlpb.ServerEndpoint{IpAddress: proto.String(ip), DomainName: proto.String(domain), PortBindings: bindings}
}

func TestRelayTargetFromProfile(t *testing.T) {
	tcp := appctlpb.TransportProtocol_TCP
	udp := appctlpb.TransportProtocol_UDP
	cases := []struct {
		name    string
		servers []*appctlpb.ServerEndpoint
		want    RelayTarget
	}{
		{"single tcp", []*appctlpb.ServerEndpoint{server("192.0.2.10", "", binding(8964, tcp, ""))},
			RelayTarget{Address: "192.0.2.10", Port: 8964}},
		{"domain preferred", []*appctlpb.ServerEndpoint{server("192.0.2.10", " node.example ", binding(8964, tcp, ""))},
			RelayTarget{Address: "node.example", Port: 8964}},
		{"udp only", []*appctlpb.ServerEndpoint{server("192.0.2.10", "", binding(8964, udp, ""))},
			RelayTarget{Err: "无 TCP 测试端口"}},
		{"port range", []*appctlpb.ServerEndpoint{server("192.0.2.10", "", binding(0, tcp, "2012-2022"))},
			RelayTarget{Err: "无法唯一确定测试目标"}},
		{"two tcp bindings", []*appctlpb.ServerEndpoint{server("192.0.2.10", "", binding(1, tcp, ""), binding(2, tcp, ""))},
			RelayTarget{Err: "无法唯一确定测试目标"}},
		{"two servers", []*appctlpb.ServerEndpoint{server("192.0.2.10", "", binding(1, tcp, "")), server("192.0.2.20", "", binding(2, udp, ""))},
			RelayTarget{Err: "无法唯一确定测试目标"}},
		{"no servers", nil, RelayTarget{Err: "无法唯一确定测试目标"}},
	}
	for _, c := range cases {
		got := RelayTargetFromProfile(&appctlpb.ClientProfile{Servers: c.servers})
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestResolveRelayLiterals(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"192.0.2.10", "192.0.2.10"},
		{"2001:4860:4860::8888", "2001:4860:4860::8888"},
		{"::ffff:192.0.2.10", "192.0.2.10"},
	} {
		ips, reason := ResolveRelay(c.in, time.Second)
		if reason != "" || len(ips) != 1 || ips[0].String() != c.want {
			t.Errorf("%s: %v %q", c.in, ips, reason)
		}
	}
}

func TestHostPortBracketsIPv6(t *testing.T) {
	for _, c := range []struct {
		host string
		want string
	}{
		{"192.0.2.10", "192.0.2.10:443"},
		{"2001:db8::1", "[2001:db8::1]:443"},
		{"relay.example", "relay.example:443"},
	} {
		if got := HostPort(c.host, 443); got != c.want {
			t.Errorf("%s: %q, want %q", c.host, got, c.want)
		}
	}
}

// listenAccepting serves TCP on network/address, closing every connection.
func listenAccepting(t *testing.T, network, address string) (int, func()) {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		t.Skipf("%s %s unavailable: %v", network, address, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { ln.Close() }
}

func ips(list ...string) []net.IP {
	var out []net.IP
	for _, s := range list {
		out = append(out, net.ParseIP(s))
	}
	return out
}

func TestEntranceLatencyLocal(t *testing.T) {
	port, stop := listenAccepting(t, "tcp4", "127.0.0.1:0")
	r, used := EntranceLatency(ips("127.0.0.1"), port, 3, 2*time.Second)
	if r.SuccessCount != 3 || used.String() != "127.0.0.1" {
		t.Fatalf("result = %+v via %v", r, used)
	}
	stop()
	r, _ = EntranceLatency(ips("127.0.0.1"), port, 1, 2*time.Second)
	if r.SuccessCount != 0 || r.Errors[0] != "目标拒绝连接" {
		t.Fatalf("closed port: %+v", r)
	}
}

// An IPv6 entrance is dialed on an IPv6 socket; refusals and timeouts are
// told apart.
func TestEntranceLatencyIPv6Loopback(t *testing.T) {
	port, stop := listenAccepting(t, "tcp6", "[::1]:0")
	r, used := EntranceLatency(ips("::1"), port, 3, 2*time.Second)
	if r.SuccessCount != 3 || used.String() != "::1" {
		t.Fatalf("result = %+v via %v", r, used)
	}
	stop()
	r, _ = EntranceLatency(ips("::1"), port, 2, 2*time.Second)
	if r.SuccessCount != 0 || len(r.Errors) != 1 || r.Errors[0] != "目标拒绝连接" {
		t.Fatalf("closed port: %+v", r)
	}
}

// A timeout, a refusal and a missing route each say what happened. Loopback
// cannot be made to time out reliably (a connect there completes at once),
// so the reasons are checked on the errors a dial returns.
func TestTCPFailureReasons(t *testing.T) {
	dialErr := func(errno syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp6", Err: os.NewSyscallError("connectex", errno)}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Net: "tcp6", Err: os.ErrDeadlineExceeded}, "连接超时（2000 ms）"},
		{dialErr(wsaeTimedOut), "连接超时（2000 ms）"},
		{dialErr(wsaeConnRefused), "目标拒绝连接"},
		{dialErr(wsaeNetUnreach), "目标网络不可达"},
		{dialErr(wsaeHostUnreach), "目标主机不可达"},
		{dialErr(wsaeConnReset), "连接被重置"},
		{dialErr(wsaeAFNoSupport), "本机未启用 IPv6"},
		{dialErr(wsaeAddrNotAvail), "本机没有可用的源地址"},
	} {
		if got := tcpFailureReason(c.err, 2*time.Second); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

// The candidates of a domain entrance are tried in order; the one that
// connects takes the remaining attempts and is the one shown.
func TestEntranceLatencyTriesCandidatesInOrder(t *testing.T) {
	port, stop := listenAccepting(t, "tcp6", "[::1]:0")
	defer stop()
	r, used := EntranceLatency(ips("127.0.0.1", "::1"), port, 3, 2*time.Second)
	if used.String() != "::1" || r.SuccessCount != 3 || r.TotalCount != 3 {
		t.Fatalf("result = %+v via %v", r, used)
	}
	// None connects: the attempts go to the first, the one the core uses.
	stop()
	r, used = EntranceLatency(ips("127.0.0.1", "::1"), port, 2, 2*time.Second)
	if used.String() != "127.0.0.1" || r.SuccessCount != 0 || r.TotalCount != 2 {
		t.Fatalf("result = %+v via %v", r, used)
	}
}

func withIPv6Source(t *testing.T, src string, err error) {
	t.Helper()
	old := IPv6Source
	IPv6Source = func(net.IP) (net.IP, error) { return net.ParseIP(src), err }
	t.Cleanup(func() { IPv6Source = old })
}

func TestIPv6Route(t *testing.T) {
	public := net.ParseIP("2001:4860:4860::8888")
	for _, c := range []struct {
		name string
		src  string
		err  error
		ok   bool
	}{
		{"native IPv6", "240e:3b0:1234::5", nil, true},
		{"ULA behind NAT66", "fd00::5", nil, true},
		{"no route", "", errors.New("connect: A socket operation was attempted to an unreachable network."), false},
		{"Teredo only", "2001:0:4136:e378::1", nil, false},
		{"link-local only", "fe80::1", nil, false},
	} {
		withIPv6Source(t, c.src, c.err)
		if err := IPv6Route(public); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	withIPv6Source(t, "", errors.New("never asked"))
	if err := IPv6Route(net.ParseIP("192.0.2.10")); err != nil {
		t.Errorf("IPv4 is never checked: %v", err)
	}
}

// Without IPv6, an IPv6 entrance is not dialed: the result says why. An
// IPv4 candidate of the same domain is still measured.
func TestEntranceLatencyWithoutIPv6(t *testing.T) {
	withIPv6Source(t, "", errors.New("unreachable"))
	r, used := EntranceLatency(ips("2001:4860:4860::8888"), 443, 3, 2*time.Second)
	if r.SuccessCount != 0 || r.TotalCount != 3 || r.Errors[0] != NoIPv6 || used.String() != "2001:4860:4860::8888" {
		t.Fatalf("result = %+v via %v", r, used)
	}
	if !strings.Contains(r.Compact(), "本机没有可用的 IPv6 网络") {
		t.Fatalf("compact %q", r.Compact())
	}
	port, stop := listenAccepting(t, "tcp4", "127.0.0.1:0")
	defer stop()
	r, used = EntranceLatency(ips("2001:4860:4860::8888", "127.0.0.1"), port, 3, 2*time.Second)
	if r.SuccessCount != 3 || used.String() != "127.0.0.1" {
		t.Fatalf("result = %+v via %v", r, used)
	}
}

// On this computer: IPv6 loopback always has a route.
func TestIPv6RouteLoopback(t *testing.T) {
	if _, stop := listenAccepting(t, "tcp6", "[::1]:0"); stop != nil {
		stop()
	}
	if err := IPv6Route(net.ParseIP("::1")); err != nil {
		t.Fatalf("::1: %v", err)
	}
}

// ResolveRelay takes the core's resolver, so the check measures the address
// the core connects to.
func TestResolveRelayUsesRelayLookup(t *testing.T) {
	saved := RelayLookup
	t.Cleanup(func() { RelayLookup = saved })
	RelayLookup = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("203.0.113.10"), net.ParseIP("::ffff:203.0.113.10"), net.ParseIP("2001:db8::10"), net.IPv4zero}, nil
	}
	ips, reason := ResolveRelay("relay.example", time.Second)
	if reason != "" || len(ips) != 2 || ips[0].String() != "203.0.113.10" || ips[1].String() != "2001:db8::10" {
		t.Fatalf("got %v %q", ips, reason)
	}
	RelayLookup = func(context.Context, string) ([]net.IP, error) {
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	if _, reason := ResolveRelay("relay.example", time.Second); reason != "中转域名解析失败" {
		t.Fatalf("reason %q", reason)
	}
}
