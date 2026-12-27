// Package app is the launcher's orchestration layer: it owns the start/stop
// state machine (with rollback), live addon switching, the network check and
// cleanup. The UI and the developer CLI both drive acceleration through it.
//
// The embedded core, the redirector DLL and the operating system are reached
// through small interfaces so every step and every failure can be tested.
package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	mlog "github.com/enfein/mieru/v3/pkg/log"

	"github.com/mozziexwz/node_launcher/internal/dnsx"
	"github.com/mozziexwz/node_launcher/internal/engine"
	"github.com/mozziexwz/node_launcher/internal/logx"
	"github.com/mozziexwz/node_launcher/internal/netenv"
	"github.com/mozziexwz/node_launcher/internal/probe"
	"github.com/mozziexwz/node_launcher/internal/profiles"
	"github.com/mozziexwz/node_launcher/internal/store"
	"github.com/mozziexwz/node_launcher/internal/sysproxy"
)

// CoreEngine is a running embedded core (internal/engine.Engine).
type CoreEngine interface {
	Addr() *net.TCPAddr
	Credential() (user, password string)
	Stats() engine.Stats
	Close() error
}

// Redirector is the process redirector (ProxyBridgeCore.dll).
type Redirector interface {
	// Prepare turns on log delivery, turns off per-connection traffic logging
	// and keeps localhost traffic direct.
	Prepare()
	AddSOCKS5(host string, port uint16, user, password string, sendDomain bool) (uint32, error)
	DeleteProxy(id uint32) bool
	// AddProxyRule proxies TCP and UDP of the listed processes to proxyID.
	AddProxyRule(processes string, proxyID uint32) (uint32, error)
	// AddTCPRule proxies the processes' TCP connections to the listed hosts
	// and ports (";"-separated) to proxyID; EditTCPRule changes such a rule
	// in place, keeping its position in the evaluation order.
	AddTCPRule(processes, hosts, ports string, proxyID uint32) (uint32, error)
	EditTCPRule(id uint32, processes, hosts, ports string, proxyID uint32) error
	EnableRule(id uint32) bool
	DisableRule(id uint32) bool
	DeleteRule(id uint32) bool
	// SetLocalhostProxyPorts lists loopback TCP ports that rules may proxy
	// while other localhost traffic stays direct (patch P4).
	SetLocalhostProxyPorts(ports []uint16) error
	// SetDNSIntercept sends this computer's DNS queries for the listed
	// domains to the local DNS server on port4/port6 (patch P6); (0, 0, "")
	// turns it off. Set it before Start.
	SetDNSIntercept(port4, port6 uint16, domains string) error
	// TraceConnections passes the redirector's connection decisions to fn
	// until stop is called. Call it before Start and call stop only after
	// Stop: the redirector reads the callback without a lock.
	TraceConnections(fn func(ConnEvent)) (stop func())
	Start() bool
	RelayStartError() error
	IPv6RelayWarning() string
	Stop() bool
}

// Conflict is something that would interfere with acceleration. Fix, when
// set, names a fix FixConflict can apply.
type Conflict struct {
	Message  string
	Blocking bool
	Fix      string
}

// System is the operating system as seen by the controller.
type System interface {
	Elevated() bool
	// FlushDNSCache empties the Windows DNS client cache.
	FlushDNSCache() error
	Conflicts() []Conflict
	// PrepareFirewallRule verifies the inbound allow, or reports that MpsSvc is inactive.
	PrepareFirewallRule() (bool, func() error, error)
	RunningProcesses(names []string) []string
	// StopDriver stops the packet driver service and reports its state.
	StopDriver() (string, error)
	// DriverUnloading reports whether the packet driver is still being
	// removed (for example while another WinDivert program let go of it);
	// it cannot be started again until that finishes.
	DriverUnloading() bool
	// Cleanup removes everything the launcher may leave on the system and
	// reports what it did.
	Cleanup(exePath string) []string
	// FixConflict applies a conflict's fix and reports what it did.
	FixConflict(fix string) ([]string, error)
}

// CheckFuncs are the network checks; nil fields use the probe package.
type CheckFuncs struct {
	ExitIP          func(ctx context.Context, p probe.Proxy) (string, error)
	ResolveEntrance func(address string, timeout time.Duration) (ips []net.IP, reason string)
	// Entrance measures the first candidate that connects and returns it.
	Entrance func(ips []net.IP, port, count int, timeout time.Duration) (probe.Result, net.IP)
	FullPath func(p probe.Proxy, addr string, port int, opts probe.FullPathOptions) probe.Result
	GameDNS  func(ctx context.Context) probe.DNSResult
	// Hello is the UDP start's check that the tunnel reaches the node.
	Hello func(p probe.Proxy, timeout time.Duration) error
	// IPv6Route reports probe.ErrNoIPv6 when this computer cannot reach an
	// IPv6 entrance; IPv4 always passes.
	IPv6Route func(ip net.IP) error
}

func (c *CheckFuncs) fillDefaults() {
	if c.ExitIP == nil {
		c.ExitIP = probe.ExitIPv4
	}
	if c.ResolveEntrance == nil {
		c.ResolveEntrance = probe.ResolveRelay
	}
	if c.Entrance == nil {
		c.Entrance = probe.EntranceLatency
	}
	if c.FullPath == nil {
		c.FullPath = probe.FullPathLatency
	}
	if c.GameDNS == nil {
		c.GameDNS = gameDNS
	}
	if c.Hello == nil {
		c.Hello = probe.Hello
	}
	if c.IPv6Route == nil {
		c.IPv6Route = probe.IPv6Route
	}
}

