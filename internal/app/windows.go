//go:build windows

package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mozziexwz/node_launcher/internal/engine"
	"github.com/mozziexwz/node_launcher/internal/logx"
	"github.com/mozziexwz/node_launcher/internal/netenv"
	"github.com/mozziexwz/node_launcher/internal/redirector"
	"github.com/mozziexwz/node_launcher/internal/store"
	"github.com/mozziexwz/node_launcher/internal/sysproxy"
	"github.com/mozziexwz/node_launcher/internal/winsys"
)

// Redirector lines shown in Chinese: those that name the redirector (the UI
// only says MSBOOST) and the impostor bridge's notices (patch P5).
var redirectorMessages = map[string]string{
	"ProxyBridge started": "分流核心已启动",
	"ProxyBridge stopped": "分流核心已停止",
	"Bridge: another network driver re-sends packets, handing them back":  "检测到本机有其他网络驱动转发数据包，已自动兼容",
	"Bridge: a packet came back from the other driver, bridge turned off": "数据包在 MSBOOST 和其他网络驱动之间来回转发，已关闭自动兼容；如果加速无效，请导出诊断包联系客服",
}

func brandRedirectorLine(line string) string {
	if m, ok := redirectorMessages[line]; ok {
		return m
	}
	return strings.ReplaceAll(line, "ProxyBridge", "分流核心")
}

// NewWindows builds a controller backed by the real core, the redirector DLL
// at corePath and the Windows system helpers. prepareRuntime, if not nil,
// checks the redirector's files before every start (release builds).
func NewWindows(layout store.Layout, log *logx.Logger, corePath string, prepareRuntime func() (func(), error)) *Controller {
	return New(Deps{
		Layout: layout,
		Log:    log,
		StartEngine: func(cfg *engine.Config) (CoreEngine, error) {
			return engine.Start(cfg, 0)
		},
		LoadRedirector: func() (Redirector, error) {
			core, err := redirector.Load(corePath)
			if err != nil {
				return nil, err
			}
			go func() {
				for line := range redirector.Logs() {
					log.Printf(logx.Redirect, "%s", brandRedirectorLine(line))
				}
			}()
			return coreAdapter{core}, nil
		},
		PrepareRuntime: prepareRuntime,
		watchNetwork:   winsys.WatchNetwork,
		SystemProxies:  sysproxy.Current,
		Environment:    EnvironmentLines,
		System:         windowsSystem{},
	})
}

type coreAdapter struct{ core *redirector.Core }

const (
	relayTCP6 = 1 << 1
	relayUDP6 = 1 << 3
	relayIPv6 = relayTCP6 | relayUDP6
)

func (a coreAdapter) IPv6RelayWarning() string {
	mask, ok := a.core.GetRelayStatus()
	if !ok {
		return "分流核心版本较旧，无法核实 IPv6 中继状态，请使用启动器自带的分流核心。"
	}
	if mask&relayIPv6 == relayIPv6 {
		return ""
	}
	network, err := netenv.Collect()
	if err == nil && !network.HasPublicIPv6() {
		return ""
	}
	return relayWarning(mask)
}

func relayWarning(mask uint32) string {
	var missing []string
	if mask&relayTCP6 == 0 {
		missing = append(missing, "TCP 34010")
	}
	if mask&relayUDP6 == 0 {
		missing = append(missing, "UDP 34011")
	}
	if len(missing) == 0 {
		return ""
	}
	return "IPv6 中继监听失败，相关的 IPv6 加速流量已阻断。请检查 " + strings.Join(missing, "、") + " 端口占用后重新加速。"
}

func (a coreAdapter) Prepare() {
	a.core.EnableLogs(true)
	a.core.SetTrafficLoggingEnabled(false)
}

func (a coreAdapter) AddSOCKS5(host string, port uint16, user, password string, sendDomain bool) (uint32, error) {
	return a.core.AddProxyConfig(redirector.ProxySOCKS5, host, port, user, password, sendDomain)
}

func (a coreAdapter) DeleteProxy(id uint32) bool { return a.core.DeleteProxyConfig(id) }

func (a coreAdapter) AddProxyRule(processes string, proxyID uint32) (uint32, error) {
	return a.core.AddRule(processes, "*", "*", "*", redirector.ProtocolBoth, redirector.ActionProxy, proxyID, false)
}

func (a coreAdapter) AddTCPRule(processes, hosts, ports string, proxyID uint32) (uint32, error) {
	return a.core.AddRule(processes, hosts, ports, "*", redirector.ProtocolTCP, redirector.ActionProxy, proxyID, false)
}

