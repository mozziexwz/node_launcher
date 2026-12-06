package dnsx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDoH is a DoH server answering from fixed records.
type fakeDoH struct {
	srv     *httptest.Server
	a, aaaa []string
	nx      bool
	status  int
	delay   time.Duration
	badID   bool
	hits    atomic.Int32
}

func newFakeDoH(t *testing.T, f *fakeDoH) *fakeDoH {
	t.Helper()
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if f.delay > 0 {
			select {
			case <-time.After(f.delay):
			case <-r.Context().Done():
				return
			}
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		query, _ := io.ReadAll(r.Body)
		reply, err := answer(query, f.a, f.aaaa, f.nx)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.badID {
			reply[0] ^= 0xff
		}
		w.Header().Set("Content-Type", "application/dns-message")
		w.Write(reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDoH) endpoint() Endpoint { return Endpoint{URL: f.srv.URL + "/dns-query"} }

// answer builds a response to query with the given records.
func answer(query []byte, a, aaaa []string, nx bool) ([]byte, error) {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil {
		return nil, err
	}
	q, err := p.Question()
	if err != nil {
		return nil, err
	}
	rh := dnsmessage.Header{ID: h.ID, Response: true, RecursionDesired: true, RecursionAvailable: true}
	if nx {
		rh.RCode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(nil, rh)
	b.StartQuestions()
	b.Question(q)
	b.StartAnswers()
	hdr := dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 60}
	switch q.Type {
	case dnsmessage.TypeA:
		for _, s := range a {
			var r dnsmessage.AResource
			copy(r.A[:], net.ParseIP(s).To4())
			b.AResource(hdr, r)
		}
	case dnsmessage.TypeAAAA:
		for _, s := range aaaa {
			var r dnsmessage.AAAAResource
			copy(r.AAAA[:], net.ParseIP(s).To16())
			b.AAAAResource(hdr, r)
		}
	}
	return b.Finish()
}

// trustAll trusts every test server's certificate.
func trustAll(servers ...*fakeDoH) *tls.Config {
	pool := x509.NewCertPool()
	for _, s := range servers {
		pool.AddCert(s.srv.Certificate())
	}
	return &tls.Config{RootCAs: pool}
}

func TestExchangeFirstTierAnswers(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.10"}})
	c := NewClient([][]Endpoint{{s.endpoint()}}, Options{TLS: trustAll(s)})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	reply, err := c.Exchange(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	ips, _, err := Addresses(reply)
	if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.10" {
		t.Fatalf("got %v %v", ips, err)
	}
}

func TestExchangeNextTierAfterFailure(t *testing.T) {
	bad := newFakeDoH(t, &fakeDoH{status: http.StatusInternalServerError})
	good := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.11"}})
	// A long stagger: the second tier must start because the first failed.
	c := NewClient([][]Endpoint{{bad.endpoint()}, {good.endpoint()}}, Options{TLS: trustAll(bad, good), Stagger: time.Hour})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	start := time.Now()
	if _, err := c.Exchange(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("waited for the stagger instead of moving on after the failure")
	}
}

func TestExchangeNextTierAfterStagger(t *testing.T) {
	slow := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.12"}, delay: 3 * time.Second})
	fast := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.13"}})
	c := NewClient([][]Endpoint{{slow.endpoint()}, {fast.endpoint()}}, Options{TLS: trustAll(slow, fast), Stagger: 50 * time.Millisecond})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	reply, err := c.Exchange(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if ips, _, _ := Addresses(reply); len(ips) != 1 || ips[0].String() != "203.0.113.13" {
		t.Fatalf("got %v, want the second tier's answer", ips)
	}
}

func TestExchangeRejectsWrongID(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.14"}, badID: true})
	c := NewClient([][]Endpoint{{s.endpoint()}}, Options{TLS: trustAll(s)})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	if _, err := c.Exchange(context.Background(), q); err == nil || !strings.Contains(err.Error(), "ID") {
		t.Fatalf("err = %v, want an ID mismatch", err)
	}
}

func TestExchangeAllFail(t *testing.T) {
	a := newFakeDoH(t, &fakeDoH{status: http.StatusBadGateway})
	b := newFakeDoH(t, &fakeDoH{status: http.StatusServiceUnavailable})
	c := NewClient([][]Endpoint{{a.endpoint()}, {b.endpoint()}}, Options{TLS: trustAll(a, b), Stagger: time.Hour})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	_, err := c.Exchange(context.Background(), q)
	if err == nil || !strings.Contains(err.Error(), "502") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v, want both failures named", err)
	}
}

// The certificate is checked against the URL's host while the connection
// goes to the fixed dial address (the AliDNS IPv6 case).
func TestEndpointDialAddrKeepsURLHostForTLS(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{a: []string{"203.0.113.15"}})
	ep := Endpoint{URL: "https://example.com/dns-query", DialAddr: s.srv.Listener.Addr().String()}
	c := NewClient([][]Endpoint{{ep}}, Options{TLS: trustAll(s)})
	q, _ := NewQuery("relay.example", dnsmessage.TypeA)
	if _, err := c.Exchange(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	// Without the dial address the name would not even resolve to the server.
	wrongName := NewClient([][]Endpoint{{{URL: "https://example.invalid/dns-query", DialAddr: s.srv.Listener.Addr().String()}}}, Options{TLS: trustAll(s)})
	if _, err := wrongName.Exchange(context.Background(), q); err == nil {
		t.Fatal("a certificate for example.com was accepted for example.invalid")
	}
}

func TestLookupIPMergesFamiliesAndDropsFakeIPs(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{a: []string{"198.18.0.4", "203.0.113.20"}, aaaa: []string{"2001:db8::20", "fc00::4"}})
	c := NewClient([][]Endpoint{{s.endpoint()}}, Options{TLS: trustAll(s)})
	ips, err := c.LookupIP(context.Background(), "ip", "relay.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 2 || ips[0].String() != "203.0.113.20" || ips[1].String() != "2001:db8::20" {
		t.Fatalf("got %v", ips)
	}
	v6, err := c.LookupIP(context.Background(), "ip6", "relay.example")
	if err != nil || len(v6) != 1 || v6[0].String() != "2001:db8::20" {
		t.Fatalf("ip6: %v %v", v6, err)
	}
}

func TestLookupIPOnlyIPv6Domain(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{aaaa: []string{"2001:db8::30"}})
	c := NewClient([][]Endpoint{{s.endpoint()}}, Options{TLS: trustAll(s)})
	ips, err := c.LookupIP(context.Background(), "ip", "v6.relay.example")
	if err != nil || len(ips) != 1 || ips[0].String() != "2001:db8::30" {
		t.Fatalf("got %v %v", ips, err)
	}
}

