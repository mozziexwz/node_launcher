// Package profiles holds game profiles: which processes to accelerate, over
// which protocols, and which game endpoint the full-path probe targets.
package profiles

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
)

// Protocol selects which traffic of the matched processes is proxied.
type Protocol string

const (
	ProtocolTCP  Protocol = "TCP"
	ProtocolUDP  Protocol = "UDP"
	ProtocolBoth Protocol = "BOTH"
)

// Game describes one accelerated game.
type Game struct {
	Name      string
	Processes []string // image names; wildcards allowed; matched case-insensitively
	Protocol  Protocol
	// SendDomainToProxy lets the node resolve host names it learns from the
	// game's own DNS lookups (socks5h semantics).
	SendDomainToProxy bool
	TestAddress       string // full-path probe target, canonical public IPv4
	TestPort          int
	// DNSDomains are the domain patterns whose DNS lookups the launcher
	// answers itself while accelerating, with real addresses, so a soft
	// router's Fake-IP never reaches the game ("*.x" also matches x).
	DNSDomains []string
}

// DefaultMapleStory is the process list. It began as the user's ProxyBridge
// profile that passed real MapleStory testing on 2026-10-12 (login, channels,
// channel changes, anti-cheat quiet), kept verbatim including mr.dll.
//
// v1.0.2 follows the list the user reviewed: groups reordered, Kaizen and
// Fantasia dropped, and nine processes added from the Steam and Nexon installs:
//   - ms-launcher.exe (mslauncher folder) is the Steam version's Electron
//     launcher. It shows the Nexon login window, and its helper processes share
//     its name. Unlisted, that window stayed black: it connected directly
//     instead of through the node.
//   - MapleBrowser_WZ2.exe, DwarfAxe.exe (NxOverlay) and MapleStory Worlds'
//     cefhelper.exe load web pages, which connect from these helpers rather
//     than from the game.
//   - BlackXchg.aes is a BlackCipher process that connects on its own.
//   - grap-*.aes and NGService.exe are NGS-X, the anti-cheat of MapleStory
//     Classic World and MapleStory Worlds.
//
// BlackCall64.aes, NGClient64.aes, grap-communicator64.aes and mr.dll are DLLs
// loaded into other processes, so they never match; they stay, being harmless.
func DefaultMapleStory() Game {
	return Game{
		Name: "MapleStory",
		Processes: []string{
			"MapleStory.exe",
			"MapleBrowser_WZ2.exe", "msw.exe", "ms-launcher.exe",
			"nexon_launcher.exe", "nexon_client.exe", "nexon_runtime.exe", "nxsteam.exe", "NexonPlug.exe",
			"NGM.exe", "NGM64.exe", "NMService.exe", "SIG.exe", "DwarfAxe.exe", mswWebHelper,
			"NGService.exe", "NGClient64.aes", "NGCLIENT.AES",
			"grap-core64.aes", "grap-communicator64.aes", "grap-updater.aes",
			"BlackCipher64.aes", "BlackCall64.aes", "BlackXchg.aes",
			"UnityCrashHandler64.exe", "CrashReportClient.exe",
			"MapleRoyals.exe", "mr.dll", "MapleLegends.exe", "DreamMS.exe", // privateClients
		},
		Protocol:          ProtocolBoth,
		SendDomainToProxy: true,
		TestAddress:       "35.155.204.207",
		TestPort:          8585,
		DNSDomains:        officialDNSDomains(),
	}
}

// officialDNSDomains are the Nexon and official MapleStory domains of every
// region, the same 16 the node's own rules list (mozziexwz/node,
// installers/node/msboost.sh), and no private servers. Nexon's anti-cheat
// closes the game when one of them resolves to a Fake-IP.
func officialDNSDomains() []string {
	return []string{
		// Nexon and its own services: GMS, KMS, JMS, M, MapleStory Worlds
		"*.nexon.com", "*.nexon.net", "*.nexon.io", "*.nexon.co.jp", "*.nexon.co.kr",
		"*.nexoncdn.co.kr", "*.nexongames.co.kr", "*.nexonstatic.com", "*.maplestory.com",
		// Other regions: SEA, Taiwan, China
		"*.maplesea.com", "*.asiasoftsea.com", "*.playpark.com", "*.playpark.net",
		"*.beanfun.com", "*.gamania.com", "*.sdo.com",
	}
}

