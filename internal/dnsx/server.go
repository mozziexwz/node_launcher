package dnsx

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Server is the launcher's local DNS server for the game's domains. While
// accelerating, ProxyBridge (patch P6) sends this computer's DNS queries for
// those domains here and makes the replies come from the DNS server they were
// sent to, so a soft router's Fake-IP never reaches the game. A query is
// answered from, in order:
//
//  1. DoH straight from this computer (DirectTiers), the fast path;
//  2. DoH through the node (TunnelTiers), when that fails;
//  3. the original DNS server, asked again by the launcher itself, when DoH
//     fails: no worse than without the launcher;
//  4. SERVFAIL.
//
// DoH answers are cached; answers from the original server are not.
type Server struct {
	cfg     ServerConfig
	timeout time.Duration
	// forwardPort is the original DNS server's port (53); tests change it.
	forwardPort int
	now         func() time.Time

	conns        []*net.UDPConn
	port4, port6 uint16
	ctx          context.Context
	cancel       context.CancelFunc
	sem          chan struct{}
	wg           sync.WaitGroup
	closeOnce    sync.Once

	mu         sync.Mutex
	cache      map[cacheKey]cacheEntry
	flights    map[cacheKey]*flight
	forwarding map[int]bool // local ports of the forwards in flight
	logged     map[string]bool
	failLogs   int
	dohDown    time.Time // DoH failed entirely; until then go straight to the original server

	stats serverStats
}

// Exchanger sends a DNS query and returns the reply (*Client does).
type Exchanger interface {
	Exchange(ctx context.Context, query []byte) ([]byte, error)
}

// ServerConfig configures ListenServer.
type ServerConfig struct {
	Direct  Exchanger              // DoH from this computer; nil skips it
	Tunnel  Exchanger              // DoH through the node; nil skips it
	Allowed func(name string) bool // names to answer, lower case without the final dot; others are refused
	Log     func(string)
	// Listen4 and Listen6 are the addresses to listen on, default 0.0.0.0
	// and [::]. Redirected queries arrive at this computer's own addresses,
	// so the real server listens on all of them; tests use loopback.
	Listen4, Listen6 net.IP
	// NoIPv6 skips the IPv6 listener.
	NoIPv6 bool

	// For tests: the original server's port (53), the clock and the time
	// one query may take.
	forwardPort int
	now         func() time.Time
	timeout     time.Duration
}

type serverStats struct {
	queries, cacheHits, joined, refused, busy, loops atomic.Int64
	direct, tunnel, forwarded, failed                atomic.Int64
}

type cacheKey struct {
	name  string
	qtype dnsmessage.Type
	class dnsmessage.Class
}

type cacheEntry struct {
	msg     []byte
	stored  time.Time
	expires time.Time
}

type flight struct {
	done chan struct{}
	res  resolution
}

type resolution struct {
	msg []byte
	err error
}

const (
	queryTimeout   = 4 * time.Second
	directBudget   = 2400 * time.Millisecond
	forwardReserve = 1200 * time.Millisecond
	maxInFlight    = 64
	cacheMinTTL    = 30 * time.Second
	cacheMaxTTL    = 300 * time.Second
	negativeTTL    = 15 * time.Second
	maxCacheItems  = 1024
	dohDownFor     = 30 * time.Second
	maxAnswerLogs  = 200
	maxFailLogs    = 20
)

// The sources of an answer, as the log names them.
const (
	viaDirect  = "直连 DoH"
	viaTunnel  = "节点隧道 DoH"
	viaForward = "原 DNS 服务器"
)

