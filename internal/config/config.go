// Package config loads and validates the acd configuration file.
//
// Everything host-specific (paths, CIDRs, pool sizes, limits) lives here so the
// same binaries run unchanged on the nested-virt dev host and on bare metal.
package config

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/mondeep31/agent-comp/internal/network/dnsallow"
)

type Config struct {
	// Listen is the API address. Keep it on loopback; ingress goes through the tunnel.
	Listen string `yaml:"listen"`
	// MetricsListen serves Prometheus metrics; empty disables. Keep it on loopback.
	MetricsListen string          `yaml:"metrics_listen"`
	DataDir       string          `yaml:"data_dir"`
	Firecracker   Firecracker     `yaml:"firecracker"`
	Images        []Image         `yaml:"images"`
	Sandbox       SandboxDefaults `yaml:"sandbox"`
	Limits        Limits          `yaml:"limits"`
	Pool          Pool            `yaml:"pool"`
	Network       Network         `yaml:"network"`
	Auth          Auth            `yaml:"auth"`
	Activity      Activity        `yaml:"activity"`
	Shutdown      Shutdown        `yaml:"shutdown"`
	Helper        Helper          `yaml:"helper"`
	Audit         Audit           `yaml:"audit"`
	Egress        Egress          `yaml:"egress"`
	Disk          Disk            `yaml:"disk"`
}

// Disk sets free-space thresholds for the filesystem holding data_dir, where
// snapshots, checkpoints, VM disks and the audit log all live.
type Disk struct {
	// WarnFree logs a warning (and raises agentcomp_disk_level) below it.
	WarnFree ByteSize `yaml:"warn_free"`
	// ReserveFree refuses new sandboxes and snapshots below it, keeping the
	// rest for saving the sandboxes that exist.
	ReserveFree ByteSize `yaml:"reserve_free"`
}

// ByteSize is a size in bytes, written in YAML as a number of bytes or with
// a unit: 512MiB, 10GiB, 1TiB (KiB/MiB/GiB/TiB, or KB/MB/GB/TB as powers of 1000).
type ByteSize uint64

// UnmarshalYAML accepts a plain number or a number with a unit.
func (b *ByteSize) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseByteSize(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*b = v
	return nil
}

// MarshalYAML writes the size as a plain number of bytes.
func (b ByteSize) MarshalYAML() (any, error) { return uint64(b), nil }

// ParseByteSize parses "1024", "512MiB" or "10GB".
func ParseByteSize(s string) (ByteSize, error) {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		mult   uint64
	}{
		{"TiB", 1 << 40},
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"TB", 1e12},
		{"GB", 1e9},
		{"MB", 1e6},
		{"KB", 1e3},
		{"B", 1},
	}
	mult := uint64(1)
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(num), u.mult
			break
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: want bytes, or a number with KiB, MiB, GiB or TiB", s)
	}
	if n > math.MaxUint64/mult {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return ByteSize(n * mult), nil
}

// Egress limits what some keys' sandboxes may reach. Keys not listed keep
// the default: the internet, minus network.deny_cidrs.
type Egress struct {
	Keys map[string]KeyEgress `yaml:"keys"`
}

// KeyEgress is one key's allowlist: host names ("pypi.org") and domains
// ("*.github.com"). Its sandboxes resolve only these names, and reach only
// the addresses those lookups returned.
type KeyEgress struct {
	Allow []string `yaml:"allow"`
}

// EgressAllow maps each restricted key name to its allowlist.
func (c *Config) EgressAllow() map[string][]string {
	out := map[string][]string{}
	for name, k := range c.Egress.Keys {
		out[name] = k.Allow
	}
	return out
}

// Audit configures the per-key audit log in data_dir/audit.
type Audit struct {
	Enabled bool `yaml:"enabled"`
	// Retention is how long day files are kept; 0 keeps them forever.
	Retention time.Duration `yaml:"retention"`
}

// Helper splits acd in two: a privileged helper, acvmm, runs the VMs and
// their network, and acd, running as User without privileges, asks it over
// Socket. Empty Socket keeps everything in acd, which then needs root.
type Helper struct {
	Socket string `yaml:"socket"`
	// User is the account acd runs as; only it (and root) may connect.
	User string `yaml:"user"`
}