func TestLookupIPNotFound(t *testing.T) {
	s := newFakeDoH(t, &fakeDoH{nx: true})
	c := NewClient([][]Endpoint{{s.endpoint()}}, Options{TLS: trustAll(s)})
	_, err := c.LookupIP(context.Background(), "ip", "missing.example")
	var de *net.DNSError
	if !errors.As(err, &de) || !de.IsNotFound {
		t.Fatalf("err = %v, want not found", err)
	}
}

func TestDirectTiersUseCertificateNamesForIPv6(t *testing.T) {
	for _, tier := range DirectTiers() {
		for _, ep := range tier {
			if strings.Contains(ep.URL, "[") {
				t.Errorf("%s: an IPv6 literal URL fails the certificate check; use the name with DialAddr", ep.URL)
			}
			if strings.Contains(ep.URL, "1.12.12.12") || strings.Contains(ep.URL, "120.53.53.53") {
				t.Errorf("%s: DNSPod no longer offers DoH by IP", ep.URL)
			}
		}
	}
}

func TestIsTunnelEndpoint(t *testing.T) {
	if !IsTunnelEndpoint("1.1.1.1", 443) || !IsTunnelEndpoint("8.8.8.8", 443) {
		t.Fatal("tunnel DoH servers not recognised")
	}
	if IsTunnelEndpoint("1.1.1.1", 53) || IsTunnelEndpoint("223.5.5.5", 443) {
		t.Fatal("other endpoints taken for tunnel DoH")
	}
}
