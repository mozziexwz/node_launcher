package dnsx

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// LookupFunc resolves host like net.Resolver.LookupIP.
type LookupFunc func(ctx context.Context, network, host string) ([]net.IP, error)

// EntranceResolver resolves the core's entrance domain. It keeps the system
// answer on an ordinary network (hosts file, ISP DNS) and asks DoH only when
// that answer is a Fake-IP or the lookup fails. When DoH fails too, a fake
// answer is still returned: through the router it reaches the entrance, as
// it did before this resolver existed. It satisfies mieru's DNSResolver.
type EntranceResolver struct {
	System LookupFunc // nil: net.DefaultResolver.LookupIP
	DoH    LookupFunc // nil: Direct().LookupIP

	ipv6Reachable atomic.Pointer[func(net.IP) bool]
	notify        atomic.Pointer[func(string)]

	mu    sync.Mutex
	cache map[string]cached
	said  map[string]bool
	now   func() time.Time // tests
}

type cached struct {
	ips     []net.IP
	expires time.Time
}

// Entrance is the resolver shared by the core and the network check, so
// both connect to the same address.
var Entrance = &EntranceResolver{}

// entranceCacheTTL keeps an answer that needed DoH, so the core's reconnects
// do not query again.
const entranceCacheTTL = time.Minute

// systemLookupMax bounds the system lookup when the system answer is not
// usable: Windows keeps a failing lookup going for about 10 s.
const systemLookupMax = 3 * time.Second

// SetIPv6Reachable sets how an IPv6 address is judged reachable from this
// computer; unreachable ones are moved behind the others.
func (r *EntranceResolver) SetIPv6Reachable(fn func(net.IP) bool) {
	if fn == nil {
		r.ipv6Reachable.Store(nil)
		return
	}
	r.ipv6Reachable.Store(&fn)
}

// SetNotify sets where the resolver reports that it bypassed a Fake-IP or
// fell back to one; each message is reported once.
func (r *EntranceResolver) SetNotify(fn func(string)) {
	if fn == nil {
		r.notify.Store(nil)
		return
	}
	r.notify.Store(&fn)
}

// LookupIP resolves host. An IP literal is returned as is.
func (r *EntranceResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	if network == "" {
		network = "ip"
	}
	key := network + "|" + strings.ToLower(host)
	if ips, ok := r.lookupCache(key); ok {
		return ips, nil
	}

	sysCtx, cancel := context.WithTimeout(ctx, systemBudget(ctx))
	sys, sysErr := r.system()(sysCtx, network, host)
	cancel()
	if sysErr == nil && len(sys) == 0 {
		sysErr = &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	fake := sysErr == nil && anyNonPublic(sys)
	if sysErr == nil && !fake {
		return sys, nil
	}

	ips, dohErr := r.doh()(ctx, network, host)
	if dohErr == nil && len(ips) > 0 {
		ips = r.order(ips)
		if fake {
			r.say(host+"|fake", fmt.Sprintf("入口域名 %s 被本机 DNS 解析为 Fake-IP（%s），已改用 DoH 解析为 %s", host, joinIPs(sys), joinIPs(ips)))
		} else {
			r.say(host+"|failed", fmt.Sprintf("入口域名 %s 本机 DNS 解析失败（%v），已改用 DoH 解析为 %s", host, sysErr, joinIPs(ips)))
		}
		r.store(key, ips)
		return ips, nil
	}
	if fake {
		r.say(host+"|fallback", fmt.Sprintf("入口域名 %s 被本机 DNS 解析为 Fake-IP（%s），且通过 DoH 获取真实地址失败（%v），已回退使用系统解析结果", host, joinIPs(sys), dohErr))
		r.store(key, sys)
		return sys, nil
	}
	return nil, sysErr
}

// systemBudget leaves at least half of the caller's time for DoH.
func systemBudget(ctx context.Context) time.Duration {
	budget := systemLookupMax
	if deadline, ok := ctx.Deadline(); ok {
		if half := time.Until(deadline) / 2; half < budget {
			budget = half
		}
	}
	return budget
}

func (r *EntranceResolver) system() LookupFunc {
	if r.System != nil {
		return r.System
	}
	return net.DefaultResolver.LookupIP
}

func (r *EntranceResolver) doh() LookupFunc {
	if r.DoH != nil {
		return r.DoH
	}
	return Direct().LookupIP
}

func (r *EntranceResolver) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *EntranceResolver) lookupCache(key string) ([]net.IP, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.cache[key]
	if !ok || !r.clock().Before(c.expires) {
		return nil, false
	}
	return append([]net.IP(nil), c.ips...), true
}

func (r *EntranceResolver) store(key string, ips []net.IP) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cache == nil {
		r.cache = make(map[string]cached)
	}
	r.cache[key] = cached{ips: append([]net.IP(nil), ips...), expires: r.clock().Add(entranceCacheTTL)}
}

func (r *EntranceResolver) say(key, msg string) {
	r.mu.Lock()
	if r.said == nil {
		r.said = make(map[string]bool)
	}
	if r.said[key] {
		r.mu.Unlock()
		return
	}
	r.said[key] = true
	r.mu.Unlock()
	if fn := r.notify.Load(); fn != nil {
		(*fn)(msg)
	}
}

// order puts IPv4 first, then the IPv6 addresses this computer can reach,
// then the rest: mieru dials only the first address.
func (r *EntranceResolver) order(ips []net.IP) []net.IP {
	reachable := func(net.IP) bool { return true }
	if fn := r.ipv6Reachable.Load(); fn != nil {
		reachable = *fn
	}
	var v4, v6, unreachable []net.IP
	for _, ip := range ips {
		switch {
		case ip.To4() != nil:
			v4 = append(v4, ip.To4())
		case reachable(ip):
			v6 = append(v6, ip)
		default:
			unreachable = append(unreachable, ip)
		}
	}
	return append(append(v4, v6...), unreachable...)
}

func anyNonPublic(ips []net.IP) bool {
	for _, ip := range ips {
		if IsNonPublicEntrance(ip) {
			return true
		}
	}
	return false
}

func joinIPs(ips []net.IP) string {
	parts := make([]string, len(ips))
	for i, ip := range ips {
		parts[i] = ip.String()
	}
	return strings.Join(parts, "、")
}