// Shutdown modes.
const (
	// ShutdownAuto detaches when only acd is restarting and checkpoints when
	// the host is shutting down, since VMs do not survive a reboot.
	ShutdownAuto = "auto"
	// ShutdownDetach leaves VMs running for the next acd process to adopt:
	// nothing pauses, and guest connections stay open.
	ShutdownDetach = "detach"
	// ShutdownCheckpoint saves sandboxes to disk on shutdown and restores
	// them on the next start.
	ShutdownCheckpoint = "checkpoint"
	// ShutdownDestroy destroys sandboxes on shutdown.
	ShutdownDestroy = "destroy"
)

// Shutdown configures what happens to sandboxes when acd stops.
type Shutdown struct {
	// Mode is ShutdownAuto, ShutdownDetach, ShutdownCheckpoint or
	// ShutdownDestroy.
	Mode string `yaml:"mode"`
	// Timeout bounds the whole shutdown. Sandboxes not yet saved when it
	// ends are destroyed. Keep systemd's TimeoutStopSec above it.
	Timeout time.Duration `yaml:"timeout"`
	// Concurrency is how many sandboxes are saved or restored at once.
	Concurrency int `yaml:"concurrency"`
	// CheckpointPausedAfter saves a sandbox to disk once it has stayed
	// paused this long, so a crash or host reboot brings it back paused.
	// Zero disables it.
	CheckpointPausedAfter time.Duration `yaml:"checkpoint_paused_after"`
}

// Activity configures each sandbox's in-memory activity log (commands, file
// transfers, screen actions), which watchers read through the events API.
type Activity struct {
	// MaxEvents is how many recent events each sandbox keeps.
	MaxEvents int `yaml:"max_events"`
	// RedactText records only the length of text typed on a screen, not the
	// text itself.
	RedactText bool `yaml:"redact_text"`
}

// Firecracker configures the VMM. Every VM always runs under jailer: snapshot
// clones depend on each VM seeing identical paths inside its own chroot.
type Firecracker struct {
	Binary       string `yaml:"binary"`
	JailerBinary string `yaml:"jailer_binary"`
	ChrootBase   string `yaml:"chroot_base"`
	// UIDBase is the first uid handed to jailed VMs; each VM slot gets UIDBase+slot.
	UIDBase int `yaml:"uid_base"`
	// CgroupParent is the cgroup v2 path (relative to /sys/fs/cgroup) that jailed VMs live under.
	CgroupParent string `yaml:"cgroup_parent"`
	// CgroupMemoryMaxMiB caps all VMs together (memory.max of CgroupParent); 0 leaves it unset.
	CgroupMemoryMaxMiB int `yaml:"cgroup_memory_max_mib"`
	// CgroupCPUWeight is cpu.weight of CgroupParent (1-10000, host default 100); 0 leaves it unset.
	CgroupCPUWeight int `yaml:"cgroup_cpu_weight"`
}

type Image struct {
	Name     string `yaml:"name"`
	Kernel   string `yaml:"kernel"`
	Rootfs   string `yaml:"rootfs"`
	BootArgs string `yaml:"boot_args"`
	// Display gives sandboxes of this image a virtual screen; nil means headless.
	Display *Display `yaml:"display"`
	// Sandbox overrides the default shape for this image; zero fields inherit.
	Sandbox *Shape `yaml:"sandbox"`
	// PoolSize overrides pool.size for this image.
	PoolSize *int `yaml:"pool_size"`
}

// Display is a virtual screen's size in pixels.
type Display struct {
	Width  int `yaml:"width" json:"width"`
	Height int `yaml:"height" json:"height"`
}

// Shape is the part of SandboxDefaults an image may override.
type Shape struct {
	VCPU      int `yaml:"vcpu"`
	MemoryMiB int `yaml:"memory_mib"`
	DiskMiB   int `yaml:"disk_mib"`
}

// Display size bounds, and the least memory a display image may run with.
const (
	MinDisplayWidth, MinDisplayHeight = 640, 480
	MaxDisplayWidth, MaxDisplayHeight = 1920, 1200
	MinDisplayMemoryMiB               = 768
)

type SandboxDefaults struct {
	VCPU        int           `yaml:"vcpu"`
	MemoryMiB   int           `yaml:"memory_mib"`
	DiskMiB     int           `yaml:"disk_mib"`
	TTL         time.Duration `yaml:"ttl"`
	IdleTimeout time.Duration `yaml:"idle_timeout"`
}