// missingIPv6 returns probe.ErrNoIPv6 when every entrance of the profile is
// an IPv6 address this computer cannot reach, so the core could never
// connect. Entrances given by domain name are resolved by the core and not
// judged here.
func (c *CheckFuncs) missingIPv6(p *appctlpb.ClientProfile) error {
	var v6 []net.IP
	for _, s := range p.GetServers() {
		if s.GetDomainName() != "" {
			return nil
		}
		ip := net.ParseIP(s.GetIpAddress())
		if ip == nil || ip.To4() != nil {
			return nil
		}
		v6 = append(v6, ip)
	}
	if len(v6) == 0 {
		return nil
	}
	for _, ip := range v6 {
		if c.IPv6Route(ip) == nil {
			return nil
		}
	}
	return probe.ErrNoIPv6
}

// gameDNS resolves the game's host names through this computer's DNS, and
// through public resolvers for comparison.
func gameDNS(ctx context.Context) probe.DNSResult {
	domains := profiles.GameDomains()
	queries := make([]probe.DNSQuery, len(domains))
	for i, d := range domains {
		queries[i] = probe.DNSQuery{Host: d.Host, Purpose: d.Purpose}
	}
	r := probe.CheckDNS(ctx, queries, probe.SystemLookup, probe.PublicLookup)
	snap, _ := netenv.Collect()
	r.Servers = snap.DNSServers()
	return r
}

// Deps wires the controller to real or fake implementations.
type Deps struct {
	Layout         store.Layout
	Log            *logx.Logger
	StartEngine    func(*engine.Config) (CoreEngine, error)
	LoadRedirector func() (Redirector, error) // called once, on first start
	// PrepareRuntime, when set, checks the redirector's files before every
	// start and keeps them locked until release is called after the start.
	PrepareRuntime func() (release func(), err error)
	watchNetwork   func(chan<- struct{}) (func() error, error)
	// SystemProxies, when set, returns the Windows system proxy endpoints;
	// the game's connections to them are then taken over (sysproxy.go).
	SystemProxies func() []sysproxy.Endpoint
	// Environment, when set, describes the network for the log at every
	// start: adapters, addresses, DNS servers and the system proxy.
	Environment func() []string
	System      System
	Checks      CheckFuncs
	// StartDNS starts the local DNS server for the game's domains; nil
	// uses dnsx.ListenServer.
	StartDNS func(dnsx.ServerConfig) (DNSServer, error)
}

// DNSServer is the local DNS server for the game's domains (dnsx.Server).
type DNSServer interface {
	Ports() (v4, v6 uint16)
	Summary() string
	Close() error
}

func listenDNS(cfg dnsx.ServerConfig) (DNSServer, error) {
	s, err := dnsx.ListenServer(cfg)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// State is the acceleration state.
type State string

const (
	StateIdle     State = "idle"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
)

// Status is a snapshot for the UI. Traffic is with the node, in bytes.
type Status struct {
	State          State
	Config         string
	Since          time.Time
	Accepted       int64
	Active         int64
	Upload         int64
	Download       int64
	UploadRate     int64 // bytes per second
	DownloadRate   int64
	SystemProxy    []string // system proxy endpoints being taken over
	Transport      string   // engine.TransportTCP or TransportUDP while accelerating
	Addons         map[string]bool
	NetworkWarning string
	LastError      string
}

// Errors the UI may want to distinguish.
var (
	ErrBusy       = errors.New("正在启动、停止或处理系统设置，请稍后再试")
	ErrRunning    = errors.New("加速进行中，请先停止加速")
	ErrNotRunning = errors.New("当前没有在加速")
	ErrNoConfig   = errors.New("请先选择节点配置")
)

const gameRuleKey = "game"

type session struct {
	stopNetwork    func()
	networkWarning string
	config         string
	// cfg is the whole configuration file; the core runs on the bindings
	// of transport only.
	cfg       *engine.Config
	transport string
	eng       CoreEngine
	proxyID   uint32
	rules     map[string]uint32 // gameRuleKey, systemProxyRuleKey or addon ID -> rule id
	since     time.Time
	secrets   []string

	takeover *proxyTakeover // nil when SystemProxies is not set

	// The game's DNS takeover: the local server and its DoH client through
	// the node (nil when off), and probe.TakeoverOn or TakeoverOff.
	dnsServer   DNSServer
	dnsTunnel   *dnsx.Client
	dnsTakeover string

	diag      *connDiag
	stopTrace func() // ends TraceConnections; only after the redirector stopped
	observed  bool   // the engine reports its connections to diag
}

// Controller is safe for concurrent use.
type Controller struct {
	deps Deps
	log  *logx.Logger

	// Serialize lifecycle and maintenance across calls into the system and DLL.
	// UI actions fail fast. Shutdown waits for the current operation to finish.
	operation sync.Mutex
	mu        sync.Mutex
	quitting  bool
	state     State
	settings  store.Settings
	session   *session
	red       Redirector
	lastErr   string
	watchers  map[int]func(Status)
	nextWatch int
}

// New loads the settings and prepares the controller. A damaged settings file
// is reported in the log and replaced by the defaults in memory.
func New(deps Deps) *Controller {
	deps.Checks.fillDefaults()
	log := deps.Log
	if log == nil {
		log, _ = logx.New("", 0)
		deps.Log = log
	}
	mlog.SetOutput(log.Writer(logx.Core))
	dnsx.Entrance.SetNotify(func(msg string) { log.Printf(logx.App, "%s", msg) })
	settings, err := deps.Layout.LoadSettings()
	if err != nil {
		log.Printf(logx.App, "%v", err)
	}
	return &Controller{deps: deps, log: log, state: StateIdle, settings: settings, watchers: make(map[int]func(Status))}
}

// Settings returns a copy of the current settings.
func (c *Controller) Settings() store.Settings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return copySettings(c.settings)
}

