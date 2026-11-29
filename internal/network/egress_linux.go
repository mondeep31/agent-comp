package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/mondeep31/agent-comp/internal/network/dnsallow"
	"github.com/mondeep31/agent-comp/internal/storage"
)

// Egress bounds for addresses a restricted sandbox's resolver admits.
const (
	minAllowTTL = 30 * time.Second
	maxAllowTTL = time.Hour
)

// resolvers runs the DNS resolver of every restricted sandbox.
type resolvers struct {
	mu   sync.Mutex
	byID map[string]context.CancelFunc
}

// policyFile is where a VM's allowlist is kept, so a restarted helper can
// restart its resolver without asking acd.
func (p *Provider) policyFile(id string) string {
	if p.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(p.cfg.StateDir, "egress-"+id+".json")
}

// Restrict limits a VM's egress to the given names: its namespace firewall
// admits only addresses its own resolver handed out. Call it right after
// Attach, before the VM starts. An empty list leaves egress open.
func (p *Provider) Restrict(ctx context.Context, id string, allow []string) error {
	if len(allow) == 0 {
		return nil
	}
	rules, err := dnsallow.ParseRules(allow)
	if err != nil {
		return err
	}
	l, ok := p.alloc.get(id)
	if !ok {
		return fmt.Errorf("network: %s has no attachment", id)
	}
	if err := run(ctx, "delete table inet sandbox\n"+nsRules(l, p.cfg.DenyCIDRs, true), "nsenter", "--net="+l.nsPath(), "--", "nft", "-f", "-"); err != nil {
		return fmt.Errorf("network: restricting %s: %w", id, err)
	}
	if path := p.policyFile(id); path != "" {
		data, _ := json.Marshal(allow)
		if err := storage.WriteFileAtomic(path, data, 0o600); err != nil {
			return err
		}
	}
	return p.startResolver(ctx, id, l, rules)
}

// restoreResolver restarts the resolver of an adopted VM, if it had one.
func (p *Provider) restoreResolver(ctx context.Context, id string) {
	path := p.policyFile(id)
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var allow []string
	if err := json.Unmarshal(data, &allow); err != nil {
		p.log.Error("restoring egress resolver", "id", id, "err", err)
		return
	}
	rules, err := dnsallow.ParseRules(allow)
	l, ok := p.alloc.get(id)
	if err != nil || !ok {
		p.log.Error("restoring egress resolver", "id", id, "err", err)
		return
	}
	if err := p.startResolver(ctx, id, l, rules); err != nil {
		p.log.Error("restoring egress resolver", "id", id, "err", err)
	}
}

// startResolver listens on the gateway address inside the VM's namespace and
// answers its DNS from upstream for allowed names only. The socket is bound
// inside the namespace; serving it needs no further namespace switching.
func (p *Provider) startResolver(ctx context.Context, id string, l lease, rules dnsallow.Rules) error {
	var pc net.PacketConn
	if err := inNetns(l.nsPath(), func() error {
		var err error
		var lc net.ListenConfig
		pc, err = lc.ListenPacket(ctx, "udp4", net.JoinHostPort(GatewayIP, strconv.Itoa(ResolverPort)))
		return err
	}); err != nil {
		return fmt.Errorf("network: resolver for %s: %w", id, err)
	}
	upstream := make([]string, 0, len(p.cfg.Nameservers))
	for _, ns := range p.cfg.Nameservers {
		upstream = append(upstream, net.JoinHostPort(ns, "53"))
	}
	// The resolver lives as long as the VM, not the request that made it:
	// everything below uses this context, never the request's.
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// Upstream queries leave from this process's (the host's) namespace, so
	// the sandbox's firewall does not apply to them.
	ns := l.nsPath()
	r := &dnsallow.Resolver{
		Rules: rules, Upstream: upstream, MinTTL: minAllowTTL, MaxTTL: maxAllowTTL,
		Logger: p.log.With("sandbox", id),
		Allow: func(addr netip.Addr, ttl time.Duration) error {
			rule := fmt.Sprintf("add element inet sandbox allow4 { %s timeout %ds }\n", addr, int(ttl.Seconds()))
			return run(rctx, rule, "nsenter", "--net="+ns, "--", "nft", "-f", "-")
		},
	}
	p.res.mu.Lock()
	if old := p.res.byID[id]; old != nil {
		old()
	}
	p.res.byID[id] = cancel
	p.res.mu.Unlock()
	go func() {
		if err := r.Serve(rctx, pc); err != nil {
			p.log.Error("egress resolver stopped", "id", id, "err", err)
		}
	}()
	p.log.Info("egress restricted", "id", id)
	return nil
}

// stopResolver ends a VM's resolver and forgets its policy.
func (p *Provider) stopResolver(id string) {
	p.res.mu.Lock()
	if cancel := p.res.byID[id]; cancel != nil {
		cancel()
		delete(p.res.byID, id)
	}
	p.res.mu.Unlock()
	if path := p.policyFile(id); path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			p.log.Warn("removing egress policy", "id", id, "err", err)
		}
	}
}