// ListenServer starts the server on a free UDP port for IPv4 and, when this
// computer has IPv6, another for IPv6 (port 0 without).
func ListenServer(cfg ServerConfig) (*Server, error) {
	if cfg.Allowed == nil {
		return nil, errors.New("没有设置要接管的域名")
	}
	if cfg.Log == nil {
		cfg.Log = func(string) {}
	}
	ip4, ip6 := cfg.Listen4, cfg.Listen6
	if ip4 == nil {
		ip4 = net.IPv4zero
	}
	if ip6 == nil {
		ip6 = net.IPv6unspecified
	}
	c4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip4})
	if err != nil {
		return nil, fmt.Errorf("本地 DNS 服务无法监听 IPv4：%w", err)
	}
	s := &Server{
		cfg: cfg, timeout: cmp.Or(cfg.timeout, queryTimeout), forwardPort: cmp.Or(cfg.forwardPort, 53), now: cfg.now,
		sem:        make(chan struct{}, maxInFlight),
		cache:      map[cacheKey]cacheEntry{},
		flights:    map[cacheKey]*flight{},
		forwarding: map[int]bool{},
		logged:     map[string]bool{},
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.conns = append(s.conns, c4)
	s.port4 = uint16(c4.LocalAddr().(*net.UDPAddr).Port)
	if !cfg.NoIPv6 {
		if c6, err := net.ListenUDP("udp6", &net.UDPAddr{IP: ip6}); err == nil {
			s.conns = append(s.conns, c6)
			s.port6 = uint16(c6.LocalAddr().(*net.UDPAddr).Port)
		} else {
			cfg.Log(fmt.Sprintf("本地 DNS 服务未监听 IPv6（%v），只接管 IPv4 的 DNS 查询", err))
		}
	}
	for _, c := range s.conns {
		s.wg.Add(1)
		go s.serve(c)
	}
	return s, nil
}

// Ports returns the IPv4 and IPv6 ports; 0 means that family is off.
func (s *Server) Ports() (v4, v6 uint16) { return s.port4, s.port6 }

// Close stops the server and waits for the queries in progress.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		for _, c := range s.conns {
			c.Close()
		}
		s.wg.Wait()
	})
	return nil
}

// Summary is one line for the log when acceleration stops.
func (s *Server) Summary() string {
	st := &s.stats
	if st.queries.Load() == 0 {
		return "游戏域名 DNS 接管：本次没有收到查询"
	}
	line := fmt.Sprintf("游戏域名 DNS 接管汇总：查询 %d 次（缓存 %d、合并 %d），直连 DoH %d，节点隧道 DoH %d，转发原 DNS 服务器 %d，失败 %d",
		st.queries.Load(), st.cacheHits.Load(), st.joined.Load(),
		st.direct.Load(), st.tunnel.Load(), st.forwarded.Load(), st.failed.Load())
	if n := st.refused.Load(); n > 0 {
		line += fmt.Sprintf("，拒绝名单外域名 %d", n)
	}
	if n := st.busy.Load(); n > 0 {
		line += fmt.Sprintf("，繁忙丢弃 %d", n)
	}
	if n := st.loops.Load(); n > 0 {
		line += fmt.Sprintf("，环路丢弃 %d", n)
	}
	return line
}

func (s *Server) serve(conn *net.UDPConn) {
	defer s.wg.Done()
	buf := make([]byte, maxMessage)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Windows reports an earlier reply's ICMP "port unreachable" as
			// a read error on the UDP socket; the socket itself is fine.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		query := append([]byte(nil), buf[:n]...)
		select {
		case s.sem <- struct{}{}:
		default:
			s.stats.busy.Add(1) // the client asks again
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			if reply := s.handle(query, from); reply != nil {
				conn.WriteToUDP(reply, from)
			}
		}()
	}
}

