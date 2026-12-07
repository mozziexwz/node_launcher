package dnsx

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Endpoint is one DNS-over-HTTPS server (RFC 8484).
type Endpoint struct {
	// URL is the query URL; its host is also the name the TLS certificate
	// is checked against.
	URL string
	// DialAddr, when set, is the host:port dialed instead of resolving the
	// URL's host. AliDNS's certificate names 223.5.5.5 but not 2400:3200::1,
	// so its IPv6 server is reached as dns.alidns.com dialed at
	// [2400:3200::1]:443; Cloudflare's IPv6 server likewise.
	DialAddr string
}

func (e Endpoint) String() string {
	if e.DialAddr != "" {
		return e.URL + "@" + e.DialAddr
	}
	return e.URL
}

// DirectTiers are the DoH servers the launcher reaches directly, in tiers:
// a tier starts when every server before it has failed, or DefaultStagger
// after the previous tier started. IP literals and fixed dial addresses do
// not depend on this computer's DNS. doh.pub needs its own name resolved,
// but a Fake-IP for it still works: the router connects it, and TLS checks
// the certificate against doh.pub.
func DirectTiers() [][]Endpoint {
	return [][]Endpoint{
		{
			{URL: "https://223.5.5.5/dns-query"},
			{URL: "https://dns.alidns.com/dns-query", DialAddr: "[2400:3200::1]:443"},
		},
		{
			{URL: "https://doh.pub/dns-query"},
		},
		{
			{URL: "https://1.1.1.1/dns-query"},
			{URL: "https://cloudflare-dns.com/dns-query", DialAddr: "[2606:4700:4700::1111]:443"},
		},
	}
}

// TunnelTiers are the DoH servers reached through the node, for when every
// direct one fails.
func TunnelTiers() [][]Endpoint {
	return [][]Endpoint{
		{{URL: "https://1.1.1.1/dns-query"}},
		{{URL: "https://8.8.8.8/dns-query"}},
	}
}

// IsTunnelEndpoint reports whether host:port is one of TunnelTiers' servers,
// so the diagnostic log can tell the launcher's own DoH requests through the
// node from the game's connections.
func IsTunnelEndpoint(host string, port int) bool {
	if port != 443 {
		return false
	}
	for _, tier := range TunnelTiers() {
		for _, ep := range tier {
			if u, err := url.Parse(ep.URL); err == nil && u.Hostname() == host {
				return true
			}
		}
	}
	return false
}

// DialFunc opens a TCP connection, like net.Dialer.DialContext.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Options adjust a Client; the zero value dials directly.
type Options struct {
	Dial    DialFunc      // nil dials directly
	Stagger time.Duration // 0 means DefaultStagger
	TLS     *tls.Config   // nil uses the system roots; tests set their own
}

// DefaultStagger is how long a tier gets before the next one joins.
const DefaultStagger = 800 * time.Millisecond

// maxMessage bounds a DoH response body.
const maxMessage = 64 << 10

// requestTimeout bounds one DoH request when the caller set no deadline.
const requestTimeout = 5 * time.Second

// Client sends DNS queries to DoH servers, racing them in tiers.
type Client struct {
	tiers   [][]*server
	stagger time.Duration
}

type server struct {
	ep Endpoint
	hc *http.Client
}

// NewClient builds a client for tiers. Each server keeps its own pooled
// connections, so a fixed dial address never leaks to another server.
func NewClient(tiers [][]Endpoint, opts Options) *Client {
	dial := opts.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}
		dial = d.DialContext
	}
	c := &Client{stagger: opts.Stagger}
	if c.stagger <= 0 {
		c.stagger = DefaultStagger
	}
	for _, tier := range tiers {
		var servers []*server
		for _, ep := range tier {
			tr := &http.Transport{
				Proxy: nil, // never the system proxy or HTTP_PROXY
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if ep.DialAddr != "" {
						addr = ep.DialAddr
					}
					return dial(ctx, network, addr)
				},
				TLSClientConfig:       opts.TLS.Clone(), // net/http edits it; one per transport
				ForceAttemptHTTP2:     true,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       60 * time.Second,
				TLSHandshakeTimeout:   requestTimeout,
				ResponseHeaderTimeout: requestTimeout,
			}
			servers = append(servers, &server{ep: ep, hc: &http.Client{Transport: tr}})
		}
		if len(servers) > 0 {
			c.tiers = append(c.tiers, servers)
		}
	}
	return c
}

var (
	directOnce   sync.Once
	directClient *Client
)

// Direct is the shared client for DirectTiers.
func Direct() *Client {
	directOnce.Do(func() { directClient = NewClient(DirectTiers(), Options{}) })
	return directClient
}

// Exchange sends a DNS query in wire format and returns the first valid
// response, which answers the same question with the same ID.
func (c *Client) Exchange(ctx context.Context, query []byte) ([]byte, error) {
	if len(c.tiers) == 0 {
		return nil, errors.New("没有可用的 DoH 服务器")
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestTimeout+time.Duration(len(c.tiers))*c.stagger)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the requests still running

	type answer struct {
		msg []byte
		err error
		ep  Endpoint
	}
	answers := make(chan answer, c.count())
	launched, failed, next := 0, 0, 0
	launch := func() {
		for _, s := range c.tiers[next] {
			go func() {
				msg, err := s.exchange(ctx, query)
				answers <- answer{msg, err, s.ep}
			}()
			launched++
		}
		next++
	}
	launch()
	timer := time.NewTimer(c.stagger)
	defer timer.Stop()
	var errs []string
	for {
		select {
		case a := <-answers:
			if a.err == nil {
				return a.msg, nil
			}
			failed++
			errs = append(errs, a.ep.URL+"："+a.err.Error())
			if failed < launched {
				continue
			}
			if next == len(c.tiers) {
				return nil, fmt.Errorf("DoH 全部失败（%s）", strings.Join(errs, "；"))
			}
			launch()
			timer.Reset(c.stagger)
		case <-timer.C:
			if next < len(c.tiers) {
				launch()
				timer.Reset(c.stagger)
			}
		case <-ctx.Done():
			if len(errs) > 0 {
				return nil, fmt.Errorf("DoH 超时（%s）", strings.Join(errs, "；"))
			}
			return nil, errors.New("DoH 超时")
		}
	}
}

