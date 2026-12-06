package dnsx

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeExchanger stands in for a DoH client.
type fakeExchanger struct {
	calls atomic.Int32
	delay time.Duration
	reply func(query []byte) ([]byte, error)
}

func (f *fakeExchanger) Exchange(ctx context.Context, query []byte) ([]byte, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.reply(query)
}

func answering(a ...string) *fakeExchanger {
	return &fakeExchanger{reply: func(q []byte) ([]byte, error) { return answer(q, a, nil, false) }}
}

func failing() *fakeExchanger {
	return &fakeExchanger{reply: func([]byte) ([]byte, error) { return nil, errors.New("connection refused") }}
}

// logSink collects the server's log lines.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) add(s string) { l.mu.Lock(); l.lines = append(l.lines, s); l.mu.Unlock() }
func (l *logSink) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// startServer listens on loopback only, so no firewall prompt appears.
func startServer(t *testing.T, cfg ServerConfig) (*Server, *logSink) {
	t.Helper()
	logs := &logSink{}
	cfg.Listen4 = net.IPv4(127, 0, 0, 1)
	cfg.NoIPv6 = true
	cfg.Log = logs.add
	if cfg.Allowed == nil {
		cfg.Allowed = DomainMatcher([]string{"*.nexon.com", "*.maplestory.com"})
	}
	s, err := ListenServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, logs
}

// fakeUDPDNS is the original DNS server, answering every query with a.
func fakeUDPDNS(t *testing.T, a ...string) (port int, hits *atomic.Int32) {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	hits = &atomic.Int32{}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			hits.Add(1)
			if reply, err := answer(buf[:n], a, nil, false); err == nil {
				c.WriteToUDP(reply, from)
			}
		}
	}()
	return c.LocalAddr().(*net.UDPAddr).Port, hits
}

