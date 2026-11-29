package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
)

// withUDP adds what a node that serves UDP writes: a UDP binding on the TCP
// port, right after the TCP one.
func withUDP(t *testing.T, raw []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	server := m["profiles"].([]any)[0].(map[string]any)["servers"].([]any)[0].(map[string]any)
	bindings := server["portBindings"].([]any)
	tcp := bindings[0].(map[string]any)
	server["portBindings"] = append(bindings, map[string]any{"port": tcp["port"], "protocol": "UDP"})
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mieru picks a random binding for every underlying connection, so the core
// must run on the chosen transport's binding alone.
func TestForTransportKeepsOneTransport(t *testing.T) {
	cfg, err := ParseConfig(withUDP(t, loadExample(t)))
	if err != nil {
		t.Fatal(err)
	}
	if tcp, udp := cfg.Transports(); !tcp || !udp {
		t.Fatalf("transports tcp=%v udp=%v, want both", tcp, udp)
	}
	for _, c := range []struct {
		transport string
		want      appctlpb.TransportProtocol
	}{{TransportTCP, appctlpb.TransportProtocol_TCP}, {TransportUDP, appctlpb.TransportProtocol_UDP}, {"", appctlpb.TransportProtocol_TCP}} {
		run, err := cfg.ForTransport(c.transport)
		if err != nil {
			t.Fatal(err)
		}
		bindings := run.Profile.GetServers()[0].GetPortBindings()
		if len(bindings) != 1 || bindings[0].GetProtocol() != c.want || bindings[0].GetPort() != 8964 {
			t.Fatalf("%q kept %v", c.transport, bindings)
		}
		if run.Profile.GetUser().GetName() != "test-user" || run.Profile.GetMtu() != 1400 {
			t.Fatalf("%q lost profile settings", c.transport)
		}
	}
	if len(cfg.Profile.GetServers()[0].GetPortBindings()) != 2 {
		t.Fatal("ForTransport changed the loaded configuration")
	}

	// The embedded mieru accepts a UDP-only profile and serves SOCKS5 on it.
	udp, err := cfg.ForTransport(TransportUDP)
	if err != nil {
		t.Fatal(err)
	}
	e, err := Start(udp, 0)
	if err != nil {
		t.Fatalf("UDP core: %v", err)
	}
	e.Close()

	tcpOnly, err := ParseConfig(loadExample(t))
	if err != nil {
		t.Fatal(err)
	}
	if tcp, udp := tcpOnly.Transports(); !tcp || udp {
		t.Fatalf("TCP-only configuration: tcp=%v udp=%v", tcp, udp)
	}
	if _, err := tcpOnly.ForTransport(TransportUDP); err == nil {
		t.Fatal("UDP was taken from a configuration without a UDP binding")
	}
}

// withEntrance sets the server's ipAddress and domainName.
func withEntrance(t *testing.T, raw []byte, ip, domain string) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	server := m["profiles"].([]any)[0].(map[string]any)["servers"].([]any)[0].(map[string]any)
	server["ipAddress"] = ip
	server["domainName"] = domain
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An IPv6 entrance is accepted and kept in canonical form, so it compares,
// shows and dials the same however it was written. IPv4 is unchanged.
func TestParseConfigAcceptsPublicEntrances(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"192.0.2.10", "192.0.2.10"},
		{"2001:4860:4860::8888", "2001:4860:4860::8888"},
		{"2001:4860:4860:0:0:0:0:8888", "2001:4860:4860::8888"},
		{"2606:4700:4700::1111", "2606:4700:4700::1111"},
		{"2606:4700:4700:0000:0000:0000:0000:1111", "2606:4700:4700::1111"},
		{"2400:CB00:2049:1::A29F:1804", "2400:cb00:2049:1::a29f:1804"},
	} {
		cfg, err := ParseConfig(withEntrance(t, loadExample(t), c.in, ""))
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if got := cfg.Profile.GetServers()[0].GetIpAddress(); got != c.want {
			t.Errorf("%s: kept as %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseConfigRejectsNonPublicIPv6(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"::ffff:192.0.2.10", "IPv4 映射地址，请直接填写 IPv4 地址 192.0.2.10"},
		{"::ffff:c000:20a", "IPv4 映射地址，请直接填写 IPv4 地址 192.0.2.10"},
		{"::1", "本机回环地址"},
		{"::", "未指定地址"},
		{"fe80::1", "链路本地地址"},
		{"FE80::abcd", "链路本地地址"},
		{"fd12:3456:789a::1", "内网地址（ULA）"},
		{"fc00::1", "内网地址（ULA）"},
		{"2001:db8::1", "文档示例地址"},
		{"2001:DB8:0:0::10", "文档示例地址"},
		{"3fff::1", "文档示例地址"},
		{"ff02::1", "组播地址"},
		{"fec0::1", "保留地址"},
		{"::192.0.2.10", "保留地址"},
		{"2001:0:4136:e378::1", "Teredo 隧道地址"},
		{"2002:c000:20a::1", "6to4 隧道地址"},
		{"2001:2::1", "保留地址"},
		{"2001:10::1", "保留地址"},
		{"2001:2f::1", "保留地址"},
		{"5f00::1", "保留地址"},
		{"64:ff9b::c000:20a", "保留地址"},
	} {
		_, err := ParseConfig(withEntrance(t, loadExample(t), c.in, ""))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.in, err, c.want)
		}
	}
}

// A server with a domain name is dialed by name; its ipAddress does not decide.
func TestParseConfigDomainEntranceKeepsIPUnchecked(t *testing.T) {
	cfg, err := ParseConfig(withEntrance(t, loadExample(t), "fe80::1", "relay.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if s := cfg.Profile.GetServers()[0]; s.GetDomainName() != "relay.example.com" {
		t.Fatalf("server %+v", s)
	}
}
