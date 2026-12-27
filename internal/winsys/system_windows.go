//go:build windows

package winsys

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/mozziexwz/node_launcher/internal/redirector"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Conflict is something that would interfere with acceleration.
type Conflict struct {
	Message  string
	Blocking bool   // acceleration must not start while it remains
	Fix      string // identifies the available fix, if any
}

const (
	FixProxyBridge   = "proxybridge"
	FixFirewallBlock = "firewall-block"
)

// ProxyBridgePrograms are the official ProxyBridge app's processes.
var ProxyBridgePrograms = []string{"ProxyBridge.exe", "ProxyBridge_CLI.exe"}

// ProxyBridge 4.x's window title starts with ProxyBridgeTitle, and its tray
// menu "Exit" is command ProxyBridgeExitCommand (IDM_TRAY_EXIT in
// gui/res/resource.h). That path stops its core before quitting.
const (
	ProxyBridgeTitle       = "ProxyBridge"
	ProxyBridgeExitCommand = 231
)

// ConflictInputs are the facts Conflicts reasons about; gathered separately
// so the rules can be tested without the real system.
type ConflictInputs struct {
	ProxyBridgeServiceState string   // state of ProxyBridgeSvc, "" if unknown
	RelayPortsBusy          []string // from redirector.RelayPortConflicts
	RunningProcesses        []string // names of running conflicting programs
	FirewallBlocked         bool     // enabled inbound block for the current executable
}

// conflictingPrograms intercept traffic the same way and would double-proxy
// or fight over the relay ports.
var conflictingPrograms = []string{"ProxyBridge.exe", "ProxyBridge_CLI.exe", "Netch.exe"}

// ConflictingPrograms lists the process names Conflicts looks for.
func ConflictingPrograms() []string { return append([]string(nil), conflictingPrograms...) }

// Conflicts turns the gathered facts into user-facing findings. Third-party
// names are spelled out here because the user has to close those programs.
func Conflicts(in ConflictInputs) []Conflict {
	var out []Conflict
	if in.ProxyBridgeServiceState == "RUNNING" || in.ProxyBridgeServiceState == "START_PENDING" {
		out = append(out, Conflict{
			Message:  "检测到 ProxyBridge 的后台服务正在运行，它会和 MSBOOST 抢用分流驱动，需要先停止",
			Blocking: true,
			Fix:      FixProxyBridge,
		})
	}
	running := make(map[string]bool)
	for _, p := range in.RunningProcesses {
		running[strings.ToLower(p)] = true
	}
	if running["proxybridge.exe"] || running["proxybridge_cli.exe"] {
		out = append(out, Conflict{Message: "检测到 ProxyBridge 正在运行，需要先退出它", Blocking: true, Fix: FixProxyBridge})
	}
	if running["netch.exe"] {
		out = append(out, Conflict{Message: "检测到 Netch 正在运行，同时使用可能重复代理游戏，建议先退出 Netch", Blocking: false})
	}
	if len(in.RelayPortsBusy) > 0 && in.ProxyBridgeServiceState != "RUNNING" {
		out = append(out, Conflict{
			Message:  "分流所需的本地端口被占用（" + strings.Join(in.RelayPortsBusy, "、") + "），请关闭占用它的程序后重试",
			Blocking: true,
		})
	}
	if in.FirewallBlocked {
		out = append(out, Conflict{
			Message:  "Windows 防火墙存在阻止 MSBOOST 启动器入站的规则，会导致加速连接超时",
			Blocking: true,
			Fix:      FixFirewallBlock,
		})
	}
	return out
}

// IsElevated reports whether the process runs with an elevated token.
func IsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// ErrAlreadyRunning means another launcher instance holds the lock.
var ErrAlreadyRunning = errors.New("另一个 MSBOOST 启动器正在运行")