// ask sends query to the server's IPv4 port and returns the reply.
func ask(t *testing.T, s *Server, query []byte) []byte {
	t.Helper()
	reply, err := askFrom(s, nil, query, 6*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func askFrom(s *Server, local *net.UDPAddr, query []byte, wait time.Duration) ([]byte, error) {
	c, err := net.DialUDP("udp4", local, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(s.port4)})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(wait))
	if _, err := c.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func mustQuery(t *testing.T, host string, typ dnsmessage.Type) []byte {
	t.Helper()
	q, err := NewQuery(host, typ)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func rcodeOf(msg []byte) dnsmessage.RCode { return dnsmessage.RCode(msg[3] & 0x0f) }

func addrsOf(t *testing.T, msg []byte) string {
	t.Helper()
	ips, _, err := Addresses(msg)
	if err != nil {
		t.Fatal(err)
	}
	return joinIPs(ips)
}

func firstTTL(t *testing.T, msg []byte) uint32 {
	t.Helper()
	var p dnsmessage.Parser
	if _, err := p.Start(msg); err != nil {
		t.Fatal(err)
	}
	p.SkipAllQuestions()
	h, err := p.AnswerHeader()
	if err != nil {
		t.Fatal(err)
	}
	return h.TTL
}

func TestServerAnswersFromDirectDoHAndCaches(t *testing.T) {
	direct := answering("203.0.113.10")
	s, logs := startServer(t, ServerConfig{Direct: direct, Tunnel: failing()})
	for i := range 2 {
		q := mustQuery(t, "x-csauth.ngs.nexon.com", dnsmessage.TypeA)
		reply := ask(t, s, q)
		if reply[0] != q[0] || reply[1] != q[1] {
			t.Fatalf("query %d: reply ID %x, want %x", i, reply[:2], q[:2])
		}
		if got := addrsOf(t, reply); got != "203.0.113.10" {
			t.Fatalf("query %d: got %s", i, got)
		}
	}
	if n := direct.calls.Load(); n != 1 {
		t.Fatalf("direct DoH asked %d times, want 1 (the second from the cache)", n)
	}
	if !strings.Contains(logs.text(), "x-csauth.ngs.nexon.com A → 203.0.113.10（直连 DoH）") {
		t.Fatalf("log:\n%s", logs.text())
	}
	if sum := s.Summary(); !strings.Contains(sum, "查询 2 次（缓存 1、合并 0），直连 DoH 1") {
		t.Fatalf("summary %q", sum)
	}
}

func TestServerCacheLowersTTL(t *testing.T) {
	var clock atomic.Int64
	clock.Store(1000)
	s, _ := startServer(t, ServerConfig{
		Direct: answering("203.0.113.10"),
		now:    func() time.Time { return time.Unix(clock.Load(), 0) },
	})
	if ttl := firstTTL(t, ask(t, s, mustQuery(t, "nexon.com", dnsmessage.TypeA))); ttl != 60 {
		t.Fatalf("first TTL %d", ttl)
	}
	clock.Add(20)
	if ttl := firstTTL(t, ask(t, s, mustQuery(t, "nexon.com", dnsmessage.TypeA))); ttl != 40 {
		t.Fatalf("TTL after 20 s in the cache: %d, want 40", ttl)
	}
	clock.Add(45) // past the 60 s TTL
	ask(t, s, mustQuery(t, "nexon.com", dnsmessage.TypeA))
	if st := s.stats.direct.Load(); st != 2 {
		t.Fatalf("direct DoH answered %d times, want a fresh lookup after expiry", st)
	}
}

func TestServerUsesTunnelWhenDirectFails(t *testing.T) {
	direct, tunnel := failing(), answering("203.0.113.20")
	s, logs := startServer(t, ServerConfig{Direct: direct, Tunnel: tunnel})
	if got := addrsOf(t, ask(t, s, mustQuery(t, "maplestory.com", dnsmessage.TypeA))); got != "203.0.113.20" {
		t.Fatalf("got %s", got)
	}
	if !strings.Contains(logs.text(), "（节点隧道 DoH）") {
		t.Fatalf("log:\n%s", logs.text())
	}
}

// A DoH answer with a Fake-IP is not used: the original server is asked,
// and its answer is passed on as it is but not cached.
func TestServerForwardsWhenDoHGivesFakeIP(t *testing.T) {
	port, hits := fakeUDPDNS(t, "192.0.2.53")
	direct := answering("198.18.0.5")
	s, logs := startServer(t, ServerConfig{Direct: direct, forwardPort: port})
	for range 2 {
		if got := addrsOf(t, ask(t, s, mustQuery(t, "nexon.com", dnsmessage.TypeA))); got != "192.0.2.53" {
			t.Fatalf("got %s, want the original server's answer", got)
		}
	}
	if direct.calls.Load() != 2 || hits.Load() != 2 {
		t.Fatalf("DoH %d, original server %d calls; a forwarded answer must not be cached, and DoH that answers is not down",
			direct.calls.Load(), hits.Load())
	}
	if !strings.Contains(logs.text(), "已转发原 DNS 服务器 127.0.0.1 → 192.0.2.53") {
		t.Fatalf("log:\n%s", logs.text())
	}
}

// When DoH cannot be reached at all, later queries go straight to the
// original server for a while.
func TestServerSkipsDoHAfterItFailed(t *testing.T) {
	port, hits := fakeUDPDNS(t, "192.0.2.54")
	direct, tunnel := failing(), failing()
	s, logs := startServer(t, ServerConfig{Direct: direct, Tunnel: tunnel, forwardPort: port})
	for range 2 {
		ask(t, s, mustQuery(t, "nexon.com", dnsmessage.TypeA))
	}
	if direct.calls.Load() != 1 || tunnel.calls.Load() != 1 || hits.Load() != 2 {
		t.Fatalf("direct %d, tunnel %d, original %d", direct.calls.Load(), tunnel.calls.Load(), hits.Load())
	}
	if !strings.Contains(logs.text(), "改为转发原 DNS 服务器") {
		t.Fatalf("log:\n%s", logs.text())
	}
}

func TestServerFailsWithServfail(t *testing.T) {
	// Nothing listens on the forward port; the query's time runs out.
	idle, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	s, logs := startServer(t, ServerConfig{
		Direct:      failing(),
		forwardPort: idle.LocalAddr().(*net.UDPAddr).Port,
		timeout:     1500 * time.Millisecond,
	})
	q := mustQuery(t, "nexon.com", dnsmessage.TypeAAAA)
	reply := ask(t, s, q)
	if rcodeOf(reply) != dnsmessage.RCodeServerFailure || reply[0] != q[0] || reply[1] != q[1] {
		t.Fatalf("reply %x", reply)
	}
	if !strings.Contains(logs.text(), "nexon.com TypeAAAA") || !strings.Contains(logs.text(), "SERVFAIL") {
		t.Fatalf("log:\n%s", logs.text())
	}
}

func TestServerRefusesUnlistedNames(t *testing.T) {
	direct := answering("203.0.113.10")
	s, _ := startServer(t, ServerConfig{Direct: direct})
	reply := ask(t, s, mustQuery(t, "example.com", dnsmessage.TypeA))
	if rcodeOf(reply) != dnsmessage.RCodeRefused || direct.calls.Load() != 0 {
		t.Fatalf("rcode %v, DoH calls %d", rcodeOf(reply), direct.calls.Load())
	}
}

func TestServerJoinsConcurrentQueries(t *testing.T) {
	direct := answering("203.0.113.30")
	direct.delay = 300 * time.Millisecond
	s, _ := startServer(t, ServerConfig{Direct: direct})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q, _ := NewQuery("nexon.com", dnsmessage.TypeA)
			reply, err := askFrom(s, nil, q, 5*time.Second)
			switch {
			case err != nil:
				errs <- err
			case reply[0] != q[0] || reply[1] != q[1]:
				errs <- errors.New("reply carries another query's ID")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := direct.calls.Load(); n != 1 {
		t.Fatalf("DoH asked %d times for 8 identical queries", n)
	}
}

// A query that comes from one of our own forwards is a loop: no reply.
func TestServerDropsItsOwnForward(t *testing.T) {
	s, _ := startServer(t, ServerConfig{Direct: answering("203.0.113.10")})
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	local := probe.LocalAddr().(*net.UDPAddr)
	probe.Close()
	s.mu.Lock()
	s.forwarding[local.Port] = true
	s.mu.Unlock()
	if _, err := askFrom(s, local, mustQuery(t, "nexon.com", dnsmessage.TypeA), 300*time.Millisecond); err == nil {
		t.Fatal("answered a query from its own forward port")
	}
	if s.stats.loops.Load() != 1 {
		t.Fatalf("loops %d", s.stats.loops.Load())
	}
}

func TestParseQueryEDNSSize(t *testing.T) {
	for _, tc := range []struct{ advertised, want int }{{0, 512}, {1232, 1232}, {256, 512}, {4096, 4096}} {
		q, err := parseQuery(queryWithEDNS(t, "Nexon.COM", tc.advertised))
		if err != nil {
			t.Fatal(err)
		}
		if q.maxSize != tc.want || q.name != "nexon.com" || q.qtype != dnsmessage.TypeA {
			t.Errorf("advertised %d: %+v", tc.advertised, q)
		}
	}
	reply, _ := answer(mustQuery(t, "nexon.com", dnsmessage.TypeA), []string{"203.0.113.1"}, nil, false)
	if _, err := parseQuery(reply); err == nil {
		t.Error("a response was taken for a query")
	}
}

func queryWithEDNS(t *testing.T, name string, size int) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x1234, RecursionDesired: true})
	b.StartQuestions()
	b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	if size > 0 {
		b.StartAdditionals()
		var rh dnsmessage.ResourceHeader
		if err := rh.SetEDNS0(size, dnsmessage.RCodeSuccess, false); err != nil {
			t.Fatal(err)
		}
		b.OPTResource(rh, dnsmessage.OPTResource{})
	}
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestFitTruncatesLargeReplies(t *testing.T) {
	q := mustQuery(t, "nexon.com", dnsmessage.TypeA)
	var many []string
	for i := range 40 {
		many = append(many, net.IPv4(203, 0, 113, byte(i+1)).String())
	}
	big, err := answer(q, many, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(big) <= 512 {
		t.Fatalf("test reply only %d bytes", len(big))
	}
	out := fit(big, 512)
	if len(out) > 512 || out[2]&0x02 == 0 || binary.BigEndian.Uint16(out[6:]) != 0 || binary.BigEndian.Uint16(out[4:]) != 1 {
		t.Fatalf("truncated reply %x", out)
	}
	if got := fit(big, 4096); len(got) != len(big) {
		t.Fatal("a reply within the limit was changed")
	}

	// Additional records are dropped first; the answer then fits without TC.
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 1, Response: true})
	b.StartQuestions()
	name := dnsmessage.MustNewName("nexon.com.")
	b.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	b.StartAnswers()
	b.AResource(dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 60}, dnsmessage.AResource{A: [4]byte{203, 0, 113, 1}})
	b.StartAdditionals()
	for i := range 40 {
		b.AResource(dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 60}, dnsmessage.AResource{A: [4]byte{198, 51, 100, byte(i)}})
	}
	withExtra, _ := b.Finish()
	out = fit(withExtra, 512)
	if out[2]&0x02 != 0 || binary.BigEndian.Uint16(out[6:]) != 1 || binary.BigEndian.Uint16(out[10:]) != 0 {
		t.Fatalf("reply %x", out)
	}
	if got := addrsOf(t, out); got != "203.0.113.1" {
		t.Fatalf("answer %s", got)
	}
}