func (a coreAdapter) EditTCPRule(id uint32, processes, hosts, ports string, proxyID uint32) error {
	return a.core.EditRule(id, processes, hosts, ports, "*", redirector.ProtocolTCP, redirector.ActionProxy, proxyID, false)
}

func (a coreAdapter) EnableRule(id uint32) bool  { return a.core.EnableRule(id) }
func (a coreAdapter) DisableRule(id uint32) bool { return a.core.DisableRule(id) }
func (a coreAdapter) DeleteRule(id uint32) bool  { return a.core.DeleteRule(id) }

func (a coreAdapter) SetLocalhostProxyPorts(ports []uint16) error {
	return a.core.SetLocalhostProxyPorts(ports)
}

func (a coreAdapter) SetDNSIntercept(port4, port6 uint16, domains string) error {
	return a.core.SetDNSIntercept(port4, port6, domains)
}

// TraceConnections turns on the core's connection callback, with its
// per-target deduplication, and passes the events to fn on a goroutine of
// its own. stop turns the callback off and delivers what is still queued.
func (a coreAdapter) TraceConnections(fn func(ConnEvent)) (stop func()) {
	events := redirector.Connections()
	for drained := false; !drained; { // events left from an earlier session
		select {
		case <-events:
		default:
			drained = true
		}
	}
	deliver := func(ev redirector.Connection) {
		fn(ConnEvent{Process: ev.Process, DestIP: ev.DestIP, Port: ev.Port, Info: ev.Info})
	}
	a.core.SetTrafficLoggingEnabled(true) // the core then reports each target once
	a.core.EnableConnections(true)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case ev := <-events:
				deliver(ev)
			case <-quit:
				for {
					select {
					case ev := <-events:
						deliver(ev)
					default:
						return
					}
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.core.EnableConnections(false)
			a.core.SetTrafficLoggingEnabled(false)
			close(quit)
			<-done
		})
	}
}

// EnvironmentLines describes the Windows version, the system proxy and the
// network adapters, for the log at every start and for the support bundle.
func EnvironmentLines() []string {
	snap, err := netenv.Collect()
	lines := []string{"网络环境：" + snap.Windows + "；" + systemProxyText(sysproxy.ReadSettings())}
	if err != nil {
		lines = append(lines, "读取网卡信息失败："+err.Error())
	}
	return append(lines, snap.Lines()...)
}
func (a coreAdapter) Start() bool            { return a.core.Start() }
func (a coreAdapter) RelayStartError() error { return a.core.RelayStartError() }
func (a coreAdapter) Stop() bool             { return a.core.Stop() }

type windowsSystem struct{}

func (windowsSystem) Elevated() bool { return winsys.IsElevated() }

func (windowsSystem) FlushDNSCache() error { return winsys.FlushDNSCache() }

func (windowsSystem) PrepareFirewallRule() (bool, func() error, error) {
	exePath, err := os.Executable()
	if err != nil {
		return false, nil, fmt.Errorf("无法确定启动器路径：%w", err)
	}
	return winsys.PrepareFirewallRule(redirector.FirewallRuleNames(exePath)[0], exePath)
}

func (windowsSystem) DriverUnloading() bool {
	return redirector.ServiceUnloading(redirector.WinDivertService)
}

func (windowsSystem) Conflicts() []Conflict {
	state, _ := redirector.ServiceState(redirector.ProxyBridgeService)
	running, _ := winsys.RunningMatches(winsys.ConflictingPrograms())
	exePath, _ := os.Executable()
	blockedRules, _ := winsys.BlockedInboundFirewallRules(exePath)
	found := winsys.Conflicts(winsys.ConflictInputs{
		ProxyBridgeServiceState: state,
		RelayPortsBusy:          redirector.RelayPortConflicts(),
		RunningProcesses:        running,
		FirewallBlocked:         len(blockedRules) > 0,
	})
	out := make([]Conflict, len(found))
	for i, f := range found {
		out[i] = Conflict{Message: f.Message, Blocking: f.Blocking, Fix: f.Fix}
	}
	return out
}