// Status returns the current state.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

func (c *Controller) statusLocked() Status {
	st := Status{State: c.state, Config: c.settings.CurrentConfig, LastError: c.lastErr, Addons: copySettings(c.settings).Addons}
	if c.session != nil {
		st.Config = c.session.config
		st.NetworkWarning = c.session.networkWarning
		st.Transport = c.session.transport
		st.Since = c.session.since
		stats := c.session.eng.Stats()
		st.Accepted, st.Active = stats.Accepted, stats.Active
		st.Upload, st.Download = stats.Upload, stats.Download
		st.UploadRate, st.DownloadRate = stats.UploadRate, stats.DownloadRate
		if t := c.session.takeover; t != nil {
			st.SystemProxy = t.endpointNames()
		}
	}
	return st
}

// Watch calls fn after every state change until cancel is called.
func (c *Controller) Watch(fn func(Status)) (cancel func()) {
	c.mu.Lock()
	id := c.nextWatch
	c.nextWatch++
	c.watchers[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.watchers, id)
		c.mu.Unlock()
	}
}

func (c *Controller) emit() {
	c.mu.Lock()
	st := c.statusLocked()
	fns := make([]func(Status), 0, len(c.watchers))
	for _, fn := range c.watchers {
		fns = append(fns, fn)
	}
	c.mu.Unlock()
	for _, fn := range fns {
		fn(st)
	}
}

// SelectConfig makes name (a file in configs\) the configuration to use.
func (c *Controller) SelectConfig(name string) error {
	if _, err := c.deps.Layout.LoadConfig(name); err != nil {
		return err
	}
	c.mu.Lock()
	if c.state != StateIdle {
		c.mu.Unlock()
		return ErrRunning
	}
	next := copySettings(c.settings)
	next.CurrentConfig = name
	err := c.deps.Layout.SaveSettings(next)
	if err == nil {
		c.settings = next
	}
	c.mu.Unlock()
	if err == nil {
		c.log.Printf(logx.App, "已选择节点配置 %s", name)
		c.emit()
	}
	return err
}

// SetProbeTarget changes the game endpoint used by the network check.
func (c *Controller) SetProbeTarget(address string, port int) error {
	c.mu.Lock()
	next := copySettings(c.settings)
	next.ProbeTarget = store.ProbeTarget{Address: address, Port: port}
	err := c.deps.Layout.SaveSettings(next)
	if err == nil {
		c.settings = next
	}
	c.mu.Unlock()
	return err
}

// SetTransport chooses TCP or UDP between the core and the node, for the next
// start. A configuration without a UDP binding always uses TCP.
func (c *Controller) SetTransport(transport string) error {
	if transport != engine.TransportTCP && transport != engine.TransportUDP {
		return fmt.Errorf("未知的连接方式：%q", transport)
	}
	c.mu.Lock()
	if c.state != StateIdle {
		c.mu.Unlock()
		return ErrRunning
	}
	next := copySettings(c.settings)
	next.Transport = transport
	err := c.deps.Layout.SaveSettings(next)
	if err == nil {
		c.settings = next
	}
	c.mu.Unlock()
	if err == nil {
		c.log.Printf(logx.App, "连接方式改为 %s", strings.ToUpper(transport))
		c.emit()
	}
	return err
}

// startTransport is how a start reaches the node: UDP when the user chose it
// and the configuration has a UDP binding, otherwise TCP, unless the
// configuration has nothing but UDP.
func startTransport(cfg *engine.Config, chosen string) string {
	tcp, udp := cfg.Transports()
	if udp && (chosen == engine.TransportUDP || !tcp) {
		return engine.TransportUDP
	}
	return engine.TransportTCP
}

// startCore starts the core on the bindings of one transport of cfg.
func (c *Controller) startCore(cfg *engine.Config, transport string) (CoreEngine, error) {
	run, err := cfg.ForTransport(transport)
	if err != nil {
		return nil, err
	}
	return c.deps.StartEngine(run)
}

// udpCheckTimeout bounds the UDP start's hello, SOCKS5 included.
const udpCheckTimeout = 5 * time.Second

// udpBlocked is the network check's reason when only TCP reaches the node.
const udpBlocked = "经 UDP 连不上节点，可能是节点没有放行 UDP，或本机网络限制了 UDP；可改用 TCP"

// SetAddon switches an optional acceleration. While accelerating, the rule
// is added or removed immediately and applies to new connections.
func (c *Controller) SetAddon(id string, on bool) error {
	addon, ok := findAddon(id)
	if !ok {
		return fmt.Errorf("未知的可选加速项：%q", id)
	}
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		c.emit()
	}()
	if c.state == StateStarting || c.state == StateStopping {
		return ErrBusy
	}
	if c.settings.Addons[id] == on {
		return nil
	}
	next := copySettings(c.settings)
	next.Addons[id] = on
	// A read-only or full disk must never change the live routing rules.
	if err := c.deps.Layout.SaveSettings(next); err != nil {
		return err
	}
	if c.state == StateRunning {
		if err := c.applyAddonLocked(addon, next); err != nil {
			if rollback := c.deps.Layout.SaveSettings(c.settings); rollback != nil {
				return fmt.Errorf("%w；恢复原设置失败：%v", err, rollback)
			}
			return err
		}
	}
	c.settings = next
	return nil
}