type Limits struct {
	MaxSandboxes       int           `yaml:"max_sandboxes"`
	MaxSandboxesPerKey int           `yaml:"max_sandboxes_per_key"`
	MaxSnapshotsPerKey int           `yaml:"max_snapshots_per_key"`
	MaxVCPU            int           `yaml:"max_vcpu"`
	MaxMemoryMiB       int           `yaml:"max_memory_mib"`
	MaxDiskMiB         int           `yaml:"max_disk_mib"`
	MaxTTL             time.Duration `yaml:"max_ttl"`
	MaxExecTimeout     time.Duration `yaml:"max_exec_timeout"`
	MaxFileBytes       int64         `yaml:"max_file_bytes"`
	// MaxCommittedMemoryMiB bounds the summed memory of live sandboxes; 0 means unlimited.
	MaxCommittedMemoryMiB int `yaml:"max_committed_memory_mib"`
	// RequestsPerSecond and RequestBurst rate-limit each API key.
	RequestsPerSecond float64 `yaml:"requests_per_second"`
	RequestBurst      int     `yaml:"request_burst"`
	// Per-VM I/O rate limits enforced by Firecracker; 0 disables.
	DiskBandwidthMiBps int `yaml:"disk_bandwidth_mibps"`
	NetBandwidthMbps   int `yaml:"net_bandwidth_mbps"`
}

type Pool struct {
	// Size is the number of pre-restored, paused VMs kept per image, unless the
	// image sets pool_size.
	Size              int `yaml:"size"`
	RefillConcurrency int `yaml:"refill_concurrency"`
}

type Network struct {
	Enabled bool `yaml:"enabled"`
	// Instance tags host network names (namespaces, veths, nftables table)
	// so test runs and the service can share a host. Empty for the service.
	Instance string `yaml:"instance"`
	// CIDR is the address space carved into one /30 per sandbox.
	CIDR string `yaml:"cidr"`
	// Uplink is the host interface used for NAT; empty means the default route's interface.
	Uplink      string   `yaml:"uplink"`
	Nameservers []string `yaml:"nameservers"`
	// DenyCIDRs are unreachable from sandboxes (host LAN, tailnet, metadata, private ranges).
	DenyCIDRs []string `yaml:"deny_cidrs"`
}

type Auth struct {
	// APIKeysFile holds one "name:sha256hex" entry per line.
	APIKeysFile string `yaml:"api_keys_file"`
}

// DefaultDenyCIDRs blocks private, link-local, CGNAT (Tailscale) and metadata ranges.
func DefaultDenyCIDRs() []string {
	return []string{
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::1/128",
		"fc00::/7",
		"fe80::/10",
		"fd7a:115c:a1e0::/48",
	}
}

// Default returns a configuration suitable for a single dev host.
func Default() Config {
	return Config{
		Listen:        "127.0.0.1:8080",
		MetricsListen: "127.0.0.1:9464",
		DataDir:       "/var/lib/agent-comp",
		Firecracker: Firecracker{
			Binary:       "/usr/local/bin/firecracker",
			JailerBinary: "/usr/local/bin/jailer",
			ChrootBase:   "/var/lib/agent-comp/jailer",
			UIDBase:      200000,
			CgroupParent: "agent-comp",
		},
		Images: []Image{},
		Sandbox: SandboxDefaults{
			VCPU:        1,
			MemoryMiB:   256,
			DiskMiB:     2048,
			TTL:         time.Hour,
			IdleTimeout: 15 * time.Minute,
		},
		Limits: Limits{
			MaxSandboxes:       64,
			MaxSandboxesPerKey: 16,
			MaxSnapshotsPerKey: 8,
			MaxVCPU:            2,
			MaxMemoryMiB:       2048,
			MaxDiskMiB:         16384,
			MaxTTL:             24 * time.Hour,
			MaxExecTimeout:     30 * time.Minute,
			MaxFileBytes:       64 << 20,
			RequestsPerSecond:  20,
			RequestBurst:       40,
			DiskBandwidthMiBps: 200,
			NetBandwidthMbps:   200,
		},
		Pool: Pool{
			Size:              4,
			RefillConcurrency: 2,
		},
		Network: Network{
			Enabled:     true,
			CIDR:        "10.200.0.0/16",
			Nameservers: []string{"8.8.8.8", "1.0.0.1"},
			DenyCIDRs:   DefaultDenyCIDRs(),
		},
		Auth:     Auth{APIKeysFile: "/etc/agent-comp/api-keys"}, //nolint:gosec // a path, not a credential
		Activity: Activity{MaxEvents: 1000},
		Helper:   Helper{Socket: "/run/agent-comp/vmm.sock", User: "agentcomp"},
		Audit:    Audit{Enabled: true, Retention: 90 * 24 * time.Hour},
		Disk:     Disk{WarnFree: 10 << 30, ReserveFree: 4 << 30},
		Shutdown: Shutdown{Mode: ShutdownAuto, Timeout: 2 * time.Minute, Concurrency: 2, CheckpointPausedAfter: time.Minute},
	}
}

