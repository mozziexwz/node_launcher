package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"

	"github.com/mozziexwz/node_launcher/internal/dnsx"
)

// RelayTarget is the single TCP entrance of the active profile, or the reason
// none could be chosen.
type RelayTarget struct {
	Address string
	Port    int
	Err     string
}

// RelayTargetFromProfile follows the legacy Get-LatencyTargets rules: exactly
// one server with exactly one TCP binding and no port range.
func RelayTargetFromProfile(p *appctlpb.ClientProfile) RelayTarget {
	target := RelayTarget{Err: "无法唯一确定测试目标"}
	if p == nil {
		return target
	}
	var servers []*appctlpb.ServerEndpoint
	for _, s := range p.GetServers() {
		if s != nil {
			servers = append(servers, s)
		}
	}
	var tcp []*appctlpb.PortBinding
	hasUDP := false
	for _, s := range servers {
		for _, b := range s.GetPortBindings() {
			switch {
			case b == nil:
			case b.GetProtocol() == appctlpb.TransportProtocol_TCP:
				tcp = append(tcp, b)
			case b.GetProtocol() == appctlpb.TransportProtocol_UDP:
				hasUDP = true
			}
		}
	}
	if len(tcp) == 0 {
		if hasUDP {
			target.Err = "无 TCP 测试端口"
		}
		return target
	}
	if len(servers) != 1 || len(tcp) != 1 || strings.TrimSpace(tcp[0].GetPortRange()) != "" {
		return target
	}
	port := int(tcp[0].GetPort())
	address := strings.TrimSpace(servers[0].GetDomainName())
	if address == "" {
		address = strings.TrimSpace(servers[0].GetIpAddress())
	}
	if port < 1 || port > 65535 || address == "" {
		return target
	}
	return RelayTarget{Address: address, Port: port}
}

// HostPort joins host and port, putting an IPv6 address in brackets:
// "192.0.2.10:443", "[2001:db8::1]:443".
func HostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// RelayLookup resolves an entrance domain the way the core does: through
// the shared dnsx.Entrance, which asks DoH when this computer's DNS answers
// with a Fake-IP. Tests replace it.
var RelayLookup = func(ctx context.Context, host string) ([]net.IP, error) {
	return dnsx.Entrance.LookupIP(ctx, "ip", host)
}

// The core dials only the first address of an entrance domain, so the shared
// resolver moves IPv6 addresses this computer cannot reach to the end.
func init() {
	dnsx.Entrance.SetIPv6Reachable(func(ip net.IP) bool { return IPv6Route(ip) == nil })
}

// RelayResolveTimeout bounds resolving the entrance domain: the system
// lookup, and DoH when the system answer is a Fake-IP or fails.
const RelayResolveTimeout = 4 * time.Second

// ResolveRelay returns the addresses to try for the entrance, in the order
// the core would use them, or a reason. An IP literal is the only candidate;
// a domain name gives every address it resolves to, IPv4 and IPv6, in the
// order the core uses (it dials the first one).
func ResolveRelay(address string, timeout time.Duration) ([]net.IP, string) {
	if ip := net.ParseIP(address); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		return []net.IP{ip}, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	addrs, err := RelayLookup(ctx, address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "中转域名解析超时"
		}
		return nil, "中转域名解析失败"
	}
	var ips []net.IP
	seen := make(map[string]bool)
	for _, ip := range addrs {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if ip == nil || ip.IsUnspecified() || seen[ip.String()] {
			continue
		}
		seen[ip.String()] = true
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		return nil, "中转域名没有解析到地址"
	}
	return ips, ""
}

// NoIPv6 is shown when the entrance is IPv6 and this computer has no IPv6
// network that can reach it.
const NoIPv6 = "本机没有可用的 IPv6 网络，无法连接 IPv6 中转入口；请换用 IPv4 线路或开启本机/路由器的 IPv6"

// ErrNoIPv6 carries NoIPv6.
var ErrNoIPv6 = errors.New(NoIPv6)