// handle answers one query; nil means no reply.
func (s *Server) handle(query []byte, from *net.UDPAddr) []byte {
	s.stats.queries.Add(1)
	if s.isForward(from.Port) {
		// Our own forward came back: patch P6 should have let it pass.
		s.stats.loops.Add(1)
		return nil
	}
	q, err := parseQuery(query)
	if err != nil {
		if len(query) >= 12 && query[2]&0x80 == 0 {
			return errorReply(query, dnsmessage.RCodeFormatError)
		}
		return nil
	}
	if !s.cfg.Allowed(q.name) {
		s.stats.refused.Add(1)
		return fit(errorReply(query, dnsmessage.RCodeRefused), q.maxSize)
	}
	key := cacheKey{q.name, q.qtype, q.class}
	if msg, age, ok := s.cached(key); ok {
		s.stats.cacheHits.Add(1)
		return fit(adapt(msg, query, age), q.maxSize)
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	res := s.resolve(ctx, key, query, from)
	if res.err != nil {
		s.logFailure(q, res.err)
		return fit(errorReply(query, dnsmessage.RCodeServerFailure), q.maxSize)
	}
	return fit(adapt(res.msg, query, 0), q.maxSize)
}

// resolve asks the upstreams once for every key in flight; the others wait.
func (s *Server) resolve(ctx context.Context, key cacheKey, query []byte, from *net.UDPAddr) resolution {
	s.mu.Lock()
	if f, ok := s.flights[key]; ok {
		s.mu.Unlock()
		s.stats.joined.Add(1)
		select {
		case <-f.done:
			return f.res
		case <-ctx.Done():
			return resolution{err: errors.New("等待同一查询的结果超时")}
		}
	}
	f := &flight{done: make(chan struct{})}
	s.flights[key] = f
	s.mu.Unlock()

	f.res = s.lookup(ctx, key, query, from)
	s.mu.Lock()
	delete(s.flights, key)
	s.mu.Unlock()
	close(f.done)
	return f.res
}

func (s *Server) lookup(ctx context.Context, key cacheKey, query []byte, from *net.UDPAddr) resolution {
	var errs []string
	if !s.dohIsDown() {
		layers := []struct {
			ex    Exchanger
			via   string
			count *atomic.Int64
		}{{s.cfg.Direct, viaDirect, &s.stats.direct}, {s.cfg.Tunnel, viaTunnel, &s.stats.tunnel}}
		tried, reached := false, false
		for i, l := range layers {
			if l.ex == nil {
				continue
			}
			lctx, cancel := s.layerContext(ctx, i == 0)
			if lctx == nil {
				break
			}
			tried = true
			msg, err := l.ex.Exchange(lctx, query)
			cancel()
			if err == nil {
				reached = true // an answer we cannot use still means DoH works
				err = usable(msg)
			}
			if err == nil {
				l.count.Add(1)
				s.store(key, msg)
				s.logAnswer(key, msg, l.via, nil)
				return resolution{msg: msg}
			}
			errs = append(errs, l.via+"："+err.Error())
		}
		if tried && !reached && ctx.Err() == nil {
			s.markDoHDown(errs)
		}
	} else {
		errs = append(errs, "DoH 近期全部失败，已跳过")
	}
	msg, err := s.forward(ctx, query, from)
	if err == nil {
		s.stats.forwarded.Add(1)
		s.logAnswer(key, msg, viaForward, from)
		return resolution{msg: msg}
	}
	s.stats.failed.Add(1)
	errs = append(errs, viaForward+"："+err.Error())
	return resolution{err: errors.New(strings.Join(errs, "；"))}
}

// layerContext bounds a DoH layer so the forward keeps its reserve; nil when
// no time is left.
func (s *Server) layerContext(ctx context.Context, first bool) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(s.timeout)
	}
	deadline = deadline.Add(-forwardReserve)
	if first {
		if d := time.Now().Add(directBudget); d.Before(deadline) {
			deadline = d
		}
	}
	if !time.Now().Before(deadline) {
		return nil, nil
	}
	return context.WithDeadline(ctx, deadline)
}

// usable accepts a DoH reply that answers or says the name does not exist,
// and has no Fake-IP in it.
func usable(msg []byte) error {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return err
	}
	switch h.RCode {
	case dnsmessage.RCodeSuccess:
	case dnsmessage.RCodeNameError:
		return nil
	default:
		return fmt.Errorf("DNS 服务器返回 %s", h.RCode)
	}
	ips, _, err := Addresses(msg)
	if err != nil {
		return err
	}
	if ContainsFakeIP(ips) {
		return fmt.Errorf("返回了 Fake-IP（%s）", joinIPs(ips))
	}
	return nil
}