// applyAddonLocked updates the takeover first. Editing its process list
// keeps both its position and its enabled state, even on rollback.
func (c *Controller) applyAddonLocked(addon profiles.Addon, next store.Settings) error {
	sess := c.session
	edit := func(settings store.Settings) error {
		if t := sess.takeover; t != nil {
			hosts, ports, _ := ruleTargets(t.endpoints)
			return c.red.EditTCPRule(t.ruleID, proxiedProcesses(settings), hosts, ports, t.proxyID)
		}
		return nil
	}
	if err := edit(next); err != nil {
		return fmt.Errorf("更新系统代理接管规则失败：%w", err)
	}
	var err error
	if next.Addons[addon.ID] {
		var id uint32
		id, err = c.red.AddProxyRule(addon.ProcessList(), sess.proxyID)
		if err == nil {
			sess.rules[addon.ID] = id
			c.log.Printf(logx.App, "已开启 %s 加速（对新连接生效）", addon.Name)
		}
	} else if !c.red.DeleteRule(sess.rules[addon.ID]) {
		err = fmt.Errorf("关闭 %s 加速失败，分流核心未能删除规则", addon.Name)
	} else {
		delete(sess.rules, addon.ID)
		c.log.Printf(logx.App, "已关闭 %s 加速（已建立的连接不受影响）", addon.Name)
	}
	if err != nil {
		if rollback := edit(c.settings); rollback != nil {
			return fmt.Errorf("%w；恢复系统代理接管规则失败，请停止加速后重试：%v", err, rollback)
		}
		return err
	}
	if sess.diag != nil {
		sess.diag.setPrograms(proxiedProcesses(next))
	}
	return nil
}

// Start begins acceleration. Warnings are non-fatal findings for the user.
// On failure every step already taken is undone in reverse order.
func (c *Controller) Start() (warnings []string, err error) {
	if !c.operation.TryLock() {
		return nil, ErrBusy
	}
	defer c.operation.Unlock()
	c.mu.Lock()
	if c.quitting {
		c.mu.Unlock()
		return nil, ErrBusy
	}
	if c.state == StateRunning {
		c.mu.Unlock()
		return nil, ErrRunning
	}
	c.state = StateStarting
	c.lastErr = ""
	settings := copySettings(c.settings)
	c.mu.Unlock()
	c.emit()

	sess, warnings, err := c.startSession(settings)
	if err == nil && c.deps.watchNetwork != nil {
		if e := c.startNetworkWatch(sess); e != nil {
			c.log.Printf(logx.App, "网络变化监听失败：%v", e)
			warnings = append(warnings, "无法监听网络变化，切换网络或唤醒电脑后请手动检查加速状态。")
		}
	}

	c.mu.Lock()
	if err != nil {
		c.state = StateIdle
		c.lastErr = err.Error()
	} else {
		c.state = StateRunning
		c.session = sess
		if sess.takeover != nil {
			c.watchSystemProxy(sess.takeover)
		}
	}
	c.mu.Unlock()
	c.emit()
	return warnings, err
}