// Load reads a YAML file on top of Default and validates the result.
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("reading config: %w", err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

// Image returns the image with the given name.
func (c *Config) Image(name string) (Image, bool) {
	for _, img := range c.Images {
		if img.Name == name {
			return img, true
		}
	}
	return Image{}, false
}

// ImageShape is the default sandbox shape for img.
func (c *Config) ImageShape(img Image) SandboxDefaults {
	s := c.Sandbox
	if img.Sandbox != nil {
		if img.Sandbox.VCPU != 0 {
			s.VCPU = img.Sandbox.VCPU
		}
		if img.Sandbox.MemoryMiB != 0 {
			s.MemoryMiB = img.Sandbox.MemoryMiB
		}
		if img.Sandbox.DiskMiB != 0 {
			s.DiskMiB = img.Sandbox.DiskMiB
		}
	}
	return s
}

// ImagePoolSize is the number of warm VMs kept for img.
func (c *Config) ImagePoolSize(img Image) int {
	if img.PoolSize != nil {
		return *img.PoolSize
	}
	return c.Pool.Size
}

// TotalPoolSize sums the warm VMs of every image.
func (c *Config) TotalPoolSize() int {
	n := 0
	for _, img := range c.Images {
		n += c.ImagePoolSize(img)
	}
	return n
}

func (c *Config) Validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}

	_, err := netip.ParseAddrPort(c.Listen)
	check(err == nil, "listen %q: must be ip:port", c.Listen)
	if c.MetricsListen != "" {
		_, err := netip.ParseAddrPort(c.MetricsListen)
		check(err == nil, "metrics_listen %q: must be ip:port", c.MetricsListen)
	}
	check(c.DataDir != "", "data_dir is required")
	check(c.Firecracker.Binary != "", "firecracker.binary is required")
	check(c.Firecracker.JailerBinary != "", "firecracker.jailer_binary is required")
	check(c.Firecracker.ChrootBase != "", "firecracker.chroot_base is required")
	check(c.Firecracker.UIDBase > 0, "firecracker.uid_base must be > 0")
	check(c.Firecracker.CgroupMemoryMaxMiB >= 0, "firecracker.cgroup_memory_max_mib must be >= 0")
	check(c.Firecracker.CgroupCPUWeight >= 0 && c.Firecracker.CgroupCPUWeight <= 10000,
		"firecracker.cgroup_cpu_weight must be in [0, 10000]")

	check(len(c.Images) > 0, "at least one image is required")
	seen := map[string]bool{}
	for i, img := range c.Images {
		check(img.Name != "", "images[%d].name is required", i)
		check(!seen[img.Name], "images[%d]: duplicate name %q", i, img.Name)
		check(img.Kernel != "" && img.Rootfs != "", "images[%d] (%s): kernel and rootfs are required", i, img.Name)
		seen[img.Name] = true
	}

	s, l := c.Sandbox, c.Limits
	checkShape := func(where string, s SandboxDefaults) {
		check(s.VCPU >= 1 && s.VCPU <= l.MaxVCPU, "%s.vcpu must be in [1, limits.max_vcpu]", where)
		check(s.MemoryMiB >= 128 && s.MemoryMiB <= l.MaxMemoryMiB, "%s.memory_mib must be in [128, limits.max_memory_mib]", where)
		check(s.DiskMiB >= 64 && s.DiskMiB <= l.MaxDiskMiB, "%s.disk_mib must be in [64, limits.max_disk_mib]", where)
	}
	checkShape("sandbox", s)
	for i, img := range c.Images {
		where := fmt.Sprintf("images[%d] (%s)", i, img.Name)
		if img.Sandbox != nil {
			checkShape(where+".sandbox", c.ImageShape(img))
		}
		if img.PoolSize != nil {
			check(*img.PoolSize >= 0, "%s.pool_size must be >= 0", where)
		}
		if d := img.Display; d != nil {
			check(d.Width >= MinDisplayWidth && d.Width <= MaxDisplayWidth &&
				d.Height >= MinDisplayHeight && d.Height <= MaxDisplayHeight,
				"%s.display must be between %dx%d and %dx%d", where,
				MinDisplayWidth, MinDisplayHeight, MaxDisplayWidth, MaxDisplayHeight)
			check(c.ImageShape(img).MemoryMiB >= MinDisplayMemoryMiB,
				"%s: display images need memory_mib >= %d", where, MinDisplayMemoryMiB)
		}
	}
	check(l.MaxCommittedMemoryMiB >= 0, "limits.max_committed_memory_mib must be >= 0")
	check(s.TTL > 0 && s.TTL <= l.MaxTTL, "sandbox.ttl must be in (0, limits.max_ttl]")
	check(s.IdleTimeout > 0, "sandbox.idle_timeout must be > 0")
	check(l.MaxSandboxes > 0, "limits.max_sandboxes must be > 0")
	check(l.MaxSandboxesPerKey > 0, "limits.max_sandboxes_per_key must be > 0")
	check(l.MaxSnapshotsPerKey >= 0, "limits.max_snapshots_per_key must be >= 0")
	check(l.MaxFileBytes > 0, "limits.max_file_bytes must be > 0")
	check(l.MaxExecTimeout > 0, "limits.max_exec_timeout must be > 0")
	check(l.RequestsPerSecond > 0 && l.RequestBurst >= 1, "limits.requests_per_second must be > 0 and limits.request_burst >= 1")

	check(c.Activity.MaxEvents >= 1 && c.Activity.MaxEvents <= 100000, "activity.max_events must be in [1, 100000]")

	switch c.Shutdown.Mode {
	case ShutdownAuto, ShutdownDetach, ShutdownCheckpoint, ShutdownDestroy:
	default:
		check(false, "shutdown.mode must be %q, %q, %q or %q", ShutdownAuto, ShutdownDetach, ShutdownCheckpoint, ShutdownDestroy)
	}
	check(c.Shutdown.Timeout > 0, "shutdown.timeout must be > 0")
	check(c.Shutdown.Concurrency >= 1, "shutdown.concurrency must be >= 1")
	check(c.Audit.Retention >= 0, "audit.retention must be >= 0")
	check(c.Disk.ReserveFree <= c.Disk.WarnFree, "disk.reserve_free must not exceed disk.warn_free")
	for name, k := range c.Egress.Keys {
		check(len(k.Allow) > 0, "egress.keys.%s.allow is empty: list hosts, or remove the key to leave it unrestricted", name)
		_, err := dnsallow.ParseRules(k.Allow)
		check(err == nil, "egress.keys.%s: %v", name, err)
		check(c.Network.Enabled, "egress.keys needs network.enabled")
	}
	if c.Helper.Socket != "" {
		check(c.Helper.User != "", "helper.user is required with helper.socket")
	}
	check(c.Shutdown.CheckpointPausedAfter >= 0, "shutdown.checkpoint_paused_after must be >= 0")

	check(c.Pool.Size >= 0, "pool.size must be >= 0")
	check(c.Pool.RefillConcurrency >= 1, "pool.refill_concurrency must be >= 1")

	if c.Network.Enabled {
		prefix, err := netip.ParsePrefix(c.Network.CIDR)
		check(err == nil && prefix.Addr().Is4() && prefix.Bits() <= 28,
			"network.cidr %q: must be an IPv4 prefix of /28 or larger", c.Network.CIDR)
		for _, ns := range c.Network.Nameservers {
			_, err := netip.ParseAddr(ns)
			check(err == nil, "network.nameservers: invalid address %q", ns)
		}
		for _, d := range c.Network.DenyCIDRs {
			_, err := netip.ParsePrefix(d)
			check(err == nil, "network.deny_cidrs: invalid prefix %q", d)
		}
	}

	return errors.Join(errs...)
}