// forward asks the DNS server the query was meant for, from a socket of its
// own: a reply from the listening port would be taken for one of ours.
func (s *Server) forward(ctx context.Context, query []byte, from *net.UDPAddr) ([]byte, error) {
	network := "udp4"
	if from.IP.To4() == nil {
		network = "udp6"
	}
	conn, err := net.DialUDP(network, nil, &net.UDPAddr{IP: from.IP, Port: s.forwardPort, Zone: from.Zone})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	port := conn.LocalAddr().(*net.UDPAddr).Port
	s.mu.Lock()
	s.forwarding[port] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.forwarding, port)
		s.mu.Unlock()
	}()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, maxMessage)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil, errors.New("没有回应")
			}
			return nil, err
		}
		if checkReply(query, buf[:n]) == nil {
			return append([]byte(nil), buf[:n]...), nil
		}
	}
}

func (s *Server) isForward(port int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forwarding[port]
}

func (s *Server) dohIsDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Before(s.dohDown)
}

func (s *Server) markDoHDown(errs []string) {
	s.mu.Lock()
	first := s.dohDown.IsZero() || !s.now().Before(s.dohDown)
	s.dohDown = s.now().Add(dohDownFor)
	s.mu.Unlock()
	if first {
		s.cfg.Log(fmt.Sprintf("游戏域名 DNS 接管：DoH 全部失败（%s），%d 秒内改为转发原 DNS 服务器", strings.Join(errs, "；"), int(dohDownFor/time.Second)))
	}
}

// ---- cache ----

func (s *Server) cached(key cacheKey) (msg []byte, age time.Duration, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok {
		return nil, 0, false
	}
	now := s.now()
	if !now.Before(e.expires) {
		delete(s.cache, key)
		return nil, 0, false
	}
	return e.msg, now.Sub(e.stored), true
}

func (s *Server) store(key cacheKey, msg []byte) {
	ttl := cacheTTL(msg)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) >= maxCacheItems {
		for k, e := range s.cache {
			if !now.Before(e.expires) {
				delete(s.cache, k)
			}
		}
		for k := range s.cache {
			if len(s.cache) < maxCacheItems {
				break
			}
			delete(s.cache, k)
		}
	}
	s.cache[key] = cacheEntry{msg: msg, stored: now, expires: now.Add(ttl)}
}

// cacheTTL is the lowest answer TTL within [30 s, 5 min]; a name that does
// not exist or has no record of the type is kept 15 s.
func cacheTTL(msg []byte) time.Duration {
	l, err := layoutOf(msg)
	if err != nil || msg[3]&0x0f != 0 {
		return negativeTTL
	}
	lowest := uint32(0)
	found := false
	for _, r := range l.records {
		if r.section != 0 {
			continue
		}
		ttl := binary.BigEndian.Uint32(msg[r.ttlOff:])
		if !found || ttl < lowest {
			lowest, found = ttl, true
		}
	}
	if !found {
		return negativeTTL
	}
	d := time.Duration(lowest) * time.Second
	return min(max(d, cacheMinTTL), cacheMaxTTL)
}

// ---- logging ----

func (s *Server) logAnswer(key cacheKey, msg []byte, via string, server *net.UDPAddr) {
	if key.qtype != dnsmessage.TypeA && key.qtype != dnsmessage.TypeAAAA {
		return
	}
	id := key.name + "|" + key.qtype.String() + "|" + via
	s.mu.Lock()
	if s.logged[id] || len(s.logged) >= maxAnswerLogs {
		s.mu.Unlock()
		return
	}
	s.logged[id] = true
	s.mu.Unlock()

	kind := "A"
	if key.qtype == dnsmessage.TypeAAAA {
		kind = "AAAA"
	}
	ips, notFound, err := Addresses(msg)
	var what string
	switch {
	case err != nil:
		what = err.Error()
	case notFound:
		what = "域名不存在"
	case len(ips) == 0:
		what = "没有 " + kind + " 记录"
	default:
		what = joinIPs(ips)
	}
	if server == nil {
		s.cfg.Log(fmt.Sprintf("游戏域名 DNS 接管：%s %s → %s（%s）", key.name, kind, what, via))
		return
	}
	note := ""
	if ContainsFakeIP(ips) {
		note = "，仍是 Fake-IP，游戏可能被反作弊关闭"
	}
	s.cfg.Log(fmt.Sprintf("游戏域名 DNS 接管：%s %s 的 DoH 解析失败，已转发原 DNS 服务器 %s → %s%s",
		key.name, kind, server.IP, what, note))
}

