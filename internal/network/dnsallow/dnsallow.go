// Package dnsallow is a DNS forwarder that resolves only allowed names, and
// reports every IPv4 address it handed out so a firewall can admit traffic to
// exactly those addresses.
//
// A sandbox whose key has an egress allowlist gets one of these on its
// gateway address, and its firewall drops everything else: a name that is
// not allowed gets NXDOMAIN, and an address the guest did not get from this
// resolver is unreachable, so hard-coded IPs and other resolvers do not get
// around it.
package dnsallow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Rules is an allowlist of names: "example.com" matches that name only,
// "*.example.com" matches every name under it (not example.com itself).
type Rules struct {
	exact  map[string]bool
	suffix []string
}

// ParseRules validates and normalizes allowlist entries.
func ParseRules(entries []string) (Rules, error) {
	r := Rules{exact: map[string]bool{}}
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(e), "."))
		wild := strings.HasPrefix(e, "*.")
		name := strings.TrimPrefix(e, "*.")
		if !validName(name) {
			return Rules{}, fmt.Errorf("dnsallow: invalid name %q", e)
		}
		if wild {
			r.suffix = append(r.suffix, "."+name)
		} else {
			r.exact[name] = true
		}
	}
	return r, nil
}

func validName(n string) bool {
	if n == "" || len(n) > 253 || !strings.Contains(n, ".") {
		return false
	}
	for _, label := range strings.Split(n, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// Allows reports whether a name may be resolved.
func (r Rules) Allows(name string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if r.exact[name] {
		return true
	}
	for _, s := range r.suffix {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// Empty reports whether nothing is allowed.
func (r Rules) Empty() bool { return len(r.exact) == 0 && len(r.suffix) == 0 }

// Allow is called with each address the resolver handed out and how long the
// guest may cache it. It must return before the answer is sent, so the
// firewall admits the address before the guest can use it.
type Allow func(addr netip.Addr, ttl time.Duration) error

// Resolver answers queries for allowed names by asking an upstream server.
type Resolver struct {
	Rules    Rules
	Upstream []string // host:port
	Allow    Allow
	// MinTTL and MaxTTL bound how long an answered address stays allowed.
	MinTTL, MaxTTL time.Duration
	Logger         *slog.Logger
	// Exchange sends a query upstream; nil uses UDP. For tests.
	Exchange func(ctx context.Context, server string, query []byte) ([]byte, error)
}

// Serve answers queries on pc until ctx ends.
func (r *Resolver) Serve(ctx context.Context, pc net.PacketConn) error {
	go func() {
		<-ctx.Done()
		_ = pc.Close()
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		query := append([]byte(nil), buf[:n]...)
		wg.Go(func() {
			if resp := r.Handle(ctx, query); resp != nil {
				_, _ = pc.WriteTo(resp, from)
			}
		})
	}
}

// Handle answers one query message, or returns nil to drop it.
func (r *Resolver) Handle(ctx context.Context, query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response {
		return nil
	}
	q, err := p.Question()
	if err != nil {
		return nil
	}
	name := q.Name.String()
	switch {
	case h.OpCode != 0 || q.Class != dnsmessage.ClassINET:
		return reply(h, q, dnsmessage.RCodeNotImplemented)
	case !r.Rules.Allows(name):
		r.log().Info("dns: refused", "name", name)
		return reply(h, q, dnsmessage.RCodeNameError)
	case q.Type == dnsmessage.TypeAAAA:
		// IPv6 is not routed out of sandboxes: an empty answer makes clients
		// fall back to IPv4 at once.
		return reply(h, q, dnsmessage.RCodeSuccess)
	}
	resp, err := r.forward(ctx, query)
	if err != nil {
		r.log().Warn("dns: upstream failed", "name", name, "err", err)
		return reply(h, q, dnsmessage.RCodeServerFailure)
	}
	return r.admit(resp, h, q)
}

// admit lets the firewall through to every A record in an upstream answer
// before passing the answer on. An answer that cannot be parsed, or whose
// addresses cannot be admitted, becomes SERVFAIL.
func (r *Resolver) admit(resp []byte, h dnsmessage.Header, q dnsmessage.Question) []byte {
	var p dnsmessage.Parser
	rh, err := p.Start(resp)
	if err != nil || rh.ID != h.ID {
		return reply(h, q, dnsmessage.RCodeServerFailure)
	}
	if err := p.SkipAllQuestions(); err != nil {
		return reply(h, q, dnsmessage.RCodeServerFailure)
	}
	for {
		ah, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return reply(h, q, dnsmessage.RCodeServerFailure)
		}
		if ah.Type != dnsmessage.TypeA {
			if err := p.SkipAnswer(); err != nil {
				return reply(h, q, dnsmessage.RCodeServerFailure)
			}
			continue
		}
		a, err := p.AResource()
		if err != nil {
			return reply(h, q, dnsmessage.RCodeServerFailure)
		}
		ttl := min(max(time.Duration(ah.TTL)*time.Second, r.MinTTL), r.MaxTTL)
		if err := r.Allow(netip.AddrFrom4(a.A), ttl); err != nil {
			r.log().Error("dns: admitting address", "addr", netip.AddrFrom4(a.A), "err", err)
			return reply(h, q, dnsmessage.RCodeServerFailure)
		}
	}
	return resp
}

func (r *Resolver) log() *slog.Logger {
	if r.Logger == nil {
		return slog.Default()
	}
	return r.Logger
}

func (r *Resolver) forward(ctx context.Context, query []byte) ([]byte, error) {
	exchange := r.Exchange
	if exchange == nil {
		exchange = udpExchange
	}
	var errs []error
	for _, server := range r.Upstream {
		resp, err := exchange(ctx, server, query)
		if err == nil {
			return resp, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func udpExchange(ctx context.Context, server string, query []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	if _, err := c.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// reply builds an answerless response with the given code.
func reply(h dnsmessage.Header, q dnsmessage.Question, rcode dnsmessage.RCode) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: rcode,
	})
	if b.StartQuestions() != nil || b.Question(q) != nil {
		return nil
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}