func (c *Controller) startSession(s store.Settings) (sess *session, warnings []string, err error) {
	var undo []func()
	var secrets []string
	defer func() {
		if err == nil {
			return
		}
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
		for _, s := range secrets {
			c.log.RemoveSecret(s)
		}
		c.log.Printf(logx.App, "开始加速失败：%v", err)
	}()

	sys := c.deps.System
	if !sys.Elevated() {
		return nil, nil, errors.New("需要以管理员身份运行 MSBOOST 启动器")
	}
	for _, conflict := range sys.Conflicts() {
		if conflict.Blocking {
			return nil, nil, errors.New(conflict.Message)
		}
		warnings = append(warnings, conflict.Message)
	}
	if s.CurrentConfig == "" {
		return nil, nil, ErrNoConfig
	}
	if err := c.waitForDriver(); err != nil {
		return nil, nil, err
	}
	if prepare := c.deps.PrepareRuntime; prepare != nil {
		release, err := prepare()
		if err != nil {
			return nil, nil, fmt.Errorf("分流组件检查失败：%w", err)
		}
		// Held until the DLL is loaded and the driver has started.
		defer release()
	}
	cfg, err := c.deps.Layout.LoadConfig(s.CurrentConfig)
	if err != nil {
		return nil, nil, err
	}
	if err := c.deps.Checks.missingIPv6(cfg.Profile); err != nil {
		return nil, nil, err
	}
	ensured, rollback, err := sys.PrepareFirewallRule()
	if rollback != nil {
		undo = append(undo, func() {
			if e := rollback(); e != nil {
				err = errors.Join(err, e)
			}
		})
	}
	if err != nil {
		return nil, nil, fmt.Errorf("无法确保 MSBOOST 防火墙入站放行规则：%w", err)
	}
	if !ensured {
		c.log.Printf(logx.App, "Windows 防火墙服务未运行，已跳过入站放行规则设置")
	}
	if pw := cfg.Profile.GetUser().GetPassword(); pw != "" {
		c.log.AddSecret(pw)
		secrets = append(secrets, pw)
	}
	if env := c.deps.Environment; env != nil {
		for _, line := range env() {
			c.log.Printf(logx.App, "%s", line)
		}
	}

	transport := startTransport(cfg, s.Transport)
	eng, err := c.startCore(cfg, transport)
	if err != nil {
		return nil, nil, err
	}
	// UDP is proven with a hello before any game traffic goes into it; a
	// node, security group or network that drops UDP falls back to TCP.
	if transport == engine.TransportUDP {
		user, password := eng.Credential()
		if err := c.deps.Checks.Hello(probe.Proxy{Addr: eng.Addr().String(), User: user, Password: password}, udpCheckTimeout); err != nil {
			eng.Close()
			if tcp, _ := cfg.Transports(); !tcp {
				return nil, nil, fmt.Errorf("UDP 连不上节点，当前配置仅支持 UDP，无法改用 TCP：%w", err)
			}
			c.log.Printf(logx.App, "UDP 连不上节点（%v），本次改用 TCP", err)
			warnings = append(warnings, "UDP 连不上节点，本次改用 TCP 加速。可能是节点没有放行 UDP，或本机网络限制了 UDP")
			transport = engine.TransportTCP
			if eng, err = c.startCore(cfg, transport); err != nil {
				return nil, nil, err
			}
		}
	}
	undo = append(undo, func() { eng.Close() })
	user, password := eng.Credential()
	for _, secret := range []string{user, password} {
		c.log.AddSecret(secret)
		secrets = append(secrets, secret)
	}
	c.log.Printf(logx.App, "MSBOOST 核心已启动（%s），本地端口 %d", strings.ToUpper(transport), eng.Addr().Port)

	diag := newConnDiag(c.log)
	diag.setPrograms(proxiedProcesses(s))
	diag.setProxy(eng.Addr().Port, "加速")
	observed := false
	if o, ok := eng.(observer); ok {
		o.Observe(diag.request)
		observed = true
	}

	red, err := c.redirector()
	if err != nil {
		return nil, nil, err
	}
	red.Prepare()
	game := profiles.DefaultMapleStory()
	proxyID, err := red.AddSOCKS5("127.0.0.1", uint16(eng.Addr().Port), user, password, game.SendDomainToProxy)
	if err != nil {
		return nil, nil, err
	}
	undo = append(undo, func() { red.DeleteProxy(proxyID) })

	rules := make(map[string]uint32)
	addRule := func(key, processes string) error {
		id, err := red.AddProxyRule(processes, proxyID)
		if err != nil {
			return err
		}
		rules[key] = id
		undo = append(undo, func() { red.DeleteRule(id) })
		return nil
	}
	// The system-proxy rule must come first: rules match in order.
	var takeover *proxyTakeover
	if c.deps.SystemProxies != nil {
		if takeover, err = c.startTakeover(red, eng, proxiedProcesses(s), &undo, &secrets); err != nil {
			return nil, nil, err
		}
		rules[systemProxyRuleKey] = takeover.ruleID
		diag.setProxy(takeover.server.Addr().Port, "改由 MSBOOST 接管（系统代理）")
	}
	if err := addRule(gameRuleKey, game.ProcessList()); err != nil {
		return nil, nil, err
	}
	for _, addon := range profiles.Addons() {
		if s.Addons[addon.ID] {
			if err := addRule(addon.ID, addon.ProcessList()); err != nil {
				return nil, nil, err
			}
		}
	}
	dnsServer, dnsTunnel, dnsTakeover := c.startDNSTakeover(red, eng, game, &undo)
	stopTrace := red.TraceConnections(diag.decision)
	undo = append(undo, stopTrace)
	if !red.Start() {
		if err := red.RelayStartError(); err != nil {
			return nil, nil, err
		}
		if sys.DriverUnloading() {
			return nil, nil, errDriverUnloading
		}
		return nil, nil, errors.New("分流启动失败，详细原因见日志")
	}
	if warning := red.IPv6RelayWarning(); warning != "" {
		warnings = append(warnings, warning)
	}
	if dnsTakeover == probe.TakeoverOn {
		// Only now that the intercept runs: Fake-IP answers cached before
		// would otherwise stay in use, and flushing earlier could let new
		// ones in before the intercept starts.
		if err := sys.FlushDNSCache(); err != nil {
			c.log.Printf(logx.App, "刷新系统 DNS 缓存失败（%v）：加速前缓存的游戏域名解析结果要过期后才会更新", err)
		}
	}

	if running := sys.RunningProcesses(game.Processes); len(running) > 0 {
		warnings = append(warnings, "这些游戏进程在加速开始前已在运行："+strings.Join(running, "、")+"。已建立的连接不会被加速，请重启游戏")
	}
	c.log.Printf(logx.App, "加速已开始（节点配置 %s）", s.CurrentConfig)
	for _, w := range warnings {
		c.log.Printf(logx.App, "提醒：%s", w)
	}
	return &session{
		config: s.CurrentConfig, cfg: cfg, transport: transport, eng: eng, proxyID: proxyID,
		rules: rules, since: time.Now(), secrets: secrets, takeover: takeover,
		dnsServer: dnsServer, dnsTunnel: dnsTunnel, dnsTakeover: dnsTakeover,
		diag: diag, stopTrace: stopTrace, observed: observed,
	}, warnings, nil
}