// ProcessList joins the processes into ProxyBridge's semicolon-separated form.
func (g Game) ProcessList() string {
	return strings.Join(g.Processes, ";")
}

// DNSDomainList joins DNSDomains into ProxyBridge's semicolon-separated form.
func (g Game) DNSDomainList() string {
	return strings.Join(g.DNSDomains, ";")
}

// Group is a labelled slice of the game's processes, for display only.
type Group struct {
	Name      string
	Processes []string
}

// DisplayGroups splits DefaultMapleStory's processes into labelled groups.
// Together the groups list every process exactly once.
func DisplayGroups() []Group {
	return []Group{
		{Name: "MapleStory", Processes: []string{"MapleStory.exe"}},
		{Name: "Nexon 登录器与组件", Processes: []string{"MapleBrowser_WZ2.exe", "msw.exe", "ms-launcher.exe",
			"nexon_launcher.exe", "nexon_client.exe", "nexon_runtime.exe", "nxsteam.exe", "NexonPlug.exe",
			"NGM.exe", "NGM64.exe", "NMService.exe", "SIG.exe", "DwarfAxe.exe", mswWebHelper}},
		{Name: "反作弊", Processes: []string{"NGService.exe", "NGClient64.aes", "NGCLIENT.AES",
			"grap-core64.aes", "grap-communicator64.aes", "grap-updater.aes",
			"BlackCipher64.aes", "BlackCall64.aes", "BlackXchg.aes"}},
		{Name: "崩溃上报", Processes: []string{"UnityCrashHandler64.exe", "CrashReportClient.exe"}},
		{Name: "其他客户端", Processes: slices.Clone(privateClients)},
	}
}

// privateClients are the private servers' clients in DefaultMapleStory. Their
// domains are not taken over (officialDNSDomains), and Nexon's anti-cheat
// does not watch them.
var privateClients = []string{"MapleRoyals.exe", "mr.dll", "MapleLegends.exe", "DreamMS.exe"}

// IsOfficialProcess reports whether image, an image name such as
// "MapleStory.exe", is one of the official game's processes, the ones Nexon's
// anti-cheat watches: in DefaultMapleStory but not a private server's client.
// Being derived from the game's list, a process added there counts at once;
// addons (Discord, Steam) are not in it, so they never do. A path pattern is
// compared by its file name. Case is ignored.
func IsOfficialProcess(image string) bool {
	if image == "" || slices.ContainsFunc(privateClients, func(p string) bool { return strings.EqualFold(p, image) }) {
		return false
	}
	for _, p := range DefaultMapleStory().Processes {
		if i := strings.LastIndexAny(p, `\/`); i >= 0 {
			p = p[i+1:]
		}
		if strings.EqualFold(p, image) {
			return true
		}
	}
	return false
}

// mswWebHelper is MapleStory Worlds' web view helper. Other apps use the name
// cefhelper.exe too, so it is matched by path: the core compares a pattern
// containing a backslash with the full image path, and RunningMatches skips
// wildcard patterns, so it never counts as a running game either.
const mswWebHelper = `*\ToyWebView\cefhelper.exe`

// Addon is an optional app accelerated alongside the game. Like the game's,
// its process list is fixed: users can only switch an addon on or off.
type Addon struct {
	ID        string
	Name      string
	Processes []string
	Protocol  Protocol
	Note      string // shown next to the switch
}

// ProcessList joins the processes into ProxyBridge's semicolon-separated form.
func (a Addon) ProcessList() string {
	return strings.Join(a.Processes, ";")
}

