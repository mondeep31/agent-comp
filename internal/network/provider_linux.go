package network

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Provider implements vmm.NetworkProvider with network namespaces, veth pairs
// and nftables. It must run as root.
type Provider struct {
	cfg   Config
	alloc *allocator
	log   *slog.Logger
	res   resolvers
}

var _ vmm.NetworkProvider = (*Provider)(nil)

// New installs the host ruleset, enables forwarding and removes namespaces
// left behind by a previous run, except those of the VMs in keep (VM id to
// the pid of the VMM inside the namespace), which a previous process left
// running and are being adopted: their namespaces and leases are taken over.
func New(ctx context.Context, cfg Config, log *slog.Logger, keep ...vmm.Adoptable) (*Provider, error) {
	if log == nil {
		log = slog.Default()
	}
	alloc, err := newAllocator(cfg.Instance, cfg.CIDR)
	if err != nil {
		return nil, err
	}
	if cfg.Uplink == "" {
		if cfg.Uplink, err = defaultUplink(ctx); err != nil {
			return nil, err
		}
	}
	p := &Provider{cfg: cfg, alloc: alloc, log: log.With("component", "network"), res: resolvers{byID: map[string]context.CancelFunc{}}}
	if cfg.StateDir != "" {
		if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
			return nil, err
		}
	}
	kept := map[string]bool{}
	for _, a := range keep {
		if err := p.adopt(ctx, a); err != nil {
			p.log.Warn("not keeping network of leftover vm", "id", a.ID, "err", err)
			continue
		}
		kept[a.ID] = true
		p.restoreResolver(ctx, a.ID)
	}
	p.cleanupStale(ctx, kept)
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o600); err != nil {
		return nil, fmt.Errorf("network: enabling ip_forward: %w", err)
	}
	if err := run(ctx, hostRules(cfg.Instance, cfg.CIDR, cfg.Uplink), "nft", "-f", "-"); err != nil {
		return nil, fmt.Errorf("network: installing host rules: %w", err)
	}
	p.log.Info("network ready", "instance", cfg.Instance, "cidr", cfg.CIDR.String(), "uplink", cfg.Uplink)
	return p, nil
}

func (p *Provider) KernelArgs() string { return p.cfg.KernelArgs() }

// Attach creates the namespace, veth pair and tap for one VM.
func (p *Provider) Attach(ctx context.Context, id string) (_ *vmm.Network, err error) {
	l, err := p.alloc.allocate(id)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = p.Detach(context.WithoutCancel(ctx), id)
		}
	}()

	host := strings.Join([]string{
		"netns add " + l.ns,
		fmt.Sprintf("link add %s type veth peer name %s netns %s", l.hostIf, l.nsIf, l.ns),
		fmt.Sprintf("addr add %s/30 dev %s", l.hostIP, l.hostIf),
		fmt.Sprintf("link set %s up", l.hostIf),
	}, "\n") + "\n"
	if err := run(ctx, host, "ip", "-batch", "-"); err != nil {
		return nil, fmt.Errorf("network: host side of %s: %w", id, err)
	}
	inside := strings.Join([]string{
		"link set lo up",
		"tuntap add dev " + TapName + " mode tap",
		"link set " + TapName + " address " + GatewayMAC,
		"addr add " + GatewayIP + "/30 dev " + TapName,
		"link set " + TapName + " up",
		fmt.Sprintf("addr add %s/30 dev %s", l.nsIP, l.nsIf),
		fmt.Sprintf("link set %s up", l.nsIf),
		fmt.Sprintf("route add default via %s", l.hostIP),
	}, "\n") + "\n"
	if err := run(ctx, inside, "ip", "-n", l.ns, "-batch", "-"); err != nil {
		return nil, fmt.Errorf("network: namespace side of %s: %w", id, err)
	}
	if err := inNetns(l.nsPath(), func() error {
		for path, v := range map[string]string{
			"/proc/sys/net/ipv4/ip_forward":                "1",
			"/proc/sys/net/ipv6/conf/all/disable_ipv6":     "1",
			"/proc/sys/net/ipv6/conf/default/disable_ipv6": "1",
		} {
			if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("network: sysctls for %s: %w", id, err)
	}
	if err := run(ctx, nsRules(l, p.cfg.DenyCIDRs, false), "nsenter", "--net="+l.nsPath(), "--", "nft", "-f", "-"); err != nil {
		return nil, fmt.Errorf("network: rules for %s: %w", id, err)
	}
	return &vmm.Network{
		NetNSPath:     l.nsPath(),
		TapName:       TapName,
		GuestMAC:      GuestMAC,
		BandwidthMbps: p.cfg.BandwidthMbps,
	}, nil
}

// Detach deletes the namespace, which takes the veth pair and tap with it.
func (p *Provider) Detach(ctx context.Context, id string) error {
	p.stopResolver(id)
	l, ok := p.alloc.get(id)
	if !ok {
		return nil
	}
	err := run(ctx, "", "ip", "netns", "del", l.ns)
	if err != nil && !strings.Contains(err.Error(), "No such file") {
		return fmt.Errorf("network: deleting %s: %w", l.ns, err)
	}
	// The host veth normally disappears with its peer; remove it if it lingers.
	_ = run(ctx, "", "ip", "link", "del", l.hostIf)
	p.alloc.release(id)
	return nil
}

// Attached returns the attachment of a VM whose lease was taken over.
func (p *Provider) Attached(id string) (*vmm.Network, bool) {
	l, ok := p.alloc.get(id)
	if !ok {
		return nil, false
	}
	return &vmm.Network{NetNSPath: l.nsPath(), TapName: TapName, GuestMAC: GuestMAC, BandwidthMbps: p.cfg.BandwidthMbps}, true
}

// adopt takes over the namespace of a VM left running by a previous process.
// The namespace stays alive while the VMM is in it, but the bind mount that
// names it may be gone (it lived in the old process's mount namespace), so
// it is re-pinned from the VMM's pid. The lease slot comes from the
// namespace's uplink interface name.
func (p *Provider) adopt(ctx context.Context, a vmm.Adoptable) error {
	ns := nsPrefix(p.cfg.Instance) + a.ID
	want := "/var/run/netns/" + ns
	if a.NetNS != want {
		return fmt.Errorf("vm was started in %q, want %q", a.NetNS, want)
	}
	own := fmt.Sprintf("/proc/%d/ns/net", a.PID)
	if !sameNetns(want, own) {
		_ = run(ctx, "", "ip", "netns", "del", ns)
		if err := run(ctx, "", "ip", "netns", "attach", ns, strconv.Itoa(a.PID)); err != nil {
			return fmt.Errorf("re-pinning namespace: %w", err)
		}
		if !sameNetns(want, own) {
			return errors.New("namespace does not match the vm's")
		}
	}
	// sysfs shows the mounting namespace's interfaces, not the current
	// thread's, so ask ip inside the VMM's own namespace.
	out, err := exec.CommandContext(ctx, "nsenter", "--net="+own, "--", "ip", "-o", "link", "show").Output() //nolint:gosec // fixed tools; the path is built from a pid
	if err != nil {
		return fmt.Errorf("listing links: %w", err)
	}
	slot := -1
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimSuffix(f[1], ":"), "@")
		if hexSlot, ok := strings.CutPrefix(name, nsIfPrefix); ok {
			if n, err := strconv.ParseInt(hexSlot, 16, 32); err == nil {
				slot = int(n)
			}
		}
	}
	if slot < 0 {
		return errors.New("no uplink interface in the namespace")
	}
	if _, err := p.alloc.claim(a.ID, slot); err != nil {
		return err
	}
	return nil
}

