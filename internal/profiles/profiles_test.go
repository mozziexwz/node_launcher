package profiles

import (
	"slices"
	"strings"
	"testing"
)

func TestDefaultMapleStory(t *testing.T) {
	g := DefaultMapleStory()
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(g.Processes) != 30 {
		t.Fatalf("got %d processes, want the 30 entries reviewed for v1.0.2", len(g.Processes))
	}
	// Without ms-launcher.exe the Steam version's login window stays black.
	for _, p := range []string{"ms-launcher.exe", "DwarfAxe.exe", "MapleBrowser_WZ2.exe", mswWebHelper,
		"BlackXchg.aes", "grap-core64.aes", "grap-communicator64.aes", "grap-updater.aes", "NGService.exe"} {
		if !slices.Contains(g.Processes, p) {
			t.Errorf("%s missing from the list", p)
		}
	}
	for _, p := range []string{"Kaizen v92.exe", "Kaizenv92.exe", "Fantasia.exe", "cefhelper.exe"} {
		if slices.Contains(g.Processes, p) {
			t.Errorf("%s must not be listed by bare name", p)
		}
	}
	if !strings.Contains(mswWebHelper, `\`) {
		t.Errorf("%q must contain a path separator so the core matches the full path", mswWebHelper)
	}
	list := g.ProcessList()
	if strings.HasSuffix(list, ";") || !strings.Contains(list, "MapleLegends.exe;DreamMS.exe") {
		t.Fatalf("unexpected list %q", list)
	}
	if g.Protocol != ProtocolBoth || !g.SendDomainToProxy {
		t.Fatal("default must match the tested profile: BOTH and SendDomainToProxy")
	}
}

func TestDisplayGroupsCoverTheListExactlyOnce(t *testing.T) {
	var grouped []string
	for _, g := range DisplayGroups() {
		if g.Name == "" || len(g.Processes) == 0 {
			t.Fatalf("empty group %+v", g)
		}
		grouped = append(grouped, g.Processes...)
	}
	want := DefaultMapleStory().Processes
	if strings.Join(grouped, ";") != strings.Join(want, ";") {
		t.Fatalf("groups must list every process once, in order:\n%v\n%v", grouped, want)
	}
}

func TestIsOfficialProcess(t *testing.T) {
	for _, p := range []string{"MapleStory.exe", "maplestory.exe", "nexon_launcher.exe", "BlackCipher64.aes",
		"grap-core64.aes", "cefhelper.exe"} {
		if !IsOfficialProcess(p) {
			t.Errorf("%s should be an official game process", p)
		}
	}
	not := []string{"", "MapleLegends.exe", "maplelegends.exe", "MapleRoyals.exe", "mr.dll", "DreamMS.exe",
		"chrome.exe", "MapleStory"}
	for _, a := range Addons() {
		not = append(not, a.Processes...)
	}
	for _, p := range not {
		if IsOfficialProcess(p) {
			t.Errorf("%s is not an official game process", p)
		}
	}
}

func TestAddons(t *testing.T) {
	game := make(map[string]bool)
	for _, p := range DefaultMapleStory().Processes {
		game[strings.ToLower(p)] = true
	}
	ids := make(map[string]bool)
	for _, a := range Addons() {
		if a.ID == "" || ids[a.ID] {
			t.Fatalf("addon id %q empty or duplicated", a.ID)
		}
		ids[a.ID] = true
		if len(a.Processes) == 0 || a.Protocol != ProtocolBoth {
			t.Fatalf("addon %s: unexpected definition %+v", a.ID, a)
		}
		for _, p := range a.Processes {
			if err := ValidateProcessName(p); err != nil {
				t.Fatalf("addon %s: %v", a.ID, err)
			}
			if game[strings.ToLower(p)] {
				t.Fatalf("addon %s overlaps the game list with %s", a.ID, p)
			}
		}
	}
	if !ids["discord"] || !ids["steam"] {
		t.Fatal("Discord and Steam addons are required")
	}
}

func TestValidateProcessName(t *testing.T) {
	for _, ok := range []string{"MapleStory.exe", "Kaizen v92.exe", "Maple*.exe", "BlackCipher64.aes"} {
		if err := ValidateProcessName(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", " ", " a.exe", "a.exe;b.exe", "*", "**"} {
		if err := ValidateProcessName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The DNS takeover list is the node's 16 official domains, no more.
func TestDNSDomains(t *testing.T) {
	g := DefaultMapleStory()
	if len(g.DNSDomains) != 16 {
		t.Fatalf("got %d DNS domains, want the node's 16 official ones", len(g.DNSDomains))
	}
	for _, d := range g.DNSDomains {
		if err := ValidateDomainPattern(d); err != nil {
			t.Error(err)
		}
		if !strings.HasPrefix(d, "*.") {
			t.Errorf("%q should cover the domain and its subdomains", d)
		}
	}
	for _, want := range []string{"*.nexon.com", "*.nexon.io", "*.maplestory.com", "*.beanfun.com", "*.sdo.com"} {
		if !slices.Contains(g.DNSDomains, want) {
			t.Errorf("%s missing", want)
		}
	}
	for _, d := range GameDomains() {
		if !matchesAny(g.DNSDomains, d.Host) {
			t.Errorf("the check's domain %s is not taken over", d.Host)
		}
	}
	list := g.DNSDomainList()
	if strings.HasSuffix(list, ";") || !strings.HasPrefix(list, "*.nexon.com;*.nexon.net;") {
		t.Fatalf("unexpected list %q", list)
	}
}

func matchesAny(patterns []string, host string) bool {
	for _, p := range patterns {
		suffix := strings.TrimPrefix(p, "*.")
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func TestValidateDomainPattern(t *testing.T) {
	for _, ok := range []string{"nexon.com", "*.nexon.com", "x-csauth.ngs.nexon.com"} {
		if err := ValidateDomainPattern(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "*", "*.", "**", ".", "a.com;b.com", "a.com,b.com", "a .com", "nexon.com."} {
		if err := ValidateDomainPattern(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateTestTarget(t *testing.T) {
	g := DefaultMapleStory()
	for _, addr := range []string{"10.0.0.1", "127.0.0.1", "035.155.204.207", "::1", "example.com"} {
		g.TestAddress = addr
		if err := g.Validate(); err == nil {
			t.Errorf("test address %q accepted", addr)
		}
	}
}
