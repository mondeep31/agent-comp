package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func validConfig() Config {
	cfg := Default()
	cfg.Images = []Image{{Name: "base", Kernel: "/k", Rootfs: "/r"}}
	return cfg
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "defaults with an image are valid", mutate: func(*Config) {}},
		{name: "listen must be ip:port", mutate: func(c *Config) { c.Listen = "localhost" }, wantErr: "listen"},
		{name: "needs an image", mutate: func(c *Config) { c.Images = nil }, wantErr: "at least one image"},
		{
			name:    "duplicate image names",
			mutate:  func(c *Config) { c.Images = append(c.Images, c.Images[0]) },
			wantErr: "duplicate name",
		},
		{name: "memory floor", mutate: func(c *Config) { c.Sandbox.MemoryMiB = 64 }, wantErr: "memory_mib"},
		{name: "vcpu above limit", mutate: func(c *Config) { c.Sandbox.VCPU = 8 }, wantErr: "vcpu"},
		{name: "ttl above max", mutate: func(c *Config) { c.Sandbox.TTL = 48 * time.Hour }, wantErr: "ttl"},
		{name: "ipv6 pool rejected", mutate: func(c *Config) { c.Network.CIDR = "fd00::/64" }, wantErr: "network.cidr"},
		{name: "tiny pool rejected", mutate: func(c *Config) { c.Network.CIDR = "10.200.0.0/30" }, wantErr: "network.cidr"},
		{
			name: "display image with its own shape",
			mutate: func(c *Config) {
				c.Images = append(c.Images, Image{
					Name: "desktop", Kernel: "/k", Rootfs: "/d",
					Display: &Display{Width: 1280, Height: 800}, Sandbox: &Shape{MemoryMiB: 1024}, PoolSize: ptr(1),
				})
			},
		},
		{
			name: "display image needs memory",
			mutate: func(c *Config) {
				c.Images[0].Display = &Display{Width: 1280, Height: 800}
			},
			wantErr: "display images need memory_mib",
		},
		{
			name: "display size bounds",
			mutate: func(c *Config) {
				c.Images[0].Display = &Display{Width: 4000, Height: 800}
				c.Images[0].Sandbox = &Shape{MemoryMiB: 1024}
			},
			wantErr: ".display must be between",
		},
		{
			name:    "image shape above limit",
			mutate:  func(c *Config) { c.Images[0].Sandbox = &Shape{MemoryMiB: 4096} },
			wantErr: "images[0] (base).sandbox.memory_mib",
		},
		{name: "negative pool size", mutate: func(c *Config) { c.Images[0].PoolSize = ptr(-1) }, wantErr: "pool_size"},
		{name: "cpu weight range", mutate: func(c *Config) { c.Firecracker.CgroupCPUWeight = 20000 }, wantErr: "cgroup_cpu_weight"},
		{name: "bad deny prefix", mutate: func(c *Config) { c.Network.DenyCIDRs = []string{"nope"} }, wantErr: "deny_cidrs"},
		{
			name: "network checks skipped when disabled",
			mutate: func(c *Config) {
				c.Network.Enabled = false
				c.Network.CIDR = "garbage"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestDefaultDenyCoversTailnetAndMetadata(t *testing.T) {
	deny := strings.Join(DefaultDenyCIDRs(), ",")
	for _, must := range []string{"100.64.0.0/10", "169.254.0.0/16", "10.0.0.0/8", "fd7a:115c:a1e0::/48"} {
		if !strings.Contains(deny, must) {
			t.Errorf("default deny list is missing %s", must)
		}
	}
}

func TestLoadOverlaysDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acd.yaml")
	data := `
listen: 127.0.0.1:9000
images:
  - name: base
    kernel: /var/lib/agent-comp/images/base/vmlinux
    rootfs: /var/lib/agent-comp/images/base/rootfs.ext4
sandbox:
  ttl: 30m
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != "127.0.0.1:9000" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if cfg.Sandbox.TTL != 30*time.Minute {
		t.Errorf("TTL = %v, want 30m", cfg.Sandbox.TTL)
	}
	if cfg.Sandbox.MemoryMiB != Default().Sandbox.MemoryMiB {
		t.Errorf("MemoryMiB default not kept: %d", cfg.Sandbox.MemoryMiB)
	}
	if _, ok := cfg.Image("base"); !ok {
		t.Error("image base not found")
	}
}

func TestExampleConfigMatchesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "deploy", "acd.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.Images = cfg.Images
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("example config drifted from Default():\n got %+v\nwant %+v", cfg, want)
	}
}

func ptr[T any](v T) *T { return &v }

func TestImageShapeAndPool(t *testing.T) {
	cfg := validConfig()
	desktop := Image{Name: "desktop", Sandbox: &Shape{MemoryMiB: 1024}, PoolSize: ptr(1)}
	cfg.Images = append(cfg.Images, desktop)

	if got := cfg.ImageShape(cfg.Images[0]); got != cfg.Sandbox {
		t.Fatalf("base shape = %+v, want defaults %+v", got, cfg.Sandbox)
	}
	got := cfg.ImageShape(desktop)
	if got.MemoryMiB != 1024 || got.VCPU != cfg.Sandbox.VCPU || got.DiskMiB != cfg.Sandbox.DiskMiB {
		t.Fatalf("desktop shape = %+v", got)
	}
	if n := cfg.ImagePoolSize(cfg.Images[0]); n != cfg.Pool.Size {
		t.Fatalf("base pool = %d", n)
	}
	if n := cfg.TotalPoolSize(); n != cfg.Pool.Size+1 {
		t.Fatalf("total pool = %d", n)
	}
}

func TestByteSize(t *testing.T) {
	for in, want := range map[string]ByteSize{
		"1024": 1024, "512MiB": 512 << 20, "10GiB": 10 << 30, "1 TiB": 1 << 40, "5GB": 5e9, "0": 0,
	} {
		if got, err := ParseByteSize(in); err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ten", "10XB", "-1GiB", "99999999999TiB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Errorf("ParseByteSize(%q) accepted", bad)
		}
	}
	var c struct {
		D Disk `yaml:"disk"`
	}
	if err := yaml.Unmarshal([]byte("disk: {warn_free: 2GiB, reserve_free: 1073741824}"), &c); err != nil ||
		c.D.WarnFree != 2<<30 || c.D.ReserveFree != 1<<30 {
		t.Fatalf("yaml = %+v, %v", c.D, err)
	}
	cfg := Default()
	cfg.Images = []Image{{Name: "base", Kernel: "/k", Rootfs: "/r"}}
	cfg.Disk = Disk{WarnFree: 1 << 30, ReserveFree: 2 << 30}
	if err := cfg.Validate(); err == nil {
		t.Fatal("reserve above warn accepted")
	}
}