// sameNetns reports whether two namespace paths name the same namespace.
func sameNetns(a, b string) bool {
	var sa, sb unix.Stat_t
	if unix.Stat(a, &sa) != nil || unix.Stat(b, &sb) != nil {
		return false
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino
}

// cleanupStale removes namespaces and veths from a previous process, except
// those of the kept VMs.
func (p *Provider) cleanupStale(ctx context.Context, kept map[string]bool) {
	entries, _ := os.ReadDir("/var/run/netns")
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), nsPrefix(p.cfg.Instance)); ok && !kept[id] {
			if err := run(ctx, "", "ip", "netns", "del", e.Name()); err == nil {
				p.log.Info("removed stale namespace", "netns", e.Name())
			}
		}
	}
	keptIfs := map[string]bool{}
	for id := range kept {
		if l, ok := p.alloc.get(id); ok {
			keptIfs[l.hostIf] = true
		}
	}
	links, _ := os.ReadDir("/sys/class/net")
	for _, e := range links {
		if strings.HasPrefix(e.Name(), hostIfPrefix(p.cfg.Instance)) && !keptIfs[e.Name()] {
			_ = run(ctx, "", "ip", "link", "del", e.Name())
		}
	}
}

func defaultUplink(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "ip", "-o", "route", "show", "default").Output()
	if err != nil {
		return "", fmt.Errorf("network: reading default route: %w", err)
	}
	fields := strings.Fields(string(out))
	for i, f := range fields {
		if f == "dev" && i+1 < len(fields) {
			return fields[i+1], nil
		}
	}
	return "", errors.New("network: no default route; set network.uplink")
}

// inNetns runs fn on an OS thread switched into the namespace at path.
func inNetns(path string, fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		// The thread is never unlocked: if restoring the original namespace
		// failed it must die with the goroutine rather than be reused.
		orig, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			errc <- err
			return
		}
		defer orig.Close()
		target, err := os.Open(path)
		if err != nil {
			errc <- err
			return
		}
		defer target.Close()
		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			errc <- fmt.Errorf("setns: %w", err)
			return
		}
		ferr := fn()
		if err := unix.Setns(int(orig.Fd()), unix.CLONE_NEWNET); err != nil {
			errc <- errors.Join(ferr, fmt.Errorf("restoring netns: %w", err))
			return
		}
		runtime.UnlockOSThread()
		errc <- ferr
	}()
	return <-errc
}

func run(ctx context.Context, stdin, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // fixed tools (ip, nft, nsenter); args are generated

	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}
