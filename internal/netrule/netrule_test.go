package netrule_test

import (
	"net/netip"
	"testing"

	"github.com/goccy/go-linux/internal/netrule"
	. "github.com/goccy/go-linux/net"
)

func compile(t *testing.T, allow []*AllowPolicy, deny []*DenyPolicy) *netrule.Access {
	t.Helper()
	a, err := netrule.CompilePolicies(allow, deny)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestZeroAccessDeniesEverything(t *testing.T) {
	a := compile(t, nil, nil)
	if !a.DeniesAll() || a.AllowsName("example.com") || a.AllowsAddr(nil, netip.MustParseAddrPort("93.184.216.34:443")) {
		t.Fatal("an Access without rules permits something")
	}
}

func TestNamePatterns(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "EXAMPLE.com.", true},
		{"example.com", "a.example.com", false},
		{"example.com", "notexample.com", false},
		{"*.example.com", "a.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "badexample.com", false},
		{"example.*", "example.org", true},
		{"example.*", "example.co.uk", false},
		{"example.*", "example.", false},
		{"*", "anything.at.all", true},
		{"203.0.113.7", "example.com", false},
	} {
		a := compile(t, []*AllowPolicy{Allow(tc.pattern)}, nil)
		if got := a.AllowsName(tc.name); got != tc.want {
			t.Errorf("Allow(%q).AllowsName(%q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

func TestAddressesFollowTheNamesTheyWereResolvedFor(t *testing.T) {
	a := compile(t, []*AllowPolicy{Allow("example.com").Port(443)}, nil)
	addr := netip.MustParseAddrPort("93.184.216.34:443")
	if !a.AllowsAddr([]string{"example.com"}, addr) {
		t.Error("the address an allowed name resolved to is refused")
	}
	if a.AllowsAddr(nil, addr) {
		t.Error("an address the guest got from no allowed name is permitted")
	}
	if a.AllowsAddr([]string{"other.test"}, addr) {
		t.Error("an address resolved for another name is permitted")
	}
	if a.AllowsAddr([]string{"example.com"}, netip.MustParseAddrPort("93.184.216.34:80")) {
		t.Error("a port outside the rule is permitted")
	}
}

func TestAddressRules(t *testing.T) {
	a := compile(t, []*AllowPolicy{Allow("203.0.113.0/24"), Allow("198.51.100.7").Port(53)}, nil)
	for addr, want := range map[string]bool{
		"203.0.113.9:80":   true,
		"203.0.114.9:80":   false,
		"198.51.100.7:53":  true,
		"198.51.100.7:443": false,
		"198.51.100.8:53":  false,
	} {
		if got := a.AllowsAddr(nil, netip.MustParseAddrPort(addr)); got != want {
			t.Errorf("AllowsAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestDenyWinsOverAllow(t *testing.T) {
	a := compile(t,
		[]*AllowPolicy{AllowAll()},
		[]*DenyPolicy{Deny("*.internal.test"), Deny("203.0.113.0/24"), Deny("mail.test").Port(25)})
	if a.AllowsName("db.internal.test") {
		t.Error("a denied name resolves")
	}
	if !a.AllowsName("mail.test") {
		t.Error("a name denied on one port only does not resolve")
	}
	for _, tc := range []struct {
		names []string
		addr  string
		want  bool
	}{
		{nil, "93.184.216.34:443", true},
		{nil, "203.0.113.5:443", false},
		{[]string{"db.internal.test"}, "93.184.216.34:443", false},
		{[]string{"mail.test"}, "93.184.216.34:25", false},
		{[]string{"mail.test"}, "93.184.216.34:587", true},
		// One address serves an allowed and a denied name: denied.
		{[]string{"ok.test", "x.internal.test"}, "93.184.216.34:443", false},
	} {
		if got := a.AllowsAddr(tc.names, netip.MustParseAddrPort(tc.addr)); got != tc.want {
			t.Errorf("AllowsAddr(%v, %s) = %v, want %v", tc.names, tc.addr, got, tc.want)
		}
	}
}

func TestPrivateAddressesNeedTheirOwnPermission(t *testing.T) {
	private := []string{"127.0.0.1:80", "10.1.2.3:80", "192.168.1.1:80", "172.16.0.1:80", "169.254.169.254:80", "100.64.0.1:80", "0.0.0.1:80", "224.0.0.1:80"}
	open := compile(t, []*AllowPolicy{AllowAll()}, nil)
	internal := compile(t, []*AllowPolicy{Allow("10.0.0.0/8").AllowPrivateIP()}, nil)
	for _, addr := range private {
		if open.AllowsAddr(nil, netip.MustParseAddrPort(addr)) {
			t.Errorf("AllowAll reaches %s without AllowPrivateIP", addr)
		}
	}
	// A name that resolves to a private address does not carry the
	// guest there either.
	rebound := compile(t, []*AllowPolicy{Allow("example.com")}, nil)
	if rebound.AllowsAddr([]string{"example.com"}, netip.MustParseAddrPort("127.0.0.1:80")) {
		t.Error("an allowed name resolved to loopback is reachable")
	}
	if !internal.AllowsAddr(nil, netip.MustParseAddrPort("10.1.2.3:80")) {
		t.Error("AllowPrivateIP does not permit its private prefix")
	}
	if internal.AllowsAddr(nil, netip.MustParseAddrPort("192.168.1.1:80")) {
		t.Error("AllowPrivateIP permits an address outside its rule")
	}
}

func TestRulesAreImmutable(t *testing.T) {
	base := Allow("example.com")
	narrowed := base.Port(443)
	a := compile(t, []*AllowPolicy{base}, nil)
	if !a.AllowsAddr([]string{"example.com"}, netip.MustParseAddrPort("93.184.216.34:80")) {
		t.Error("deriving a rule changed the rule it was derived from")
	}
	b := compile(t, []*AllowPolicy{narrowed.Port(8443)}, nil)
	if !b.AllowsAddr([]string{"example.com"}, netip.MustParseAddrPort("93.184.216.34:8443")) || !b.AllowsAddr([]string{"example.com"}, netip.MustParseAddrPort("93.184.216.34:443")) {
		t.Error("Port does not add to the ports of the rule")
	}
}

func TestCompileRejectsWhatIsNotARule(t *testing.T) {
	for name, allow := range map[string]*AllowPolicy{
		"empty host":      Allow(""),
		"inner wildcard":  Allow("a.*.example.com"),
		"partial label":   Allow("*ample.com"),
		"port 0":          Allow("example.com").Port(0),
		"port too large":  Allow("example.com").Port(70000),
		"nil rule":        nil,
		"only a wildcard": Allow("*.*"),
	} {
		if _, err := netrule.CompilePolicies([]*AllowPolicy{allow}, []*DenyPolicy(nil)); err == nil {
			t.Errorf("%s: Compile succeeded", name)
		}
	}
}

// What no rule decides is netrule.Unmatched, for the machine's Permit to
// decide; a deny rule's netrule.Denied is final.
func TestVerdicts(t *testing.T) {
	a := compile(t,
		[]*AllowPolicy{Allow("allowed.test"), Allow("*.corp.test")},
		[]*DenyPolicy{Deny("blocked.test"), Deny("allowed.test").Port(25)})
	for _, tc := range []struct {
		name string
		want netrule.Verdict
	}{
		{"allowed.test", netrule.Allowed},
		{"blocked.test", netrule.Denied},
		{"other.test", netrule.Unmatched},
	} {
		if got := a.NameVerdict(tc.name); got != tc.want {
			t.Errorf("NameVerdict(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
	public := netip.MustParseAddrPort("93.184.216.34:443")
	private := netip.MustParseAddrPort("10.0.0.5:443")
	for _, tc := range []struct {
		names []string
		addr  netip.AddrPort
		want  netrule.Verdict
	}{
		{[]string{"allowed.test"}, public, netrule.Allowed},
		{[]string{"allowed.test"}, netip.AddrPortFrom(public.Addr(), 25), netrule.Denied},
		{[]string{"blocked.test"}, public, netrule.Denied},
		{nil, public, netrule.Unmatched},
		// An allow rule's pattern matches, but a private address needs
		// AllowPrivateIP: the rules do not decide it.
		{[]string{"db.corp.test"}, private, netrule.Unmatched},
	} {
		if got := a.AddrVerdict(tc.names, tc.addr); got != tc.want {
			t.Errorf("AddrVerdict(%v, %v) = %v, want %v", tc.names, tc.addr, got, tc.want)
		}
	}
}