// IPv6Source returns the source address Windows would use to reach ip. A UDP
// "connect" only picks the route and the source address; nothing is sent.
// It is a variable so tests can stand in for this computer's network.
var IPv6Source = func(ip net.IP) (net.IP, error) {
	c, err := net.DialUDP("udp6", nil, &net.UDPAddr{IP: ip, Port: 9})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP, nil
}

// IPv6Route reports ErrNoIPv6 when ip is IPv6 and this computer has no
// usable IPv6 route to it: no route at all, or only a Teredo tunnel
// (2001::/32) or link-local address to send from. IPv4 is never checked.
func IPv6Route(ip net.IP) error {
	if ip.To4() != nil {
		return nil
	}
	src, err := IPv6Source(ip)
	if err != nil || src == nil || src.IsUnspecified() {
		return ErrNoIPv6
	}
	if ip.IsLoopback() {
		return nil
	}
	if src.IsLoopback() || src.IsLinkLocalUnicast() || isTeredo(src) {
		return ErrNoIPv6
	}
	return nil
}

func isTeredo(ip net.IP) bool {
	return len(ip) == net.IPv6len && ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0 && ip[3] == 0
}

// EntranceLatency measures direct TCP connect time to the entrance. The
// candidates are tried in order until one connects; that one takes the
// remaining attempts and is returned with the result. When none connects,
// the attempts go to the first candidate, the one the core uses. IPv6
// candidates this computer cannot reach are skipped; when that leaves none,
// the result says there is no IPv6.
func EntranceLatency(ips []net.IP, port, count int, timeout time.Duration) (Result, net.IP) {
	var reachable []net.IP
	for _, ip := range ips {
		if IPv6Route(ip) == nil {
			reachable = append(reachable, ip)
		}
	}
	if len(ips) == 0 {
		return Result{TotalCount: count, Errors: []string{"没有可测的中转地址"}}, nil
	}
	if len(reachable) == 0 {
		return Result{TotalCount: count, Errors: []string{NoIPv6}}, ips[0]
	}
	samples := make([]Sample, 0, count)
	chosen := reachable[0]
	if count > 0 {
		var first Sample
		for i, ip := range reachable {
			s := measureTCPConnect(ip, port, timeout)
			if i == 0 {
				first = s
			}
			if s.OK {
				chosen, first = ip, s
				break
			}
		}
		samples = append(samples, first)
	}
	for len(samples) < count {
		samples = append(samples, measureTCPConnect(chosen, port, timeout))
	}
	return NewResult(samples), chosen
}

func measureTCPConnect(ip net.IP, port int, timeout time.Duration) Sample {
	d := net.Dialer{Timeout: timeout}
	network := "tcp4"
	if ip.To4() == nil {
		network = "tcp6"
	}
	start := time.Now()
	conn, err := d.Dial(network, HostPort(ip.String(), port))
	elapsed := time.Since(start)
	if err != nil {
		return Sample{Err: tcpFailureReason(err, timeout)}
	}
	conn.Close()
	if elapsed > timeout {
		return Sample{Err: fmt.Sprintf("连接超时（%d ms）", timeout.Milliseconds())}
	}
	return Sample{OK: true, Duration: elapsed}
}

func tcpFailureReason(err error, timeout time.Duration) string {
	if isTimeout(err) {
		return fmt.Sprintf("连接超时（%d ms）", timeout.Milliseconds())
	}
	if e, ok := errnoOf(err); ok {
		switch {
		case e == wsaeTimedOut: // Windows gave up before our deadline
			return fmt.Sprintf("连接超时（%d ms）", timeout.Milliseconds())
		case e == wsaeConnRefused:
			return "目标拒绝连接"
		case e == wsaeNetUnreach:
			return "目标网络不可达"
		case e == wsaeHostUnreach:
			return "目标主机不可达"
		case e == wsaeConnReset:
			return "连接被重置"
		case e == wsaeAFNoSupport:
			return "本机未启用 IPv6"
		case e == wsaeAddrNotAvail:
			return "本机没有可用的源地址"
		}
	}
	return failureReason(err)
}