// Addons lists the optional accelerations. All are off by default.
func Addons() []Addon {
	return []Addon{
		{
			ID:        "discord",
			Name:      "Discord",
			Processes: []string{"Discord.exe", "DiscordPTB.exe", "DiscordCanary.exe"},
			Protocol:  ProtocolBoth,
			Note:      "语音使用 UDP，一并加速",
		},
		{
			ID:        "steam",
			Name:      "Steam",
			Processes: []string{"steam.exe", "steamwebhelper.exe"},
			Protocol:  ProtocolBoth,
			Note:      "Steam 下载也会经过节点，会消耗节点流量",
		},
	}
}

// Domain is a host name the game looks up through this computer's own DNS.
type Domain struct {
	Host    string
	Purpose string // what stops working when it cannot be resolved
}

// GameDomains are the Nexon hosts that the network check and the support
// bundle resolve. The redirector carries the game's connections, not its
// lookups: when this computer's DNS cannot resolve these names, the game never
// connects at all, and acceleration cannot help. On 2026-10-26 a router
// stopped resolving foreign names; the anti-cheat lost x-csauth and dropped
// the game, and the next login failed on us-sso.
func GameDomains() []Domain {
	return []Domain{
		{Host: "us-sso.nexon.io", Purpose: "游戏登录"},
		{Host: "x-csauth.ngs.nexon.com", Purpose: "反作弊"},
		{Host: "ccu-edge.nexon.io", Purpose: "登录器在线状态"},
		{Host: "config.na.nexon.com", Purpose: "游戏配置"},
	}
}

// Validate checks the profile before it is handed to the redirector.
func (g Game) Validate() error {
	if len(g.Processes) == 0 {
		return errors.New("至少需要一个加速进程")
	}
	for _, p := range g.Processes {
		if err := ValidateProcessName(p); err != nil {
			return err
		}
	}
	switch g.Protocol {
	case ProtocolTCP, ProtocolUDP, ProtocolBoth:
	default:
		return fmt.Errorf("未知协议：%q", g.Protocol)
	}
	ip := net.ParseIP(g.TestAddress)
	if ip == nil || ip.To4() == nil || ip.To4().String() != g.TestAddress || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return fmt.Errorf("测速目标必须是规范的公网 IPv4：%q", g.TestAddress)
	}
	if g.TestPort < 1 || g.TestPort > 65535 {
		return fmt.Errorf("测速端口无效：%d", g.TestPort)
	}
	for _, d := range g.DNSDomains {
		if err := ValidateDomainPattern(d); err != nil {
			return err
		}
	}
	return nil
}

// ValidateProcessName rejects entries that would change the meaning of the
// semicolon-separated list or match everything.
func ValidateProcessName(name string) error {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "":
		return errors.New("进程名不能为空")
	case trimmed != name:
		return fmt.Errorf("进程名首尾不能有空格：%q", name)
	case strings.ContainsAny(name, ";\x00"):
		return fmt.Errorf("进程名不能包含分号：%q", name)
	case strings.Trim(name, "*") == "":
		return fmt.Errorf("进程名不能只有通配符：%q", name)
	}
	return nil
}

// ValidateDomainPattern checks one DNS takeover pattern: a name such as
// "nexon.com" or "*.nexon.com". A pattern that is only wildcards and dots
// would take over every lookup.
func ValidateDomainPattern(pattern string) error {
	switch {
	case pattern == "":
		return errors.New("域名不能为空")
	case strings.ContainsAny(pattern, "; ,\t\r\n\x00"):
		return fmt.Errorf("域名不能包含分号、逗号或空白：%q", pattern)
	case strings.Trim(pattern, "*.") == "":
		return fmt.Errorf("域名不能只有通配符：%q", pattern)
	case strings.HasSuffix(pattern, "."):
		return fmt.Errorf("域名不能以点结尾：%q", pattern)
	}
	return nil
}
