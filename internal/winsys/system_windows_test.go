//go:build windows

package winsys

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node_launcher/internal/redirector"
)

func TestCleanupMatchesOnlyRelayAllows(t *testing.T) {
	t.Setenv("MSBOOST_TEST_BASE", `C:\测试目录`)
	const exe = `C:\测试目录\launcher.exe`
	names := redirector.FirewallRuleNames(exe)
	prefix := redirector.RulePrefixPatched + " "
	official := redirector.RulePrefixOfficial + " "
	for _, c := range []struct {
		name, app, dir, action, prefix, exact, want string
	}{
		{names[0], exe, "In", "Allow", prefix, "", exe},
		{names[0], `%MSBOOST_TEST_BASE%\launcher.exe`, "In", "Allow", prefix, "", exe},
		{names[0], exe, "Out", "Allow", prefix, "", ""},
		{names[0], exe, "In", "Block", prefix, "", ""},
		{names[0], exe + ".other", "In", "Allow", prefix, "", ""},
		{prefix + "manual", exe, "In", "Allow", prefix, "", ""},
		{names[1], exe, "In", "Allow", prefix, "", ""},
		{names[1], exe, "In", "Allow", official, names[1], exe},
		{names[1], exe, "In", "Allow", official, official + "other", ""},
	} {
		r := parseFirewallRule("v2.30|Active=FALSE|Dir=" + c.dir + "|Action=" + c.action + "|App=" + c.app + "|Name=" + c.name + "|")
		if got := r.relayProgram(c.prefix, c.exact); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
	if _, err := DeleteFirewallRule(""); err == nil {
		t.Fatal("empty name accepted")
	}
}

func TestRelayCleanupRechecksPolicyBeforeRemoval(t *testing.T) {
	// Run the production filtering logic against in-memory objects only.
	script := strings.NewReplacer("Get-NetFirewallRule", "Get-TestRule", "Get-NetFirewallApplicationFilter", "Get-TestApp", "Remove-NetFirewallRule", "Remove-TestRule").Replace(removeRelayScript)
	if strings.Contains(script, "-NetFirewall") {
		t.Fatal("unmocked firewall command")
	}
	const fake = `
function Get-TestRule($PolicyStore) {
    if ($PolicyStore -ne 'PersistentStore') { throw 'unexpected store' }
    foreach ($id in 'ok','out','block','other','renamed','unknown') {
        $rule = [pscustomobject]@{Name=$id; DisplayName='MSBOOST relay abc'; Direction='Inbound'; Action='Allow'}
        if ($id -eq 'out') { $rule.Direction = 'Outbound' }
        if ($id -eq 'block') { $rule.Action = 'Block' }
        if ($id -eq 'renamed') { $rule.DisplayName = 'manual' }
        $rule
    }
}
function Get-TestApp($AssociatedNetFirewallRule) {
    $path = '%MSBOOST_TEST_BASE%\LAUNCHER.exe'
    if ($AssociatedNetFirewallRule.Name -eq 'other') { $path = 'C:\other.exe' }
    [pscustomobject]@{Program=$path}
}
function Remove-TestRule($InputObject) {
    if ($InputObject.Name -ne 'ok') { throw 'unsafe removal' }
    'removed'
}
`
	var targets []relayRemoval
	for _, id := range []string{"ok", "out", "block", "other", "renamed"} {
		targets = append(targets, relayRemoval{id, "MSBOOST relay abc", `C:\测试目录\launcher.exe`})
	}
	data, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	out, err := runFirewallPowerShell(fake+script, "MSBOOST_RELAY_RULES="+string(data), `MSBOOST_TEST_BASE=C:\测试目录`)
	if err != nil || strings.Join(strings.Fields(out), " ") != "removed MSBOOST relay abc" {
		t.Fatalf("cleanup: %v %q", err, out)
	}
}

func TestConflicts(t *testing.T) {
	cases := []struct {
		name     string
		in       ConflictInputs
		messages []string
		blocking bool
	}{
		{"clean", ConflictInputs{ProxyBridgeServiceState: "STOPPED"}, nil, false},
		{"service running", ConflictInputs{ProxyBridgeServiceState: "RUNNING", RelayPortsBusy: []string{"TCP 34010（0.0.0.0）"}},
			[]string{"ProxyBridge 的后台服务"}, true},
		{"gui running", ConflictInputs{RunningProcesses: []string{"ProxyBridge.exe"}}, []string{"ProxyBridge 正在运行"}, true},
		{"netch is only a warning", ConflictInputs{RunningProcesses: []string{"netch.EXE"}}, []string{"Netch"}, false},
		{"port held by something else", ConflictInputs{ProxyBridgeServiceState: "NOT_INSTALLED", RelayPortsBusy: []string{"TCP 34010（::）"}},
			[]string{"端口被占用"}, true},
		{"firewall block", ConflictInputs{FirewallBlocked: true}, []string{"Windows 防火墙存在阻止 MSBOOST 启动器入站的规则"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Conflicts(c.in)
			if len(got) != len(c.messages) {
				t.Fatalf("got %d conflicts %+v, want %d", len(got), got, len(c.messages))
			}
			blocking := false
			for i, want := range c.messages {
				if !strings.Contains(got[i].Message, want) {
					t.Errorf("message %q lacks %q", got[i].Message, want)
				}
				blocking = blocking || got[i].Blocking
			}
			if blocking != c.blocking {
				t.Errorf("blocking = %v, want %v", blocking, c.blocking)
			}
			if c.in.FirewallBlocked && got[0].Fix != FixFirewallBlock {
				t.Errorf("fix = %q, want %q", got[0].Fix, FixFirewallBlock)
			}
		})
	}
}

func TestIsBlockedInboundFirewallRule(t *testing.T) {
	const exe = `C:\Program Files\MSBOOST\测试=启动器.exe`
	const matching = `v2.33|Action=Block|Active=TRUE|Dir=In|Protocol=6|App=c:\program files\msboost\测试=启动器.EXE|Name=MSBOOST|Defer=User|`
	t.Setenv("MSBOOST_TEST_PROGRAM_FILES", `C:\Program Files`)
	for _, tc := range []struct {
		name, rule string
		want       bool
	}{
		{"enabled inbound block with case-insensitive path", matching, true},
		{"expanded program path", strings.Replace(matching, `c:\program files`, `%MSBOOST_TEST_PROGRAM_FILES%`, 1), true},
		{"disabled", strings.Replace(matching, "Active=TRUE", "Active=FALSE", 1), false},
		{"outbound", strings.Replace(matching, "Dir=In", "Dir=Out", 1), false},
		{"allow", strings.Replace(matching, "Action=Block", "Action=Allow", 1), false},
		{"other executable with the same rule name", strings.Replace(matching, "启动器.EXE", "启动器-old.EXE", 1), false},
		{"specific port still blocks", matching + "LPort=12345|RA4=LocalSubnet|", true},
		{"no app filter", `v2.33|Action=Block|Active=TRUE|Dir=In|Name=MSBOOST|`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFirewallRule(tc.rule).blocksInbound(exe); got != tc.want {
				t.Errorf("blocksInbound() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFirewallRuleAllowsRelay(t *testing.T) {
	const valid = `v2.33|Action=Allow|Active=TRUE|Dir=In|App=C:\Program Files\MSBOOST\启动器.exe|Name=MSBOOST relay aabbccdd|`
	for _, tc := range []struct {
		name, rule string
		want       bool
	}{
		{"all profiles implicit", valid, true},
		{"all profiles listed", valid + "Profile=Domain|Profile=Public|Profile=Private|Protocol=256|", true},
		{"private only", valid + "Profile=Private|", false},
		{"public only", valid + "Profile=Public|", false},
		{"disabled", strings.Replace(valid, "Active=TRUE", "Active=FALSE", 1), false},
		{"outbound", strings.Replace(valid, "Dir=In", "Dir=Out", 1), false},
		{"block", strings.Replace(valid, "Action=Allow", "Action=Block", 1), false},
		{"TCP only", valid + "Protocol=6|", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFirewallRule(tc.rule).allowsRelay(); got != tc.want {
				t.Errorf("allowsRelay() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRelayFirewallRulesRetainOriginalStaleApps(t *testing.T) {
	const name = "MSBOOST relay aabbccdd"
	const exePath = `C:\Program Files\MSBOOST\启动器.exe`
	const envPath = `%MSBOOST_TEST_RULE_ROOT%\MSBOOST\启动器.exe`
	t.Setenv("MSBOOST_TEST_RULE_ROOT", `C:\Program Files`)

	var state relayFirewallRules
	for _, rule := range []firewallRule{
		{name: name, app: envPath, direction: "In", action: "Allow"},
		{name: name, app: envPath, direction: "Out", action: "Allow", enabled: true},
		{name: name, app: exePath, direction: "In", action: "Allow", enabled: true, restrictedProfiles: true, profiles: profilePrivate},
		{name: name, app: exePath, direction: "In", action: "Allow", enabled: true},
		{name: "Other name", app: exePath},
		{name: name, app: `%MSBOOST_TEST_RULE_ROOT%\MSBOOST\other.exe`},
	} {
		state.inspect(rule, name, exePath)
	}
	if want := []string{envPath, exePath}; !state.valid || !slices.Equal(state.staleApps, want) {
		t.Fatalf("relay state = %+v, want valid and stale App values %q", state, want)
	}
}

func TestRelayFirewallRuleScope(t *testing.T) {
	const name = "MSBOOST relay aabbccdd"
	const exe = "C:\\MSBOOST\\launcher.exe"
	const common = "v2.33|Active=TRUE|Name=" + name + "|App=" + exe + "|"
	var state relayFirewallRules
	for _, action := range []string{"Allow", "Block"} {
		state.inspect(parseFirewallRule(common+"Dir=Out|Action="+action+"|"), name, exe)
	}
	if state.valid || len(state.staleApps) != 0 {
		t.Fatalf("outbound rules selected for relay repair: %+v", state)
	}
	for _, filter := range []string{"LA4=10.0.0.1", "RA4=LocalSubnet", "LA6=::1", "RA6=LocalSubnet",
		"LPort=80", "RPort=443", "IF={1234}", "IFType=Wireless", "Svc=other"} {
		t.Run(filter, func(t *testing.T) {
			var scoped relayFirewallRules
			scoped.inspect(parseFirewallRule(common+"Dir=In|Action=Allow|"+filter+"|"), name, exe)
			if scoped.valid || !slices.Equal(scoped.staleApps, []string{exe}) {
				t.Fatalf("expected replacement of restricted rule: %+v", scoped)
			}
		})
	}
}

func TestFirewallCommandOutputEncoding(t *testing.T) {
	const want = "拒绝访问。"
	if got := decodeCommandOutput([]byte(want)); got != want {
		t.Errorf("UTF-8 command output = %q, want %q", got, want)
	}
	const gbk = "\xbe\xdc\xbe\xf8\xb7\xc3\xce\xca\xa1\xa3"
	if got, err := decodeCodePage([]byte(gbk), 936); err != nil || got != want {
		t.Errorf("CP936 command output = %q, %v, want %q", got, err, want)
	}
}

func TestParseRuleNames(t *testing.T) {
	out := "MSBOOST relay 2294d3a7\r\nMSBOOST relay 0badf00d\r\n\r\nWARNING: something else\r\n"
	got, rest := parseRuleNames(out, "MSBOOST relay ")
	if strings.Join(got, ",") != "MSBOOST relay 2294d3a7,MSBOOST relay 0badf00d" || rest != "WARNING: something else" {
		t.Fatalf("got %v, rest %q", got, rest)
	}
	if _, err := DeleteFirewallRulesWithPrefix("x' ; Remove-Item *"); err == nil {
		t.Fatal("a prefix that could break out of the PowerShell string must be refused")
	}
}

func TestAcquireInstance(t *testing.T) {
	name := "msboost-launcher-test-" + strings.ReplaceAll(t.Name(), "/", "-")
	release, err := AcquireInstance(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireInstance(name); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second acquire: %v, want ErrAlreadyRunning", err)
	}
	release()
	release2, err := AcquireInstance(name)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	release2()
}

func TestExitProgramsLeavesWindowlessProcesses(t *testing.T) {
	// A copy of ping.exe under a unique name, so nothing else is touched. It
	// has no window, so the exit command cannot reach it.
	name := "msboost-test-dummy-" + strconv.Itoa(os.Getpid()) + ".exe"
	path := filepath.Join(t.TempDir(), name)
	src, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "PING.EXE"))
	if err != nil {
		t.Skipf("ping.exe not available: %v", err)
	}
	if err := os.WriteFile(path, src, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, "-n", "30", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	exited, running, err := ExitPrograms([]string{strings.ToUpper(name)}, "ProxyBridge", ProxyBridgeExitCommand, 200*time.Millisecond)
	if err != nil || exited != 0 || running != 1 {
		t.Fatalf("exited %d, running %d, err %v", exited, running, err)
	}
	if exited, running, err := ExitPrograms([]string{"no-such-program.exe"}, "x", 1, time.Second); exited != 0 || running != 0 || err != nil {
		t.Fatalf("nothing to ask: %d, %d, %v", exited, running, err)
	}
}