// FixConflict resolves either a local firewall block or an active ProxyBridge.
func (windowsSystem) FixConflict(fix string) ([]string, error) {
	if fix == winsys.FixFirewallBlock {
		const skipped = "Windows 防火墙服务未运行，已跳过防火墙规则修复"
		if winsys.FirewallServiceInactive() {
			return []string{skipped}, nil
		}
		exePath, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("无法确定启动器路径：%w", err)
		}
		if err := winsys.RemoveBlockedInboundFirewallRules(exePath); err != nil {
			return nil, err
		}
		ensured, err := winsys.EnsureFirewallRule(redirector.FirewallRuleNames(exePath)[0], exePath)
		if err == nil && !ensured {
			return []string{skipped}, nil
		}
		report := []string{"已清除 MSBOOST 启动器的入站阻止规则"}
		if err == nil {
			report = append(report, "已确认 MSBOOST 启动器的入站放行规则")
		}
		return report, err
	}
	if fix != winsys.FixProxyBridge {
		return nil, fmt.Errorf("未知的冲突处理方式：%q", fix)
	}
	var report []string
	// Ask it to exit the way its tray menu does, which also stops its core.
	exited, running, err := winsys.ExitPrograms(winsys.ProxyBridgePrograms,
		winsys.ProxyBridgeTitle, winsys.ProxyBridgeExitCommand, 8*time.Second)
	if exited > 0 {
		report = append(report, "已让 ProxyBridge 程序退出")
	}
	if err != nil {
		return report, fmt.Errorf("无法让 ProxyBridge 退出：%w", err)
	}
	if running > 0 {
		return report, errors.New("ProxyBridge 没有退出。请在它的托盘图标上右键选择“退出”（命令行版请直接关闭窗口），然后重试")
	}
	switch state, _ := redirector.ServiceState(redirector.ProxyBridgeService); state {
	case "RUNNING", "START_PENDING", "PAUSED", "CONTINUE_PENDING", "PAUSE_PENDING":
		if state, err := redirector.StopService(redirector.ProxyBridgeService, 15*time.Second); err != nil {
			return report, fmt.Errorf("无法停止 ProxyBridge 后台服务（%s）：%w", state, err)
		}
		report = append(report, "已停止 ProxyBridge 后台服务（ProxyBridgeSvc）")
	}
	if len(report) == 0 {
		report = append(report, "ProxyBridge 已不在运行")
	}
	return report, nil
}

func (windowsSystem) RunningProcesses(names []string) []string {
	running, _ := winsys.RunningMatches(names)
	return running
}

func (windowsSystem) StopDriver() (string, error) {
	return redirector.StopService(redirector.WinDivertService, 10*time.Second)
}

func (windowsSystem) Cleanup(exePath string) []string {
	var report []string
	state, err := redirector.StopService(redirector.WinDivertService, 10*time.Second)
	switch {
	case err != nil:
		report = append(report, fmt.Sprintf("驱动未能卸载（%s）：%v。可能有其他软件在使用，重启电脑后即可清除", state, err))
	case state == "NOT_INSTALLED":
		report = append(report, "驱动未安装，无需处理")
	default:
		report = append(report, "驱动状态："+state)
	}
	if winsys.FirewallServiceInactive() {
		report = append(report, "Windows 防火墙服务未运行，已跳过防火墙规则清理")
	} else {
		// Portable copies can leave one patched rule per folder. The official
		// core's rule is only removed for this executable.
		removed, err := winsys.DeleteFirewallRulesWithPrefix(redirector.RulePrefixPatched + " ")
		if err != nil {
			report = append(report, err.Error())
		}
		for _, name := range removed {
			report = append(report, "已删除防火墙规则 "+name)
		}
		official := redirector.FirewallRuleNames(exePath)[1]
		deleted, officialErr := winsys.DeleteFirewallRule(official)
		if officialErr != nil {
			report = append(report, officialErr.Error())
		} else if deleted {
			report = append(report, "已删除防火墙规则 "+official)
		}
		if err == nil && officialErr == nil && len(removed) == 0 && !deleted {
			report = append(report, "没有残留的防火墙规则")
		}
	}
	dir := winsys.ProgramDataDir()
	if _, err := os.Stat(dir); err == nil {
		if err := os.RemoveAll(dir); err == nil {
			report = append(report, "已删除 "+dir)
		} else if left, serr := deleteOnReboot(dir); serr == nil {
			// The DLLs stay loaded until the program exits.
			report = append(report, fmt.Sprintf("%s 中有 %d 个运行文件正在使用，已安排在下次重启电脑时删除", dir, left))
		} else {
			report = append(report, fmt.Sprintf("删除 %s 失败：%v", dir, err))
		}
	}
	return report
}

// deleteOnReboot schedules everything left under dir, files before their
// folders, for deletion at the next restart and returns how many files.
func deleteOnReboot(dir string) (files int, err error) {
	var paths []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		if !d.IsDir() {
			files++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	// WalkDir lists a folder before its contents; delete in reverse.
	for i := len(paths) - 1; i >= 0; i-- {
		if err := winsys.DeleteOnReboot(paths[i]); err != nil {
			return 0, err
		}
	}
	return files, nil
}
