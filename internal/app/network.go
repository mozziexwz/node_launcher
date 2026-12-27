package app

import (
	"context"
	"time"

	"github.com/mozziexwz/node_launcher/internal/logx"
	"github.com/mozziexwz/node_launcher/internal/probe"
)

const networkDebounce = 1500 * time.Millisecond

func (c *Controller) startNetworkWatch(s *session) error {
	changes := make(chan struct{}, 1)
	stop, err := c.deps.watchNetwork(changes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stopNetwork = func() {
		cancel()
		if err := stop(); err != nil {
			c.log.Printf(logx.App, "取消网络监听失败：%v", err)
		}
	}
	user, password := s.eng.Credential()
	p := probe.Proxy{Addr: s.eng.Addr().String(), User: user, Password: password}
	go debounceNetwork(ctx, changes, networkDebounce, func() { c.recheckNetwork(ctx, s, p) })
	return nil
}

func debounceNetwork(ctx context.Context, changes <-chan struct{}, delay time.Duration, check func()) {
	var timer *time.Timer
	var tick <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			tick = timer.C
		case <-tick:
			tick = nil
			if ctx.Err() == nil {
				check()
			}
		}
	}
}

// Only probe the node. DNS interception is domain-specific and independent
// of the Windows adapter's DNS server list. Never restart an active game.
func (c *Controller) recheckNetwork(ctx context.Context, s *session, p probe.Proxy) {
	err := c.deps.Checks.Hello(p, udpCheckTimeout)
	c.mu.Lock()
	if ctx.Err() != nil || c.state != StateRunning || c.session != s || c.quitting {
		c.mu.Unlock()
		return
	}
	var message string
	if err != nil {
		message = "切换网络或唤醒后节点未响应，请检查网络并重新加速。"
	}
	changed := message != s.networkWarning
	s.networkWarning = message
	c.mu.Unlock()
	if err != nil {
		c.log.Printf(logx.App, "网络变化后节点隧道复核失败：%v", err)
	} else {
		c.log.Printf(logx.App, "网络变化后节点隧道复核通过")
	}
	if changed {
		c.emit()
	}
}