func (s *Server) logFailure(q dnsQuery, err error) {
	s.mu.Lock()
	s.failLogs++
	n := s.failLogs
	s.mu.Unlock()
	if n <= maxFailLogs {
		s.cfg.Log(fmt.Sprintf("游戏域名 DNS 接管失败：%s %s（%v），已回复 SERVFAIL", q.name, q.qtype, err))
	}
}

// ---- wire format ----

type dnsQuery struct {
	name    string
	qtype   dnsmessage.Type
	class   dnsmessage.Class
	maxSize int // largest UDP reply the client takes (EDNS0), at least 512
}

// parseQuery accepts a standard query with one question.
func parseQuery(msg []byte) (dnsQuery, error) {
	var q dnsQuery
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return q, err
	}
	if h.Response || h.OpCode != 0 || binary.BigEndian.Uint16(msg[4:]) != 1 {
		return q, errors.New("不是标准查询")
	}
	question, err := p.Question()
	if err != nil {
		return q, err
	}
	q.name = strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	q.qtype, q.class = question.Type, question.Class
	q.maxSize = 512
	if p.SkipAllQuestions() == nil && p.SkipAllAnswers() == nil && p.SkipAllAuthorities() == nil {
		for {
			rh, err := p.AdditionalHeader()
			if err != nil {
				break
			}
			if rh.Type == dnsmessage.TypeOPT && int(rh.Class) > q.maxSize {
				q.maxSize = int(rh.Class)
			}
			if p.SkipAdditional() != nil {
				break
			}
		}
	}
	return q, nil
}

// errorReply answers query with rcode and its question, if it has one.
func errorReply(query []byte, rcode dnsmessage.RCode) []byte {
	end := 12
	qd := uint16(0)
	if binary.BigEndian.Uint16(query[4:]) == 1 {
		if e, err := skipName(query, 12); err == nil && e+4 <= len(query) {
			end, qd = e+4, 1
		}
	}
	out := append([]byte(nil), query[:end]...)
	out[2] = 0x80 | query[2]&0x79 // QR, the opcode and RD
	out[3] = 0x80 | byte(rcode)   // RA
	binary.BigEndian.PutUint16(out[4:], qd)
	clear(out[6:12])
	return out
}

// adapt turns a stored reply into the reply to query: its ID and the case of
// its name, and TTLs lowered by the time the reply has been kept.
func adapt(msg, query []byte, age time.Duration) []byte {
	out := append([]byte(nil), msg...)
	copy(out[:2], query[:2])
	out[2] = out[2]&^0x01 | query[2]&0x01 // RD as asked
	if qe, err := skipName(query, 12); err == nil {
		if me, err := skipName(out, 12); err == nil && me == qe && strings.EqualFold(string(out[12:me]), string(query[12:qe])) {
			copy(out[12:me], query[12:qe])
		}
	}
	if secs := uint32(age / time.Second); secs > 0 {
		if l, err := layoutOf(out); err == nil {
			for _, r := range l.records {
				if r.typ == uint16(dnsmessage.TypeOPT) {
					continue
				}
				ttl := binary.BigEndian.Uint32(out[r.ttlOff:])
				if ttl == 0 {
					continue
				}
				ttl = max(ttl-min(ttl, secs), 1)
				binary.BigEndian.PutUint32(out[r.ttlOff:], ttl)
			}
		}
	}
	return out
}

