// Package engine embeds the mieru client. It loads a mieru client JSON
// configuration, builds the client multiplexer and serves a loopback-only
// SOCKS5 endpoint protected by per-session credentials. The wiring mirrors
// "mieru run", so proxied traffic takes the same code path as the standalone
// MSBOOST.exe client.
package engine

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/enfein/mieru/v3/pkg/appctl"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/common"
	"google.golang.org/protobuf/proto"
)

// Transports between the core and the node. A node that serves UDP lists a
// UDP binding next to its TCP one, on the same port.
const (
	TransportTCP = "tcp"
	TransportUDP = "udp"
)

// Config is a validated mieru client configuration and its active profile.
type Config struct {
	Client  *appctlpb.ClientConfig
	Profile *appctlpb.ClientProfile
}

// LoadConfigFile reads and validates a mieru client JSON file, the same
// format accepted by "mieru replace config".
func LoadConfigFile(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件失败：%w", err)
	}
	return ParseConfig(b)
}

// ParseConfig validates a complete mieru client JSON configuration with the
// same rules mieru applies before replacing its stored configuration.
// Fields the launcher manages itself (socks5Port, socks5Authentication,
// httpProxyPort, rpcPort) are still validated but ignored at runtime.
func ParseConfig(b []byte) (*Config, error) {
	client := &appctlpb.ClientConfig{}
	if err := common.UnmarshalJSON(b, client); err != nil {
		return nil, fmt.Errorf("不是有效的 MSBOOST 节点配置：%w", err)
	}
	if err := appctl.ValidateFullClientConfig(client); err != nil {
		return nil, fmt.Errorf("配置校验失败：%w", err)
	}
	profile, err := appctl.GetActiveProfileFromConfig(client, client.GetActiveProfile())
	if err != nil {
		return nil, fmt.Errorf("找不到当前使用的配置方案：%w", err)
	}
	if err := checkEntrances(profile); err != nil {
		return nil, fmt.Errorf("配置校验失败：%w", err)
	}
	return &Config{Client: client, Profile: profile}, nil
}

// checkEntrances rewrites each server's ipAddress in canonical form, so
// 2001:DB8::1 and 2001:db8::1 are the same entrance everywhere, and rejects
// IPv6 entrances that are not public. A server with a domain name is dialed
// by name, so its ipAddress is only canonicalized.
func checkEntrances(p *appctlpb.ClientProfile) error {
	for _, s := range p.GetServers() {
		text := s.GetIpAddress()
		if text == "" {
			continue
		}
		ip, err := EntranceIP(text)
		if err != nil {
			if s.GetDomainName() != "" {
				continue
			}
			return err
		}
		s.IpAddress = proto.String(ip.String())
	}
	return nil
}

// EntranceIP parses an entrance address. IPv4 is accepted as before; IPv6
// must be a public unicast address. An IPv4-mapped IPv6 address is turned
// away with its IPv4 form, which is what would actually be dialed.
func EntranceIP(text string) (net.IP, error) {
	ip := net.ParseIP(text)
	if ip == nil {
		return nil, fmt.Errorf("入口地址 %q 不是有效的 IP 地址", text)
	}
	if v4 := ip.To4(); v4 != nil {
		if strings.Contains(text, ":") {
			return nil, fmt.Errorf("入口地址 %s 是 IPv4 映射地址，请直接填写 IPv4 地址 %s", text, v4)
		}
		return v4, nil
	}
	if kind := nonPublicIPv6(ip); kind != "" {
		return nil, fmt.Errorf("入口地址 %s 是%s，不是公网 IPv6 地址", ip, kind)
	}
	return ip, nil
}

type ipv6Block struct {
	block *net.IPNet
	kind  string
}

func mustIPv6Block(cidr, kind string) ipv6Block {
	_, block, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return ipv6Block{block, kind}
}

// specialIPv6 are blocks inside 2000::/3 that are no public host's address,
// as the website's relay target check (internal/executor/validation.go)
// also refuses them.
var specialIPv6 = []ipv6Block{
	mustIPv6Block("2001::/32", "Teredo 隧道地址"),
	mustIPv6Block("2002::/16", "6to4 隧道地址"),
	mustIPv6Block("2001:db8::/32", "文档示例地址"),
	mustIPv6Block("3fff::/20", "文档示例地址"),
	mustIPv6Block("2001:2::/48", "保留地址"),  // benchmarking
	mustIPv6Block("2001:10::/28", "保留地址"), // ORCHID
	mustIPv6Block("2001:20::/28", "保留地址"), // ORCHIDv2
}

// nonPublicIPv6 names why a 16-byte address is not a public IPv6 entrance,
// or returns "" when it is one. Public means inside the global unicast
// block 2000::/3 and outside the special blocks above.
func nonPublicIPv6(ip net.IP) string {
	switch {
	case ip.IsLoopback():
		return "本机回环地址"
	case ip.IsUnspecified():
		return "未指定地址"
	case ip.IsLinkLocalUnicast():
		return "链路本地地址"
	case ip.IsMulticast():
		return "组播地址"
	case ip[0]&0xfe == 0xfc: // fc00::/7
		return "内网地址（ULA）"
	case ip[0]&0xe0 != 0x20: // outside 2000::/3
		return "保留地址"
	}
	for _, s := range specialIPv6 {
		if s.block.Contains(ip) {
			return s.kind
		}
	}
	return ""
}

// Transports reports which transports the active profile has bindings for.
func (c *Config) Transports() (tcp, udp bool) {
	for _, s := range c.Profile.GetServers() {
		for _, b := range s.GetPortBindings() {
			switch b.GetProtocol() {
			case appctlpb.TransportProtocol_TCP:
				tcp = true
			case appctlpb.TransportProtocol_UDP:
				udp = true
			}
		}
	}
	return tcp, udp
}

// ForTransport returns a copy whose active profile keeps only the bindings
// of one transport. mieru picks a random binding for every underlying
// connection, so a profile with both would mix them. c is not changed.
func (c *Config) ForTransport(transport string) (*Config, error) {
	want := appctlpb.TransportProtocol_TCP
	if transport == TransportUDP {
		want = appctlpb.TransportProtocol_UDP
	}
	profile := proto.Clone(c.Profile).(*appctlpb.ClientProfile)
	var servers []*appctlpb.ServerEndpoint
	for _, s := range profile.GetServers() {
		var kept []*appctlpb.PortBinding
		for _, b := range s.GetPortBindings() {
			if b.GetProtocol() == want {
				kept = append(kept, b)
			}
		}
		if len(kept) > 0 {
			s.PortBindings = kept
			servers = append(servers, s)
		}
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("节点配置里没有 %s 端口", want)
	}
	profile.Servers = servers
	return &Config{Client: c.Client, Profile: profile}, nil
}
