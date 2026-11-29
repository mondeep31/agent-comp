package dnsallow

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestRules(t *testing.T) {
	r, err := ParseRules([]string{"PyPI.org", "*.github.com", "files.pythonhosted.org."})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"pypi.org":               true,
		"pypi.org.":              true,
		"www.pypi.org":           false,
		"api.github.com":         true,
		"a.b.github.com.":        true,
		"github.com":             false,
		"evilgithub.com":         false,
		"files.pythonhosted.org": true,
		"example.com":            false,
	} {
		if got := r.Allows(name); got != want {
			t.Errorf("Allows(%q) = %v, want %v", name, got, want)
		}
	}
	for _, bad := range []string{"", "*", "*.com.", "com", "a..b", "bad name.com", "-a.com", "x_y.com"} {
		if _, err := ParseRules([]string{bad}); err == nil {
			t.Errorf("ParseRules(%q) accepted", bad)
		}
	}
}

func query(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 4242, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	out, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// upstream answers any A query with two addresses (TTL 30 s and 1 s) and a
// CNAME, as a real resolver might.
func upstream(t *testing.T) func(context.Context, string, []byte) ([]byte, error) {
	return func(_ context.Context, _ string, q []byte) ([]byte, error) {
		var p dnsmessage.Parser
		h, err := p.Start(q)
		if err != nil {
			return nil, err
		}
		qq, err := p.Question()
		if err != nil {
			return nil, err
		}
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true})
		_ = b.StartQuestions()
		_ = b.Question(qq)
		_ = b.StartAnswers()
		_ = b.CNAMEResource(dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 30},
			dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("cdn.example.net.")})
		_ = b.AResource(dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 30},
			dnsmessage.AResource{A: [4]byte{151, 101, 0, 223}})
		_ = b.AResource(dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 1},
			dnsmessage.AResource{A: [4]byte{151, 101, 64, 223}})
		return b.Finish()
	}
}

func rcode(t *testing.T, resp []byte) dnsmessage.RCode {
	t.Helper()
	var p dnsmessage.Parser
	h, err := p.Start(resp)
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != 4242 || !h.Response {
		t.Fatalf("header = %+v", h)
	}
	return h.RCode
}

func TestResolverAdmitsAnsweredAddressesOnly(t *testing.T) {
	rules, _ := ParseRules([]string{"pypi.org"})
	admitted := map[netip.Addr]time.Duration{}
	r := &Resolver{
		Rules: rules, Upstream: []string{"up:53"}, MinTTL: 10 * time.Second, MaxTTL: time.Hour,
		Exchange: upstream(t),
		Allow:    func(a netip.Addr, ttl time.Duration) error { admitted[a] = ttl; return nil },
	}
	ctx := t.Context()

	resp := r.Handle(ctx, query(t, "pypi.org.", dnsmessage.TypeA))
	if rcode(t, resp) != dnsmessage.RCodeSuccess {
		t.Fatal("allowed name refused")
	}
	want := map[netip.Addr]time.Duration{
		netip.MustParseAddr("151.101.0.223"):  30 * time.Second,
		netip.MustParseAddr("151.101.64.223"): 10 * time.Second, // raised to MinTTL
	}
	if len(admitted) != 2 || admitted[netip.MustParseAddr("151.101.0.223")] != want[netip.MustParseAddr("151.101.0.223")] ||
		admitted[netip.MustParseAddr("151.101.64.223")] != want[netip.MustParseAddr("151.101.64.223")] {
		t.Fatalf("admitted = %v, want %v", admitted, want)
	}

	clear(admitted)
	if rcode(t, r.Handle(ctx, query(t, "evil.example.", dnsmessage.TypeA))) != dnsmessage.RCodeNameError {
		t.Fatal("other name not refused")
	}
	if rcode(t, r.Handle(ctx, query(t, "pypi.org.", dnsmessage.TypeAAAA))) != dnsmessage.RCodeSuccess {
		t.Fatal("AAAA for an allowed name should get an empty answer")
	}
	if len(admitted) != 0 {
		t.Fatalf("refused or AAAA queries admitted %v", admitted)
	}
}

func TestResolverFailsClosed(t *testing.T) {
	rules, _ := ParseRules([]string{"pypi.org"})
	r := &Resolver{
		Rules: rules, Upstream: []string{"up:53"}, MaxTTL: time.Hour, Exchange: upstream(t),
		Allow: func(netip.Addr, time.Duration) error { return errors.New("nft failed") },
	}
	// If the firewall cannot admit the address, the guest must not get it.
	if rcode(t, r.Handle(t.Context(), query(t, "pypi.org.", dnsmessage.TypeA))) != dnsmessage.RCodeServerFailure {
		t.Fatal("answer passed on although the address was not admitted")
	}
	r.Exchange = func(context.Context, string, []byte) ([]byte, error) { return nil, errors.New("down") }
	if rcode(t, r.Handle(t.Context(), query(t, "pypi.org.", dnsmessage.TypeA))) != dnsmessage.RCodeServerFailure {
		t.Fatal("upstream failure not reported")
	}
	if r.Handle(t.Context(), []byte("garbage")) != nil {
		t.Fatal("garbage answered")
	}
}