// startDNSTakeover starts the local DNS server for the game's domains and
// points the redirector's intercept (patch P6) at it, so the game gets real
// addresses even when a soft router answers with Fake-IPs. Without the
// patch, or when the server cannot start, acceleration goes on without it.
func (c *Controller) startDNSTakeover(red Redirector, eng CoreEngine, game profiles.Game, undo *[]func()) (DNSServer, *dnsx.Client, string) {
	if len(game.DNSDomains) == 0 {
		return nil, nil, ""
	}
	user, password := eng.Credential()
	tunnel := dnsx.NewClient(dnsx.TunnelTiers(), dnsx.Options{
		Dial: tunnelDial(probe.Proxy{Addr: eng.Addr().String(), User: user, Password: password}),
	})
	start := c.deps.StartDNS
	if start == nil {
		start = listenDNS
	}
	server, err := start(dnsx.ServerConfig{
		Direct:  dnsx.Direct(),
		Tunnel:  tunnel,
		Allowed: dnsx.DomainMatcher(game.DNSDomains),
		Log:     func(line string) { c.log.Printf(logx.App, "%s", line) },
	})
	if err != nil {
		c.log.Printf(logx.App, "游戏域名 DNS 接管未启用：%v", err)
		return nil, nil, probe.TakeoverOff
	}
	port4, port6 := server.Ports()
	if err := red.SetDNSIntercept(port4, port6, game.DNSDomainList()); err != nil {
		server.Close()
		tunnel.CloseIdleConnections()
		c.log.Printf(logx.App, "游戏域名 DNS 接管未启用：%v。经软路由 Fake-IP 上网时游戏可能被反作弊关闭，请更新 MSBOOST 启动器", err)
		return nil, nil, probe.TakeoverOff
	}
	*undo = append(*undo, func() {
		red.SetDNSIntercept(0, 0, "")
		server.Close()
		tunnel.CloseIdleConnections()
	})
	if port6 == 0 {
		c.log.Printf(logx.App, "游戏域名 DNS 接管已就绪：%d 个域名，本地端口 %d（仅 IPv4）", len(game.DNSDomains), port4)
	} else {
		c.log.Printf(logx.App, "游戏域名 DNS 接管已就绪：%d 个域名，本地端口 %d（IPv4）、%d（IPv6）", len(game.DNSDomains), port4, port6)
	}
	return server, tunnel, probe.TakeoverOn
}

// stopDNSTakeover runs after the redirector stopped: nothing is sent to the
// local server any more.
func (c *Controller) stopDNSTakeover(red Redirector, sess *session) {
	if sess.dnsServer == nil {
		return
	}
	if err := red.SetDNSIntercept(0, 0, ""); err != nil {
		c.log.Printf(logx.App, "关闭游戏域名 DNS 接管失败：%v", err)
	}
	sess.dnsServer.Close()
	if sess.dnsTunnel != nil {
		sess.dnsTunnel.CloseIdleConnections()
	}
	// The answers given while accelerating go too.
	if err := c.deps.System.FlushDNSCache(); err != nil {
		c.log.Printf(logx.App, "刷新系统 DNS 缓存失败：%v", err)
	}
	c.log.Printf(logx.App, "%s", sess.dnsServer.Summary())
}

// tunnelDial opens a connection through the node's local SOCKS5 port, for
// DoH when the direct servers fail.
func tunnelDial(p probe.Proxy) dnsx.DialFunc {
	return func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, portText, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portText)
		if err != nil {
			return nil, err
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(5 * time.Second)
		}
		conn, err := probe.DialSOCKS5(p, host, port, deadline)
		if err != nil {
			return nil, err
		}
		conn.SetDeadline(time.Time{}) // the HTTP client sets its own
		return conn, nil
	}
}

// observer is implemented by engines that report the connections they serve
// (engine.Engine); the fakes in tests may leave it out.
type observer interface {
	Observe(fn func(engine.Request))
}

// waitIdle waits up to max for an observed engine's connections to close, so
// their records are written before the session summary.
func waitIdle(eng CoreEngine, max time.Duration) {
	deadline := time.Now().Add(max)
	for eng.Stats().Active > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
}

// How long a start waits for a previous packet driver to finish unloading.
var (
	driverWait = 60 * time.Second
	driverPoll = time.Second
)

var errDriverUnloading = errors.New("分流驱动一直没有卸载完成。请关闭其他使用分流驱动的软件（如 ProxyBridge、GoodbyeDPI）后再试；如果仍然不行，重启电脑即可")

// waitForDriver waits while the packet driver is still being removed, which
// happens for a while after another WinDivert program (such as ProxyBridge)
// has let go of it; starting before that fails with error 1058.
func (c *Controller) waitForDriver() error {
	sys := c.deps.System
	if !sys.DriverUnloading() {
		return nil
	}
	c.log.Printf(logx.App, "分流驱动还在卸载（通常是刚关闭的其他分流软件还占用着它），正在等待，最多 %d 秒", int(driverWait/time.Second))
	deadline := time.Now().Add(driverWait)
	for sys.DriverUnloading() {
		if time.Now().After(deadline) {
			return errDriverUnloading
		}
		time.Sleep(driverPoll)
	}
	c.log.Printf(logx.App, "分流驱动已卸载完成，继续开始加速")
	return nil
}

func (c *Controller) redirector() (Redirector, error) {
	c.mu.Lock()
	red := c.red
	c.mu.Unlock()
	if red != nil {
		return red, nil
	}
	red, err := c.deps.LoadRedirector()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.red = red
	c.mu.Unlock()
	return red, nil
}

// Stop ends acceleration: interception first, then rules, the driver and the
// core. Existing game connections through the node are closed.
func (c *Controller) Stop() error {
	if !c.operation.TryLock() {
		return ErrBusy
	}
	defer c.operation.Unlock()
	return c.stop()
}

