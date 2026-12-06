package dnsx

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func ips(s ...string) []net.IP {
	out := make([]net.IP, len(s))
	for i, v := range s {
		out[i] = net.ParseIP(v)
	}
	return out
}

func static(result []net.IP, err error, calls *int) LookupFunc {
	return func(context.Context, string, string) ([]net.IP, error) {
		*calls++
		return result, err
	}
}

func text(list []net.IP) string { return joinIPs(list) }

func TestEntranceKeepsRealSystemAnswer(t *testing.T) {
	var sysCalls, dohCalls int
	r := &EntranceResolver{
		System: static(ips("203.0.113.1"), nil, &sysCalls),
		DoH:    static(ips("203.0.113.2"), nil, &dohCalls),
	}
	got, err := r.LookupIP(context.Background(), "ip", "relay.example")
	if err != nil || text(got) != "203.0.113.1" || dohCalls != 0 {
		t.Fatalf("got %v %v, DoH calls %d", got, err, dohCalls)
	}
}

func TestEntranceReplacesFakeIPAndCaches(t *testing.T) {
	var sysCalls, dohCalls int
	var notes []string
	r := &EntranceResolver{
		System: static(ips("198.18.0.12"), nil, &sysCalls),
		DoH:    static(ips("2001:db8::5", "203.0.113.10"), nil, &dohCalls),
	}
	r.SetNotify(func(s string) { notes = append(notes, s) })
	for range 2 {
		got, err := r.LookupIP(context.Background(), "ip", "relay.example")
		if err != nil || text(got) != "203.0.113.10、2001:db8::5" {
			t.Fatalf("got %v %v", got, err)
		}
	}
	if sysCalls != 1 || dohCalls != 1 {
		t.Fatalf("system %d, DoH %d calls; the second lookup should come from the cache", sysCalls, dohCalls)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "Fake-IP（198.18.0.12）") || !strings.Contains(notes[0], "203.0.113.10") {
		t.Fatalf("notes = %q", notes)
	}
}

func TestEntranceCacheExpires(t *testing.T) {
	var sysCalls, dohCalls int
	now := time.Unix(1000, 0)
	r := &EntranceResolver{
		System: static(ips("198.18.0.12"), nil, &sysCalls),
		DoH:    static(ips("203.0.113.10"), nil, &dohCalls),
		now:    func() time.Time { return now },
	}
	r.LookupIP(context.Background(), "ip", "relay.example")
	now = now.Add(entranceCacheTTL + time.Second)
	r.LookupIP(context.Background(), "ip", "relay.example")
	if dohCalls != 2 {
		t.Fatalf("DoH calls %d, want a fresh lookup after the cache expired", dohCalls)
	}
}

func TestEntranceTreatsCGNATAsFake(t *testing.T) {
	var sysCalls, dohCalls int
	r := &EntranceResolver{
		System: static(ips("100.64.3.4"), nil, &sysCalls),
		DoH:    static(ips("203.0.113.10"), nil, &dohCalls),
	}
	got, _ := r.LookupIP(context.Background(), "ip", "relay.example")
	if text(got) != "203.0.113.10" {
		t.Fatalf("got %v", got)
	}
}

func TestEntranceFallsBackToFakeIPWhenDoHFails(t *testing.T) {
	var sysCalls, dohCalls int
	var notes []string
	r := &EntranceResolver{
		System: static(ips("198.18.0.12"), nil, &sysCalls),
		DoH:    static(nil, errors.New("DoH 全部失败"), &dohCalls),
	}
	r.SetNotify(func(s string) { notes = append(notes, s) })
	got, err := r.LookupIP(context.Background(), "ip", "relay.example")
	if err != nil || text(got) != "198.18.0.12" {
		t.Fatalf("got %v %v, want the system answer", got, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "回退使用系统解析结果") {
		t.Fatalf("notes = %q", notes)
	}
}

func TestEntranceUsesDoHWhenSystemFails(t *testing.T) {
	var sysCalls, dohCalls int
	r := &EntranceResolver{
		System: static(nil, &net.DNSError{Err: "timeout", IsTimeout: true}, &sysCalls),
		DoH:    static(ips("203.0.113.10"), nil, &dohCalls),
	}
	got, err := r.LookupIP(context.Background(), "ip", "relay.example")
	if err != nil || text(got) != "203.0.113.10" {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestEntranceBothFail(t *testing.T) {
	var sysCalls, dohCalls int
	sysErr := &net.DNSError{Err: "no such host", IsNotFound: true}
	r := &EntranceResolver{
		System: static(nil, sysErr, &sysCalls),
		DoH:    static(nil, errors.New("DoH 全部失败"), &dohCalls),
	}
	if _, err := r.LookupIP(context.Background(), "ip", "relay.example"); !errors.Is(err, sysErr) {
		t.Fatalf("err = %v, want the system error", err)
	}
}

func TestEntranceMovesUnreachableIPv6Last(t *testing.T) {
	var sysCalls, dohCalls int
	r := &EntranceResolver{
		System: static(ips("198.18.0.12"), nil, &sysCalls),
		DoH:    static(ips("2001:db8::1", "2001:db8::2", "203.0.113.10"), nil, &dohCalls),
	}
	r.SetIPv6Reachable(func(ip net.IP) bool { return ip.String() == "2001:db8::2" })
	got, _ := r.LookupIP(context.Background(), "ip", "relay.example")
	if text(got) != "203.0.113.10、2001:db8::2、2001:db8::1" {
		t.Fatalf("got %v", got)
	}
}

func TestEntranceLiteral(t *testing.T) {
	var sysCalls, dohCalls int
	r := &EntranceResolver{System: static(nil, nil, &sysCalls), DoH: static(nil, nil, &dohCalls)}
	got, err := r.LookupIP(context.Background(), "ip", "2001:db8::9")
	if err != nil || text(got) != "2001:db8::9" || sysCalls+dohCalls != 0 {
		t.Fatalf("got %v %v", got, err)
	}
}

// The system lookup leaves time for DoH when the caller has a deadline.
func TestSystemBudgetLeavesTimeForDoH(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if b := systemBudget(ctx); b > time.Second+50*time.Millisecond {
		t.Fatalf("budget %v, want about half of 2 s", b)
	}
	if b := systemBudget(context.Background()); b != systemLookupMax {
		t.Fatalf("budget %v without a deadline", b)
	}
}