// AcquireInstance takes a per-session named mutex so that only one launcher
// (window or command line) drives the core at a time.
func AcquireInstance(name string) (release func(), err error) {
	p, err := windows.UTF16PtrFromString(`Local\` + name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, p)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return nil, ErrAlreadyRunning
	}
	if err != nil {
		return nil, err
	}
	return func() { windows.CloseHandle(h) }, nil
}

var firewallRuleMu sync.Mutex // serialize inspection and repair within the launcher

// FirewallServiceInactive reports whether MpsSvc is stopped or absent.
// An unreadable service state still calls for normal firewall rule handling.
func FirewallServiceInactive() bool {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(scm)
	name, _ := windows.UTF16PtrFromString("MpsSvc")
	service, err := windows.OpenService(scm, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST)
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS
	return windows.QueryServiceStatus(service, &status) == nil && status.CurrentState == windows.SERVICE_STOPPED
}

// EnsureFirewallRule verifies the inbound allow before any relay listener
// starts. It returns false with no error when MpsSvc is inactive.
func EnsureFirewallRule(name, exePath string) (bool, error) {
	ensured, rollback, err := PrepareFirewallRule(name, exePath)
	if err != nil && rollback != nil {
		err = errors.Join(err, rollback())
	}
	return ensured, err
}

// PrepareFirewallRule returns an undo only for a rule added by this start,
// even if the final verification fails. Existing valid rules stay in place.
func PrepareFirewallRule(name, exePath string) (ensured bool, rollback func() error, err error) {
	firewallRuleMu.Lock()
	defer firewallRuleMu.Unlock()
	if FirewallServiceInactive() {
		return false, rollback, nil
	}
	if err := ensureActiveFirewallRule(name, exePath, &rollback); err != nil {
		if FirewallServiceInactive() {
			return false, rollback, nil
		}
		return false, rollback, err
	}
	return true, rollback, nil
}

func ensureActiveFirewallRule(name, exePath string, rollback *func() error) error {
	state, err := relayFirewallRuleState(name, exePath)
	if err != nil {
		return err
	}
	if state.valid {
		return nil
	}
	if len(state.staleApps) > 0 {
		var deleteErr error
		for _, app := range state.staleApps {
			// Keep the stored App spelling for deletion, including environment variables.
			out, err := runFirewallNetsh("delete", "rule", "name="+name, "program="+app, "dir=in")
			if err != nil && deleteErr == nil {
				deleteErr = fmt.Errorf("删除旧防火墙规则 %s 失败：%w（%s）", name, err, out)
			}
		}
		// Windows can resolve two different App values to the same program,
		// so one deletion may already have removed both.
		state, err = relayFirewallRuleState(name, exePath)
		if err != nil {
			return err
		}
		if len(state.staleApps) > 0 {
			if deleteErr != nil {
				return deleteErr
			}
			return fmt.Errorf("防火墙规则 %s 仍有失效的同名规则", name)
		}
	}
	if state.valid {
		return nil
	}
	out, err := runFirewallNetsh("add", "rule", "name="+name,
		"dir=in", "action=allow", "program="+exePath, "enable=yes", "profile=any",
		"description=Lets the MSBOOST launcher's local relay receive redirected game connections on every network profile (VPN adapters are Public).")
	if err != nil {
		return fmt.Errorf("添加防火墙规则 %s 失败：%w（%s）", name, err, out)
	}
	*rollback = func() error {
		firewallRuleMu.Lock()
		defer firewallRuleMu.Unlock()
		out, err := runFirewallNetsh("delete", "rule", "name="+name, "program="+exePath, "dir=in")
		if err != nil {
			return fmt.Errorf("撤销本次新增的中继防火墙规则失败：%w（%s）", err, out)
		}
		return nil
	}
	state, err = relayFirewallRuleState(name, exePath)
	if err != nil {
		return err
	}
	if !state.valid || len(state.staleApps) > 0 {
		return fmt.Errorf("无法确认防火墙规则 %s 已在所有网络配置文件上放行入站", name)
	}
	return nil
}

func runFirewallNetsh(args ...string) (string, error) {
	return runFirewallCommand(15*time.Second, "netsh.exe", append([]string{"advfirewall", "firewall"}, args...))
}

func runFirewallPowerShell(script string, env ...string) (string, error) {
	const utf8Output = "[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)\n"
	return runFirewallCommand(30*time.Second, `WindowsPowerShell\v1.0\powershell.exe`,
		[]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", utf8Output + script}, env...)
}

func runFirewallCommand(timeout time.Duration, executable string, args []string, env ...string) (string, error) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("无法定位 Windows 系统目录：%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(systemDir, executable), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("命令执行超时：%w", ctx.Err())
	}
	return strings.TrimSpace(decodeCommandOutput(out)), err
}

func decodeCommandOutput(out []byte) string {
	if utf8.Valid(out) {
		return string(out)
	}
	const cpOEM = 1 // CP_OEMCP uses the system OEM code page, e.g. CP936.
	if decoded, err := decodeCodePage(out, cpOEM); err == nil {
		return decoded
	}
	return strings.ToValidUTF8(string(out), "�")
}

func decodeCodePage(out []byte, codePage uint32) (string, error) {
	if len(out) == 0 {
		return "", nil
	}
	size, err := windows.MultiByteToWideChar(codePage, 0, &out[0], int32(len(out)), nil, 0)
	if err != nil {
		return "", err
	}
	wide := make([]uint16, size)
	n, err := windows.MultiByteToWideChar(codePage, 0, &out[0], int32(len(out)), &wide[0], size)
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(wide[:n]), nil
}

const firewallRulesKey = `SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy\FirewallRules`

// BlockedInboundFirewallRules reads the local rule IDs for enabled inbound
// blocks that match exePath while the firewall service is active.
func BlockedInboundFirewallRules(exePath string) ([]string, error) {
	if exePath == "" || FirewallServiceInactive() {
		return nil, nil
	}
	var blocked []string
	err := readFirewallRules(func(id string, rule firewallRule) {
		if rule.blocksInbound(exePath) {
			blocked = append(blocked, id)
		}
	})
	return blocked, err
}

type relayFirewallRules struct {
	valid     bool
	staleApps []string
}

func (s *relayFirewallRules) inspect(rule firewallRule, name, exePath string) {
	if !strings.EqualFold(rule.direction, "In") || !strings.EqualFold(rule.name, name) || !rule.matchesApp(exePath) {
		return
	}
	if rule.allowsRelay() {
		s.valid = true
	} else if !slices.Contains(s.staleApps, rule.app) {
		s.staleApps = append(s.staleApps, rule.app)
	}
}

func relayFirewallRuleState(name, exePath string) (relayFirewallRules, error) {
	var state relayFirewallRules
	err := readFirewallRules(func(_ string, rule firewallRule) {
		state.inspect(rule, name, exePath)
	})
	return state, err
}

func readFirewallRules(visit func(id string, rule firewallRule)) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, firewallRulesKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法读取 Windows 防火墙规则：%w", err)
	}
	defer key.Close()
	names, err := key.ReadValueNames(0)
	if err != nil {
		return fmt.Errorf("无法列出 Windows 防火墙规则：%w", err)
	}
	for _, id := range names {
		value, _, err := key.GetStringValue(id)
		if errors.Is(err, registry.ErrNotExist) || errors.Is(err, registry.ErrUnexpectedType) {
			continue
		}
		if err != nil {
			return fmt.Errorf("无法读取 Windows 防火墙规则 %q：%w", id, err)
		}
		visit(id, parseFirewallRule(value))
	}
	return nil
}

type firewallRule struct {
	name, app, direction, action, protocol string
	enabled, restrictedProfiles            bool
	restrictedScope                        bool
	profiles                               uint8
}

const (
	profileDomain uint8 = 1 << iota
	profilePrivate
	profilePublic
	profileAll = profileDomain | profilePrivate | profilePublic
)

func parseFirewallRule(raw string) firewallRule {
	var rule firewallRule
	for field := range strings.SplitSeq(raw, "|") {
		name, value, _ := strings.Cut(field, "=")
		switch name {
		case "Active":
			rule.enabled = strings.EqualFold(value, "TRUE")
		case "Dir":
			rule.direction = value
		case "Action":
			rule.action = value
		case "App":
			rule.app = value
		case "Name":
			rule.name = value
		case "Protocol":
			rule.protocol = value
		case "LA4", "RA4", "LA6", "RA6", "LPort", "RPort", "IF", "IFType", "Svc":
			// A rule created for the whole program omits scope filters.
			rule.restrictedScope = rule.restrictedScope || value != ""
		case "Profile":
			rule.restrictedProfiles = true
			switch strings.ToLower(value) {
			case "domain":
				rule.profiles |= profileDomain
			case "private":
				rule.profiles |= profilePrivate
			case "public":
				rule.profiles |= profilePublic
			case "any":
				rule.profiles |= profileAll
			}
		}
	}
	return rule
}

func (r firewallRule) matchesApp(exePath string) bool {
	if r.app == "" || exePath == "" {
		return false
	}
	if strings.EqualFold(r.app, exePath) {
		return true
	}
	if strings.Contains(r.app, "%") {
		expanded, err := registry.ExpandString(r.app)
		return err == nil && strings.EqualFold(expanded, exePath)
	}
	return false
}

func (r firewallRule) allowsRelay() bool {
	// The registry omits Profile and Protocol when the rule covers all of them.
	return r.enabled && !r.restrictedScope && strings.EqualFold(r.direction, "In") && strings.EqualFold(r.action, "Allow") &&
		(!r.restrictedProfiles || r.profiles == profileAll) &&
		(r.protocol == "" || r.protocol == "256" || strings.EqualFold(r.protocol, "Any"))
}

func (r firewallRule) blocksInbound(exePath string) bool {
	return r.enabled && strings.EqualFold(r.direction, "In") && strings.EqualFold(r.action, "Block") && r.matchesApp(exePath)
}

// RemoveBlockedInboundFirewallRules deletes local blocks by rule ID through
// Windows Firewall. Display names can be shared by unrelated rules.
func RemoveBlockedInboundFirewallRules(exePath string) error {
	ids, err := BlockedInboundFirewallRules(exePath)
	if err != nil || len(ids) == 0 {
		return err
	}
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	// Recheck the application and rule properties in case the rule changed
	// since the registry read. Pass the IDs as data and compare them literally.
	const script = `
$ErrorActionPreference = 'Stop'
$ids = ConvertFrom-Json -InputObject $env:MSBOOST_FIREWALL_RULE_IDS
Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object {
    $ids -contains $_.Name -and $_.Enabled -eq 'True' -and
    $_.Direction -eq 'Inbound' -and $_.Action -eq 'Block'
} | ForEach-Object {
    $rule = $_
    $app = Get-NetFirewallApplicationFilter -AssociatedNetFirewallRule $rule
    $program = [Environment]::ExpandEnvironmentVariables([string]$app.Program)
    if ([string]::Equals($program, $env:MSBOOST_FIREWALL_EXE, [StringComparison]::OrdinalIgnoreCase)) {
        Remove-NetFirewallRule -InputObject $rule
    }
}`
	if out, err := runFirewallPowerShell(script, "MSBOOST_FIREWALL_RULE_IDS="+string(encodedIDs), "MSBOOST_FIREWALL_EXE="+exePath); err != nil {
		if FirewallServiceInactive() {
			return nil
		}
		return fmt.Errorf("删除防火墙阻止规则失败：%w（%s）", err, out)
	}
	remaining, err := BlockedInboundFirewallRules(exePath)
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		return fmt.Errorf("Windows 防火墙仍有 %d 条针对启动器的入站阻止规则", len(remaining))
	}
	return nil
}

// DeleteFirewallRule cleans up the official core's rule for this executable.
func DeleteFirewallRule(name string) (deleted bool, err error) {
	if !strings.HasPrefix(name, redirector.RulePrefixOfficial+" ") {
		return false, fmt.Errorf("无效的规则名：%q", name)
	}
	removed, err := deleteRelayRules(redirector.RulePrefixOfficial+" ", name)
	return len(removed) != 0, err
}

// DeleteFirewallRulesWithPrefix includes old portable copies, even when
// their executable no longer exists. A matching prefix alone is insufficient.
func DeleteFirewallRulesWithPrefix(prefix string) ([]string, error) {
	if prefix != redirector.RulePrefixPatched+" " {
		return nil, fmt.Errorf("无效的规则前缀：%q", prefix)
	}
	return deleteRelayRules(prefix, "")
}

func (r firewallRule) relayProgram(prefix, exact string) string {
	if !strings.EqualFold(r.direction, "In") || !strings.EqualFold(r.action, "Allow") ||
		!strings.HasPrefix(r.name, prefix) || (exact != "" && r.name != exact) {
		return ""
	}
	program := r.app
	if strings.Contains(program, "%") {
		var err error
		if program, err = registry.ExpandString(program); err != nil {
			return ""
		}
	}
	if !filepath.IsAbs(program) || !slices.Contains(redirector.FirewallRuleNames(program), r.name) {
		return ""
	}
	return program
}

type relayRemoval struct{ ID, Name, Program string }

func deleteRelayRules(prefix, exact string) ([]string, error) {
	var rules []relayRemoval
	err := readFirewallRules(func(id string, rule firewallRule) {
		if program := rule.relayProgram(prefix, exact); program != "" {
			rules = append(rules, relayRemoval{id, rule.name, program})
		}
	})
	if err != nil || len(rules) == 0 {
		return nil, err
	}
	data, err := json.Marshal(rules)
	if err != nil {
		return nil, err
	}
	out, err := runFirewallPowerShell(removeRelayScript, "MSBOOST_RELAY_RULES="+string(data))
	names, rest := parseRuleNames(out, prefix)
	if err != nil {
		return names, fmt.Errorf("删除防火墙规则失败：%w（%s）", err, rest)
	}
	return names, nil
}

// Recheck each candidate against the current local policy before deleting it.
const removeRelayScript = `
$ErrorActionPreference = 'Stop'
$targets = @{}
foreach ($item in (ConvertFrom-Json -InputObject $env:MSBOOST_RELAY_RULES)) {
    $targets[$item.ID] = $item
}
Get-NetFirewallRule -PolicyStore PersistentStore | ForEach-Object {
    $rule = $_
    $item = $targets[$rule.Name]
    if ($item -and $rule.Direction -eq 'Inbound' -and $rule.Action -eq 'Allow' -and $rule.DisplayName -ceq $item.Name) {
        $app = Get-NetFirewallApplicationFilter -AssociatedNetFirewallRule $rule
        $program = [Environment]::ExpandEnvironmentVariables([string]$app.Program)
        if ([string]::Equals($program, $item.Program, [StringComparison]::OrdinalIgnoreCase)) {
            Remove-NetFirewallRule -InputObject $rule
            $item.Name
        }
    }
}`

// parseRuleNames separates the printed rule names from any other output.
func parseRuleNames(output, prefix string) (names []string, rest string) {
	var other []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, prefix):
			names = append(names, line)
		case line != "":
			other = append(other, line)
		}
	}
	return names, strings.Join(other, " ")
}

// ProgramDataDir is %ProgramData%\MSBOOST, where released runtime files live.
// The path comes from the known-folder registry, not the ProgramData
// environment variable, which the user can redefine for elevated processes.
func ProgramDataDir() string {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil || base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "MSBOOST")
}