// stop is called with operation held.
func (c *Controller) stop() error {
	c.mu.Lock()
	if c.state == StateIdle {
		c.mu.Unlock()
		return ErrNotRunning
	}
	c.state = StateStopping
	sess, red := c.session, c.red
	c.mu.Unlock()
	c.emit()
	if sess.stopNetwork != nil {
		sess.stopNetwork()
	}
	if sess.takeover != nil {
		sess.takeover.stopWatching() // outside c.mu: the watcher takes it
	}

	started := time.Now()
	if !red.Stop() {
		c.log.Printf(logx.App, "分流已处于停止状态")
	}
	if sess.stopTrace != nil {
		sess.stopTrace() // only now: the redirector no longer calls back
	}
	c.stopDNSTakeover(red, sess)
	ids := make([]uint32, 0, len(sess.rules))
	for _, id := range sess.rules {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	for _, id := range ids {
		red.DeleteRule(id)
	}
	red.DeleteProxy(sess.proxyID)
	if sess.takeover != nil {
		c.stopTakeover(red, sess.takeover)
	}
	if state, err := c.deps.System.StopDriver(); err != nil {
		c.log.Printf(logx.App, "驱动未能卸载（%s）：%v。如果其他软件正在使用它，这是正常的", state, err)
	} else {
		c.log.Printf(logx.App, "驱动状态：%s", state)
	}
	stats := sess.eng.Stats()
	sess.eng.Close()
	if sess.observed {
		waitIdle(sess.eng, 2*time.Second)
	}
	for _, s := range sess.secrets {
		c.log.RemoveSecret(s)
	}
	c.log.Printf(logx.App, "加速已停止，用时 %v；本次已使用流量 %s",
		time.Since(started).Round(time.Millisecond), FormatBytes(stats.Upload+stats.Download))
	if sess.diag != nil {
		sess.diag.finish()
	}

	c.mu.Lock()
	c.state = StateIdle
	c.session = nil
	c.mu.Unlock()
	c.emit()
	return nil
}

// Shutdown stops acceleration if needed; call it before the program exits.
func (c *Controller) Shutdown() {
	c.mu.Lock()
	c.quitting = true
	c.mu.Unlock()
	c.operation.Lock()
	defer c.operation.Unlock()
	c.stop()
}

// Preflight reports elevation and current conflicts without starting anything.
// Conflicts only matter before a start, and while a session is active our own
// relay holds the port the check looks for, so none are reported then.
func (c *Controller) Preflight() (elevated bool, conflicts []Conflict) {
	if c.Status().State != StateIdle {
		return c.deps.System.Elevated(), nil
	}
	return c.deps.System.Elevated(), c.deps.System.Conflicts()
}

// RunningGameProcesses lists game processes that are running now, so the UI
// can warn before stopping or starting acceleration.
func (c *Controller) RunningGameProcesses() []string {
	return c.deps.System.RunningProcesses(profiles.DefaultMapleStory().Processes)
}

// Cleanup removes what the launcher may leave on the system. It refuses to
// run while accelerating.
func (c *Controller) Cleanup(exePath string) ([]string, error) {
	if !c.operation.TryLock() {
		return nil, ErrBusy
	}
	defer c.operation.Unlock()
	c.mu.Lock()
	idle := c.state == StateIdle
	c.mu.Unlock()
	if !idle {
		return nil, ErrRunning
	}
	report := c.deps.System.Cleanup(exePath)
	for _, line := range report {
		c.log.Printf(logx.App, "清理：%s", line)
	}
	return report, nil
}

// FixConflict resolves a conflict that the launcher can resolve itself, such
// as stopping the official ProxyBridge. Only while idle.
func (c *Controller) FixConflict(fix string) ([]string, error) {
	if !c.operation.TryLock() {
		return nil, ErrBusy
	}
	defer c.operation.Unlock()
	c.mu.Lock()
	idle := c.state == StateIdle
	c.mu.Unlock()
	if !idle {
		return nil, ErrRunning
	}
	if !c.deps.System.Elevated() {
		return nil, errors.New("需要以管理员身份运行 MSBOOST 启动器才能处理冲突")
	}
	report, err := c.deps.System.FixConflict(fix)
	for _, line := range report {
		c.log.Printf(logx.App, "处理冲突：%s", line)
	}
	if err != nil {
		c.log.Printf(logx.App, "处理冲突失败：%v", err)
	}
	return report, err
}

// CheckResult holds the four independent network checks.
type CheckResult struct {
	ExitIP         string
	ExitIPError    string
	EntranceTarget string // the address measured, "192.0.2.10:443" or "[2001:db8::1]:443"
	Entrance       probe.Result
	GameTarget     string
	Game           probe.Result
	DNS            probe.DNSResult
	// Transport carried the full-path check; the entrance check is a TCP
	// connect to the same port either way.
	Transport string
	// NoIPv6: the entrance is IPv6 and this computer has no IPv6 network
	// that reaches it (probe.NoIPv6 says what to do).
	NoIPv6 bool
	// EntranceNote warns about the entrance measured, else "".
	EntranceNote string
}

// entranceFakeIP: DoH could not reach past the router's Fake-IP, so the
// entrance is measured, and connected, through the router.
const entranceFakeIP = "入口域名被本机 DNS 解析为 Fake-IP，且通过 DoH 获取真实地址失败，已回退使用系统解析结果：测到的是到软路由的延迟，连接要经软路由转发"

// Check runs the exit-IP lookup, the entrance TCP latency, the full-path game
// latency and the game's DNS lookups. Each is independent: one failing never
// suppresses another. While idle a temporary core is started for the check
// (no elevation needed); the DNS lookups need no core and run alongside.
func (c *Controller) Check(ctx context.Context) (CheckResult, error) {
	c.mu.Lock()
	state, sess, s := c.state, c.session, copySettings(c.settings)
	c.mu.Unlock()

	var cfg *engine.Config
	var eng CoreEngine
	var transport string
	switch state {
	case StateRunning:
		cfg, eng, transport = sess.cfg, sess.eng, sess.transport
	case StateIdle:
		if s.CurrentConfig == "" {
			return CheckResult{}, ErrNoConfig
		}
		var err error
		if cfg, err = c.deps.Layout.LoadConfig(s.CurrentConfig); err != nil {
			return CheckResult{}, err
		}
		transport = startTransport(cfg, s.Transport)
	default:
		return CheckResult{}, ErrBusy
	}

	checks := c.deps.Checks
	result := CheckResult{GameTarget: probe.HostPort(s.ProbeTarget.Address, s.ProbeTarget.Port), Transport: transport}
	target := probe.RelayTargetFromProfile(cfg.Profile)

	// An IPv6 entrance this computer cannot reach: the core could not
	// connect either, so all three say why instead of each failing on its own.
	noIPv6 := checks.missingIPv6(cfg.Profile)
	if noIPv6 == nil && eng == nil {
		// Without a fallback: a UDP check that fails shows the user why.
		var err error
		if eng, err = c.startCore(cfg, transport); err != nil {
			return CheckResult{}, err
		}
		defer eng.Close()
	}

	dns := make(chan probe.DNSResult, 1)
	go func() { dns <- checks.GameDNS(ctx) }()

	if noIPv6 != nil {
		result.NoIPv6 = true
		if target.Err == "" {
			result.EntranceTarget = probe.HostPort(target.Address, target.Port)
		}
		result.ExitIPError = noIPv6.Error()
		result.Entrance = probe.Unavailable(noIPv6.Error())
		result.Game = probe.Unavailable(noIPv6.Error())
		result.DNS = withTakeover(<-dns, sess)
		c.logCheck(result)
		return result, nil
	}

	user, password := eng.Credential()
	proxy := probe.Proxy{Addr: eng.Addr().String(), User: user, Password: password}

	if ip, err := checks.ExitIP(ctx, proxy); err != nil {
		result.ExitIPError = err.Error()
	} else {
		result.ExitIP = ip
	}

	switch {
	case target.Err != "":
		result.Entrance = probe.Unavailable(target.Err)
	default:
		if ips, reason := checks.ResolveEntrance(target.Address, probe.RelayResolveTimeout); reason != "" {
			result.Entrance = probe.Unavailable(reason)
		} else {
			if dnsx.ContainsFakeIP(ips) {
				result.EntranceNote = entranceFakeIP
			}
			var used net.IP
			result.Entrance, used = checks.Entrance(ips, target.Port, probe.DefaultSampleCount, probe.AttemptTimeout)
			if used != nil {
				result.EntranceTarget = probe.HostPort(used.String(), target.Port)
			}
			// A domain that resolves only to IPv6 this computer cannot reach.
			result.NoIPv6 = len(result.Entrance.Errors) == 1 && result.Entrance.Errors[0] == probe.NoIPv6
		}
	}

	result.Game = checks.FullPath(proxy, s.ProbeTarget.Address, s.ProbeTarget.Port, probe.FullPathOptions{})
	// Nothing came back through a UDP tunnel while the same port answers TCP:
	// UDP is dropped on the way, the node's probe is not what is missing.
	if transport == engine.TransportUDP && result.ExitIPError != "" && result.Game.SuccessCount == 0 && result.Entrance.SuccessCount > 0 {
		result.ExitIPError = udpBlocked
		result.Game = probe.Unavailable(udpBlocked)
	}
	result.DNS = withTakeover(<-dns, sess)
	c.logCheck(result)
	return result, nil
}

func (c *Controller) logCheck(r CheckResult) {
	dnsText := r.DNS.Compact()
	if detail := r.DNS.Detail(); detail != "" {
		dnsText += "：" + detail
	}
	c.log.Printf(logx.App, "网络检测（%s）：到游戏服务器 IPv4 %s；到中转 %s；到游戏 %s；本机 DNS %s", strings.ToUpper(r.Transport),
		orText(r.ExitIP, r.ExitIPError), r.Entrance.Compact(), r.Game.Compact(), dnsText)
	if r.EntranceNote != "" {
		c.log.Printf(logx.App, "网络检测：%s", r.EntranceNote)
	}
}

// GameDNS checks whether this computer resolves the game's host names; the
// support bundle runs it on its own.
func (c *Controller) GameDNS(ctx context.Context) probe.DNSResult {
	c.mu.Lock()
	sess := c.session
	c.mu.Unlock()
	return withTakeover(c.deps.Checks.GameDNS(ctx), sess)
}

// withTakeover notes whether the launcher answers the game's lookups, which
// changes what the result says about Fake-IPs.
func withTakeover(r probe.DNSResult, sess *session) probe.DNSResult {
	if sess != nil {
		r.Takeover = sess.dnsTakeover
	}
	return r
}

func orText(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func findAddon(id string) (profiles.Addon, bool) {
	for _, a := range profiles.Addons() {
		if a.ID == id {
			return a, true
		}
	}
	return profiles.Addon{}, false
}

func copySettings(s store.Settings) store.Settings {
	addons := make(map[string]bool, len(s.Addons))
	for k, v := range s.Addons {
		addons[k] = v
	}
	s.Addons = addons
	return s
}