// CloseIdleConnections closes the pooled connections, as when the node they
// went through is gone.
func (c *Client) CloseIdleConnections() {
	for _, tier := range c.tiers {
		for _, s := range tier {
			s.hc.CloseIdleConnections()
		}
	}
}

func (c *Client) count() int {
	n := 0
	for _, t := range c.tiers {
		n += len(t)
	}
	return n
}

func (s *server) exchange(ctx context.Context, query []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.ep.URL, bytes.NewReader(query))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMessage+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxMessage {
		return nil, errors.New("响应过大")
	}
	if err := checkReply(query, body); err != nil {
		return nil, err
	}
	return body, nil
}

// checkReply accepts reply only as the response to query: same ID, QR set,
// and the same first question.
func checkReply(query, reply []byte) error {
	if len(reply) < 12 || len(query) < 12 {
		return errors.New("响应过短")
	}
	if !bytes.Equal(query[:2], reply[:2]) {
		return errors.New("响应 ID 不符")
	}
	if reply[2]&0x80 == 0 {
		return errors.New("不是 DNS 响应")
	}
	qq, err := firstQuestion(query)
	if err != nil {
		return err
	}
	rq, err := firstQuestion(reply)
	if err != nil {
		return errors.New("响应缺少问题段")
	}
	if !strings.EqualFold(qq.Name.String(), rq.Name.String()) || qq.Type != rq.Type || qq.Class != rq.Class {
		return errors.New("响应的问题与查询不符")
	}
	return nil
}

func firstQuestion(msg []byte) (dnsmessage.Question, error) {
	var p dnsmessage.Parser
	if _, err := p.Start(msg); err != nil {
		return dnsmessage.Question{}, err
	}
	return p.Question()
}

// LookupIP resolves host to addresses: "ip4" asks for A, "ip6" for AAAA,
// "" or "ip" for both at once, IPv4 first. Fake-IPs and unspecified
// addresses are dropped. It satisfies mieru's DNSResolver.
func (c *Client) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	var types []dnsmessage.Type
	switch network {
	case "ip4":
		types = []dnsmessage.Type{dnsmessage.TypeA}
	case "ip6":
		types = []dnsmessage.Type{dnsmessage.TypeAAAA}
	case "", "ip":
		types = []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA}
	default:
		return nil, net.UnknownNetworkError(network)
	}
	type result struct {
		ips      []net.IP
		notFound bool
		err      error
	}
	results := make([]result, len(types))
	var wg sync.WaitGroup
	for i, t := range types {
		wg.Add(1)
		go func() {
			defer wg.Done()
			query, err := NewQuery(host, t)
			if err != nil {
				results[i].err = err
				return
			}
			reply, err := c.Exchange(ctx, query)
			if err != nil {
				results[i].err = err
				return
			}
			results[i].ips, results[i].notFound, results[i].err = Addresses(reply)
		}()
	}
	wg.Wait()
	var ips []net.IP
	var firstErr error
	notFound := false
	for _, r := range results {
		ips = append(ips, r.ips...)
		notFound = notFound || r.notFound
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
	}
	ips = FilterFakeIP(ips)
	if len(ips) > 0 {
		return dedupe(ips), nil
	}
	if notFound || firstErr == nil {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return nil, &net.DNSError{Err: firstErr.Error(), Name: host}
}

// NewQuery builds a recursive query for host with a random ID.
func NewQuery(host string, t dnsmessage.Type) ([]byte, error) {
	if !strings.HasSuffix(host, ".") {
		host += "."
	}
	name, err := dnsmessage.NewName(host)
	if err != nil {
		return nil, fmt.Errorf("域名无效：%w", err)
	}
	var id [2]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: name, Type: t, Class: dnsmessage.ClassINET}); err != nil {
		return nil, err
	}
	return b.Finish()
}

// Addresses returns the A and AAAA records in a response's answer section,
// and whether it says the name does not exist.
func Addresses(msg []byte) (ips []net.IP, notFound bool, err error) {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return nil, false, err
	}
	switch h.RCode {
	case dnsmessage.RCodeSuccess:
	case dnsmessage.RCodeNameError:
		return nil, true, nil
	default:
		return nil, false, fmt.Errorf("DNS 服务器返回 %s", h.RCode)
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, false, err
	}
	for {
		rh, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		switch rh.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return nil, false, err
			}
			ips = append(ips, net.IP(r.A[:]).To4())
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return nil, false, err
			}
			ips = append(ips, net.IP(r.AAAA[:]))
		default:
			if err := p.SkipAnswer(); err != nil {
				return nil, false, err
			}
		}
	}
	return ips, false, nil
}

func dedupe(ips []net.IP) []net.IP {
	seen := make(map[string]bool, len(ips))
	out := ips[:0]
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if seen[ip.String()] {
			continue
		}
		seen[ip.String()] = true
		out = append(out, ip)
	}
	return out
}
