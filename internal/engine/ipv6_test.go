package engine

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/enfein/mieru/v3/apis/model"
	"github.com/enfein/mieru/v3/apis/server"
	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/mozziexwz/node_launcher/internal/probe"
	"google.golang.org/protobuf/proto"
)

// freeIPv6Port finds a port free for both TCP and UDP on [::1]. The system
// picks a port for one protocol and the other is tried on it, alternating
// which goes first, because Windows can reserve port ranges for one protocol
// only. If no port works the test is skipped: it checks the core's IPv6 dial,
// not the machine's port table, and the CI runner once had no such port in
// 20 TCP-first tries.
func freeIPv6Port(t *testing.T) int {
	t.Helper()
	var last error
	for i := 0; i < 50; i++ {
		first, second := "tcp6", "udp6"
		if i%2 == 1 {
			first, second = second, first
		}
		port, c, err := bindIPv6(first, 0)
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		_, c2, err := bindIPv6(second, port)
		c.Close()
		if err == nil {
			c2.Close()
			return port
		}
		last = fmt.Errorf("%s port %d: %w", second, port, err)
	}
	t.Skipf("no port free for both TCP and UDP on [::1]; last try: %v", last)
	return 0
}

// bindIPv6 binds a TCP or UDP socket on [::1]; port 0 lets the system pick.
func bindIPv6(network string, port int) (int, io.Closer, error) {
	addr := probe.HostPort("::1", port)
	if network == "tcp6" {
		ln, err := net.Listen(network, addr)
		if err != nil {
			return 0, nil, err
		}
		return ln.Addr().(*net.TCPAddr).Port, ln, nil
	}
	pc, err := net.ListenPacket(network, addr)
	if err != nil {
		return 0, nil, err
	}
	return pc.LocalAddr().(*net.UDPAddr).Port, pc, nil
}

// echoNode is a mieru server on [::1] that accepts every request and echoes
// what it receives, standing in for a node behind an IPv6 entrance.
func echoNode(t *testing.T, port int) {
	t.Helper()
	s := server.NewServer()
	err := s.Store(&server.ServerConfig{Config: &appctlpb.ServerConfig{
		ListenIPAddress: proto.String("::1"),
		PortBindings: []*appctlpb.PortBinding{
			{Port: proto.Int32(int32(port)), Protocol: appctlpb.TransportProtocol_TCP.Enum()},
			{Port: proto.Int32(int32(port)), Protocol: appctlpb.TransportProtocol_UDP.Enum()},
		},
		Users: []*appctlpb.User{{Name: proto.String("test-user"), Password: proto.String("test-password")}},
		Mtu:   proto.Int32(1400),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop() })
	go func() {
		for {
			conn, _, err := s.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				resp := &model.Response{Reply: 0, BindAddr: model.AddrSpec{IP: net.IPv4zero, Port: 0}}
				if resp.WriteToSocks5(conn) != nil {
					return
				}
				io.Copy(conn, conn)
			}()
		}
	}()
}

// The core reaches a node through an IPv6 entrance over TCP and over UDP:
// mieru dials the configured IPv6 address itself, with no IPv4-only socket
// on the way.
func TestEngineReachesIPv6Entrance(t *testing.T) {
	port := freeIPv6Port(t)
	echoNode(t, port)
	for _, transport := range []string{TransportTCP, TransportUDP} {
		t.Run(transport, func(t *testing.T) {
			cfg, err := ParseConfig(loadExample(t))
			if err != nil {
				t.Fatal(err)
			}
			// Loopback is not a public entrance, so it is set after parsing.
			s := cfg.Profile.GetServers()[0]
			s.IpAddress = proto.String("::1")
			s.PortBindings = []*appctlpb.PortBinding{
				{Port: proto.Int32(int32(port)), Protocol: appctlpb.TransportProtocol_TCP.Enum()},
				{Port: proto.Int32(int32(port)), Protocol: appctlpb.TransportProtocol_UDP.Enum()},
			}
			if cfg, err = cfg.ForTransport(transport); err != nil {
				t.Fatal(err)
			}
			e, err := Start(cfg, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			user, password := e.Credential()
			proxy := probe.Proxy{Addr: e.Addr().String(), User: user, Password: password}
			conn, err := probe.DialSOCKS5(proxy, "203.0.113.7", 443, time.Now().Add(10*time.Second))
			if err != nil {
				t.Fatalf("CONNECT through the IPv6 entrance: %v", err)
			}
			defer conn.Close()
			msg := []byte("hello over IPv6 " + transport)
			if _, err := conn.Write(msg); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(conn, got); err != nil || string(got) != string(msg) {
				t.Fatalf("echo %q, %v", got, err)
			}
			if st := e.Stats(); st.Upload == 0 || st.Download == 0 {
				t.Fatalf("no traffic with the node counted: %+v", st)
			}
		})
	}
}