// fit keeps a reply within the client's limit: first without the authority
// and additional sections, else only the question with TC set (RFC 1035), so
// the client asks again over TCP.
func fit(msg []byte, maxSize int) []byte {
	if len(msg) <= maxSize {
		return msg
	}
	l, err := layoutOf(msg)
	if err == nil && l.ends[0] <= maxSize {
		out := append([]byte(nil), msg[:l.ends[0]]...)
		clear(out[8:12])
		return out
	}
	end := 12 // a question fits in any limit (at least 512 bytes)
	if err == nil {
		end = l.questionEnd
	}
	out := append([]byte(nil), msg[:end]...)
	out[2] |= 0x02 // TC
	clear(out[6:12])
	return out
}

type record struct {
	section int // 0 answer, 1 authority, 2 additional
	typ     uint16
	ttlOff  int
}

type msgLayout struct {
	questionEnd int
	ends        [3]int // where each section ends
	records     []record
}

// layoutOf finds the sections and records of a message.
func layoutOf(msg []byte) (msgLayout, error) {
	var l msgLayout
	if len(msg) < 12 {
		return l, errors.New("报文过短")
	}
	off := 12
	for range binary.BigEndian.Uint16(msg[4:]) {
		e, err := skipName(msg, off)
		if err != nil {
			return l, err
		}
		off = e + 4
		if off > len(msg) {
			return l, errors.New("问题段不完整")
		}
	}
	l.questionEnd = off
	for section := range 3 {
		count := binary.BigEndian.Uint16(msg[6+2*section:])
		for range count {
			e, err := skipName(msg, off)
			if err != nil {
				return l, err
			}
			if e+10 > len(msg) {
				return l, errors.New("记录不完整")
			}
			rdlen := int(binary.BigEndian.Uint16(msg[e+8:]))
			l.records = append(l.records, record{section: section, typ: binary.BigEndian.Uint16(msg[e:]), ttlOff: e + 4})
			off = e + 10 + rdlen
			if off > len(msg) {
				return l, errors.New("记录不完整")
			}
		}
		l.ends[section] = off
	}
	return l, nil
}

// skipName returns the offset just past the name at off.
func skipName(msg []byte, off int) (int, error) {
	for {
		if off >= len(msg) {
			return 0, errors.New("名字不完整")
		}
		b := msg[off]
		switch {
		case b == 0:
			return off + 1, nil
		case b&0xc0 == 0xc0:
			if off+1 >= len(msg) {
				return 0, errors.New("名字不完整")
			}
			return off + 2, nil
		case b&0xc0 != 0:
			return 0, errors.New("名字格式错误")
		default:
			off += 1 + int(b)
		}
	}
}

// DomainMatcher reports whether a name matches one of patterns the way
// ProxyBridge matches them: "*.x" matches x and every name under it, any
// other "*" stands for any run of characters, and case does not matter.
func DomainMatcher(patterns []string) func(name string) bool {
	var list []string
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(p), "."))
		if strings.Trim(p, "*.") != "" {
			list = append(list, p)
		}
	}
	return func(name string) bool {
		name = strings.ToLower(strings.TrimSuffix(name, "."))
		if name == "" {
			return false
		}
		for _, p := range list {
			if strings.HasPrefix(p, "*.") && name == p[2:] || wildcard(p, name) {
				return true
			}
		}
		return false
	}
}

// wildcard matches pattern against s, "*" standing for any run of characters.
func wildcard(pattern, s string) bool {
	star, mark := -1, 0
	i, j := 0, 0
	for j < len(s) {
		switch {
		case i < len(pattern) && pattern[i] == '*':
			star, mark = i, j
			i++
		case i < len(pattern) && pattern[i] == s[j]:
			i++
			j++
		case star >= 0:
			mark++
			i, j = star+1, mark
		default:
			return false
		}
	}
	for i < len(pattern) && pattern[i] == '*' {
		i++
	}
	return i == len(pattern)
}