// A cached reply takes the asker's ID, RD bit and the case of its name.
func TestAdaptMatchesTheQuery(t *testing.T) {
	stored, _ := answer(mustQuery(t, "nexon.com", dnsmessage.TypeA), []string{"203.0.113.1"}, nil, false)
	q := queryWithEDNS(t, "NeXoN.com", 0)
	out := adapt(stored, q, 0)
	if out[0] != 0x12 || out[1] != 0x34 {
		t.Fatalf("ID %x", out[:2])
	}
	if !strings.Contains(string(out), "NeXoN") {
		t.Fatal("name case not copied from the query")
	}
	if got := addrsOf(t, out); got != "203.0.113.1" {
		t.Fatalf("answer %s", got)
	}
}

func TestCacheTTL(t *testing.T) {
	q := mustQuery(t, "nexon.com", dnsmessage.TypeA)
	ok, _ := answer(q, []string{"203.0.113.1"}, nil, false) // TTL 60
	nx, _ := answer(q, nil, nil, true)
	empty, _ := answer(q, nil, nil, false)
	for _, tc := range []struct {
		msg  []byte
		want time.Duration
	}{{ok, 60 * time.Second}, {nx, negativeTTL}, {empty, negativeTTL}} {
		if got := cacheTTL(tc.msg); got != tc.want {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
}

func TestDomainMatcher(t *testing.T) {
	match := DomainMatcher([]string{"*.nexon.com", "exact.example", "*", " *.sdo.com "})
	for _, yes := range []string{"nexon.com", "x-csauth.ngs.nexon.com", "NEXON.COM.", "exact.example", "www.sdo.com"} {
		if !match(yes) {
			t.Errorf("%s not matched", yes)
		}
	}
	for _, no := range []string{"evilnexon.com", "nexon.com.evil.org", "sub.exact.example", "example.com", ""} {
		if match(no) {
			t.Errorf("%s matched", no)
		}
	}
}
