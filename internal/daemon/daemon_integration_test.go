//go:build linux && integration

package daemon_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"

	"github.com/mondeep31/agent-comp/internal/api"
	"github.com/mondeep31/agent-comp/internal/auth"
	"github.com/mondeep31/agent-comp/internal/client"
	"github.com/mondeep31/agent-comp/internal/config"
	"github.com/mondeep31/agent-comp/internal/daemon"
	"github.com/mondeep31/agent-comp/internal/sandbox"
	"github.com/mondeep31/agent-comp/internal/testenv"
)

const cgroupRoot = "/sys/fs/cgroup"

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// startDaemon runs acd with one image behind a loopback listener and returns
// a client for it. Networking is covered by the network package's own test:
// both would manage the same host nftables table.
func startDaemon(t *testing.T, ctx context.Context, img config.Image, poolSize int) (c *client.Client, addr, token string) {
	t.Helper()
	cfg, token := testConfig(t, img, poolSize)
	c, addr, _, _ = runDaemon(t, ctx, cfg, token)
	return c, addr, token
}

// testConfig is a daemon config with a fresh data dir and one API key.
func testConfig(t *testing.T, img config.Image, poolSize int) (config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	token, line, err := auth.Generate("e2e")
	if err != nil {
		t.Fatal(err)
	}
	keysFile := filepath.Join(dir, "keys")
	if err := os.WriteFile(keysFile, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Firecracker.ChrootBase = filepath.Join(dir, "jail")
	cfg.Firecracker.UIDBase = 350000
	cfg.Firecracker.CgroupParent = "agent-comp-test-daemon"
	cfg.Images = []config.Image{img}
	cfg.Sandbox.DiskMiB = 1024
	cfg.Pool.Size = poolSize
	cfg.Network.Enabled = false
	cfg.Auth.APIKeysFile = keysFile
	// Tests that restart a daemon choose their mode; the rest must leave no
	// VMs behind for the next test.
	cfg.Shutdown.Mode = config.ShutdownDestroy
	// Tests run acd as root with the VMs in process.
	cfg.Helper.Socket = ""
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg, token
}

// withNetwork turns sandbox networking on in its own instance and range, so
// it never touches the service's or the network test's nftables table.
// Daemon tests run one at a time, so one instance is enough.
func withNetwork(t *testing.T, cfg config.Config) config.Config {
	t.Helper()
	cfg.Network.Enabled = true
	cfg.Network.Instance = "d"
	cfg.Network.CIDR = "10.202.0.0/24"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	// acd leaves its host table in place on exit, like the service does.
	t.Cleanup(func() {
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "nft", "delete", "table", "inet", "agentcomp_d").Run()
	})
	return cfg
}

// runDaemon starts acd on cfg. stop shuts it down as SIGTERM would; it runs
// at cleanup if the test has not called it.
func runDaemon(t *testing.T, ctx context.Context, cfg config.Config, token string) (c *client.Client, addr string, stop func() error, d *daemon.Daemon) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	d, err := daemon.New(ctx, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, stopServe := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- d.Serve(serveCtx, ln) }()
	stop = sync.OnceValue(func() error {
		stopServe()
		return errors.Join(<-served, d.Close(context.WithoutCancel(ctx)))
	})
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("stopping daemon: %v", err)
		}
	})
	addr = ln.Addr().String()
	return client.New("http://"+addr, token, nil), addr, stop, d
}

func agentd(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testenv.RepoRoot(), "bin", "agentd"))
	if err != nil {
		t.Skipf("bin/agentd missing (make build-agentd): %v", err)
	}
	return data
}

// TestEndToEnd drives real Firecracker sandboxes through the HTTP API.
func TestEndToEnd(t *testing.T) {
	ci := testenv.CI(t)
	rootfs := filepath.Join(t.TempDir(), "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/usr/local/bin/agentd": {Data: agentd(t), Mode: 0o755},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	c, addr, token := startDaemon(t, ctx, config.Image{Name: "ci", Kernel: filepath.Join(ci, "vmlinux"), Rootfs: rootfs}, 2)
	if _, err := client.New("http://"+addr, "ac_bogus", nil).List(ctx); err == nil {
		t.Fatal("bogus key accepted")
	}

	start := time.Now()
	first, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first create (includes golden build): %v", time.Since(start))

	res, err := c.Exec(ctx, first.ID, &sandbox.ExecRequest{Command: "hostname; echo $HOME; id -u"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !strings.HasPrefix(res.Stdout, first.ID+"\n") {
		t.Fatalf("exec = %+v", res)
	}

	if _, err := c.WriteFile(ctx, first.ID, "/work/notes.txt", 0o644, strings.NewReader("remember me")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := c.ReadFile(ctx, first.ID, "/work/notes.txt", &buf); err != nil || buf.String() != "remember me" {
		t.Fatalf("ReadFile = %q, %v", buf.String(), err)
	}
	entries, err := c.ListDir(ctx, first.ID, "/work")
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListDir = %+v, %v", entries, err)
	}

	buf.Reset()
	exit, err := c.ExecStream(ctx, first.ID, &sandbox.ExecRequest{Command: "tr a-z A-Z"}, strings.NewReader("shout"), &buf, os.Stderr)
	if err != nil || *exit.ExitCode != 0 || buf.String() != "SHOUT" {
		t.Fatalf("stream = %q, %+v, %v", buf.String(), exit, err)
	}

	res, err = c.Exec(ctx, first.ID, &sandbox.ExecRequest{Argv: []string{"sleep", "30"}, TimeoutSeconds: 0.5})
	if err != nil || !res.TimedOut {
		t.Fatalf("timeout = %+v, %v", res, err)
	}

	// Warm creates come from the pool.
	for i := range 3 {
		start := time.Now()
		info, err := c.Create(ctx, &api.CreateSandboxRequest{})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("create %d: %v over HTTP (server startup_ms=%d, warm=%v)", i, time.Since(start), info.StartupMs, info.Warm)
		if err := c.Delete(ctx, info.ID); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := c.Snapshot(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	fork, err := c.Create(ctx, &api.CreateSandboxRequest{FromSnapshot: snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fork from user snapshot: %v", time.Since(start))
	buf.Reset()
	if err := c.ReadFile(ctx, fork.ID, "/work/notes.txt", &buf); err != nil || buf.String() != "remember me" {
		t.Fatalf("fork file = %q, %v", buf.String(), err)
	}
	if res, err := c.Exec(ctx, fork.ID, &sandbox.ExecRequest{Argv: []string{"hostname"}}); err != nil || res.Stdout != fork.ID+"\n" {
		t.Fatalf("fork hostname = %+v, %v", res, err)
	}
	// The fork's writes do not leak into the source.
	if _, err := c.WriteFile(ctx, fork.ID, "/work/notes.txt", 0, strings.NewReader("forked")); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := c.ReadFile(ctx, first.ID, "/work/notes.txt", &buf); err != nil || buf.String() != "remember me" {
		t.Fatalf("source after fork write = %q, %v", buf.String(), err)
	}

	// The same computer through MCP.
	mc := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "v0"}, nil)
	cs, err := mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   "http://" + addr + "/v1/mcp",
		HTTPClient: &http.Client{Transport: bearer(token)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mres, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "run_command", Arguments: map[string]any{
		"computer_id": first.ID, "command": "cat /work/notes.txt",
	}})
	if err != nil || mres.IsError || !strings.Contains(fmt.Sprint(mres.StructuredContent), "remember me") {
		t.Fatalf("mcp run_command = %+v, %v", mres, err)
	}
	_ = cs.Close()

	if _, err := c.Pause(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := c.Exec(ctx, first.ID, &sandbox.ExecRequest{Argv: []string{"true"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("exec after pause = %+v, %v", res, err)
	}

	for _, id := range []string{first.ID, fork.ID} {
		if err := c.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Get(ctx, first.ID); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("Get after delete: %v", err)
	}
	if err := c.DeleteSnapshot(ctx, snap.ID); err != nil {
		t.Fatal(err)
	}
}

// TestRestartKeepsSandboxes checkpoints real VMs on shutdown and restores
// them in a new daemon on the same data dir: same ids and states, files,
// memory and a background process all survive, and so do snapshots.
func TestRestartKeepsSandboxes(t *testing.T) {
	ci := testenv.CI(t)
	rootfs := filepath.Join(t.TempDir(), "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/usr/local/bin/agentd": {Data: agentd(t), Mode: 0o755},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg, token := testConfig(t, config.Image{Name: "ci", Kernel: filepath.Join(ci, "vmlinux"), Rootfs: rootfs}, 1)
	cfg = withNetwork(t, cfg)
	cfg.Shutdown.Mode = config.ShutdownCheckpoint
	c, _, stop, _ := runDaemon(t, ctx, cfg, token)

	live, err := c.Create(ctx, &api.CreateSandboxRequest{Env: map[string]string{"KEEP": "yes"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteFile(ctx, live.ID, "/work/notes.txt", 0o644, strings.NewReader("remember me")); err != nil {
		t.Fatal(err)
	}
	// A counter in a detached process, and a value held only in memory.
	res, err := c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "mkdir -p /dev/shm/k && echo in-memory > /dev/shm/k/v && " +
		"setsid sh -c 'i=0; while :; do i=$((i+1)); echo $i > /tmp/count; sleep 0.2; done' >/dev/null 2>&1 < /dev/null &"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("start counter = %+v, %v", res, err)
	}
	time.Sleep(time.Second)
	count := func(id string) int64 {
		t.Helper()
		res, err := c.Exec(ctx, id, &sandbox.ExecRequest{Command: "cat /tmp/count"})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("read counter = %+v, %v", res, err)
		}
		return atoi(t, strings.TrimSpace(res.Stdout))
	}
	countBefore := count(live.ID)

	paused, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pause(ctx, paused.ID); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(ctx, live.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := c.Events(ctx, live.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	cursor := evs.Next

	start := time.Now()
	if err := stop(); err != nil {
		t.Fatalf("checkpointing shutdown: %v", err)
	}
	t.Logf("checkpoint of 2 sandboxes: %v", time.Since(start))
	start = time.Now()
	c, _, _, _ = runDaemon(t, ctx, cfg, token)
	t.Logf("start with restore: %v", time.Since(start))

	list, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]sandbox.State{}
	for _, info := range list {
		states[info.ID] = info.State
	}
	if states[live.ID] != sandbox.StateRunning || states[paused.ID] != sandbox.StatePaused || len(states) != 2 {
		t.Fatalf("after restart: %v", states)
	}
	res, err = c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "hostname; echo $KEEP; cat /dev/shm/k/v /work/notes.txt"})
	want := live.ID + "\nyes\nin-memory\nremember me"
	if err != nil || res.Stdout != want {
		t.Fatalf("restored guest = %q, %v; want %q", res.Stdout, err, want)
	}
	time.Sleep(time.Second)
	if after := count(live.ID); after <= countBefore {
		t.Fatalf("counter %d -> %d: background process did not survive", countBefore, after)
	}
	// The restored sandbox is in a new network namespace: egress works and
	// the deny rules hold. Reaching the internet confirms the gateway MAC is
	// the one the guest remembered.
	res, err = c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "curl -sS -o /dev/null -w '%{http_code}' --max-time 10 https://example.com/"})
	if err != nil || res.Stdout != "200" {
		t.Fatalf("egress after restore = %+v, %v", res, err)
	}
	for _, target := range []string{"169.254.169.254/80", "192.168.1.1/80", "10.0.0.1/22"} {
		res, err := c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "timeout 3 bash -c 'exec 3<>/dev/tcp/" + target + "'"})
		if err != nil || res.ExitCode == 0 {
			t.Errorf("after restore, reached %s: %+v, %v", target, res, err)
		}
	}
	more, err := c.Events(ctx, live.ID, cursor, 0)
	if err != nil || more.Truncated || len(more.Events) == 0 || more.Events[0].Seq != cursor+1 ||
		more.Events[0].Reason != sandbox.ReasonRestored {
		t.Fatalf("events after restart = %+v, %v", more, err)
	}
	if _, err := c.Exec(ctx, paused.ID, &sandbox.ExecRequest{Argv: []string{"true"}}); err != nil {
		t.Fatalf("exec in restored paused sandbox: %v", err)
	}
	fork, err := c.Create(ctx, &api.CreateSandboxRequest{FromSnapshot: snap.ID})
	if err != nil {
		t.Fatalf("fork of a snapshot from before the restart: %v", err)
	}
	var buf bytes.Buffer
	if err := c.ReadFile(ctx, fork.ID, "/work/notes.txt", &buf); err != nil || buf.String() != "remember me" {
		t.Fatalf("fork file = %q, %v", buf.String(), err)
	}
	// The checkpoints were consumed.
	if entries, _ := os.ReadDir(filepath.Join(cfg.DataDir, "checkpoints")); len(entries) != 0 {
		t.Errorf("checkpoints left: %v", entries)
	}
}

// acdProcess runs bin/acd as a child process, so a test can kill it the way
// a crash or `systemctl restart` would.
type acdProcess struct {
	cmd  *exec.Cmd
	addr string
	done chan struct{}
}

// startACD writes cfg to a file and starts bin/acd on a free port, waiting
// for /healthz.
func startACD(t *testing.T, ctx context.Context, cfg config.Config) *acdProcess {
	t.Helper()
	bin := filepath.Join(testenv.RepoRoot(), "bin", "acd")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("bin/acd missing (make build-go): %v", err)
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = ln.Addr().String()
	cfg.MetricsListen = ""
	_ = ln.Close()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "acd.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	p := &acdProcess{addr: cfg.Listen, done: make(chan struct{})}
	p.cmd = exec.Command(bin, "-config", path) //nolint:noctx // killed explicitly by the test
	p.cmd.Stdout, p.cmd.Stderr = os.Stderr, os.Stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() { p.kill(t, syscall.SIGTERM) })
	deadline := time.Now().Add(2 * time.Minute)
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.addr+"/healthz", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p
			}
		}
		select {
		case <-p.done:
			t.Fatal("acd exited during startup")
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("acd did not start")
		}
	}
}

// kill sends sig and waits for the process to exit.
func (p *acdProcess) kill(t *testing.T, sig syscall.Signal) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(sig)
	select {
	case <-p.done:
	case <-time.After(3 * time.Minute):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Errorf("acd did not exit on %v", sig)
	}
}

// TestAdoptAfterCrash runs acd as a process,
// restarts it with SIGTERM and then kills it with SIGKILL, and checks that
// its sandboxes never stop: a background counter in the guest keeps counting
// through both, files and memory are intact, egress and the deny rules hold,
// and the restarted acd serves the same ids with their state and activity.
func TestAdoptAfterCrash(t *testing.T) {
	ci := testenv.CI(t)
	rootfs := filepath.Join(t.TempDir(), "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/usr/local/bin/agentd": {Data: agentd(t), Mode: 0o755},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	cfg, token := testConfig(t, config.Image{Name: "ci", Kernel: filepath.Join(ci, "vmlinux"), Rootfs: rootfs}, 1)
	cfg = withNetwork(t, cfg)
	cfg.Shutdown.Mode = config.ShutdownAuto
	// The final cleanup destroys whatever is left.
	t.Cleanup(func() {
		cfg.Shutdown.Mode = config.ShutdownDestroy
		p := startACD(t, context.WithoutCancel(ctx), cfg)
		p.kill(t, syscall.SIGTERM)
	})

	p := startACD(t, ctx, cfg)
	c := client.New("http://"+p.addr, token, nil)
	live, err := c.Create(ctx, &api.CreateSandboxRequest{Env: map[string]string{"KEEP": "yes"}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "mkdir -p /dev/shm/k && echo in-memory > /dev/shm/k/v && echo on-disk > /root/f && " +
		"setsid sh -c 'i=0; while :; do i=$((i+1)); echo $i > /tmp/count; sleep 0.1; done' >/dev/null 2>&1 < /dev/null &"})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("start counter = %+v, %v", res, err)
	}
	time.Sleep(500 * time.Millisecond)
	paused, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pause(ctx, paused.ID); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		t.Helper()
		res, err := c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "cat /tmp/count"})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("read counter = %+v, %v", res, err)
		}
		return atoi(t, strings.TrimSpace(res.Stdout))
	}
	time.Sleep(500 * time.Millisecond)
	evs, err := c.Events(ctx, live.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	cursor := evs.Next

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		before := count()
		start := time.Now()
		p.kill(t, sig)
		// The guest keeps counting while no acd is running. 0.1 s per tick,
		// so over a second without acd the counter must move by several.
		time.Sleep(time.Second)
		p = startACD(t, ctx, cfg)
		c = client.New("http://"+p.addr, token, nil)
		t.Logf("%v: acd back after %v", sig, time.Since(start))
		after := count()
		if elapsed := time.Since(start).Seconds(); float64(after-before) < elapsed*10*0.8 {
			t.Errorf("%v: counter %d -> %d over %.1fs: the guest stopped or paused", sig, before, after, elapsed)
		}
		list, err := c.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		states := map[string]sandbox.State{}
		for _, info := range list {
			states[info.ID] = info.State
		}
		if states[live.ID] != sandbox.StateRunning || states[paused.ID] != sandbox.StatePaused || len(states) != 2 {
			t.Fatalf("%v: after restart: %v", sig, states)
		}
		res, err := c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "hostname; echo $KEEP; cat /dev/shm/k/v /root/f; " +
			"curl -s -o /dev/null -w '%{http_code}' --max-time 10 https://example.com/"})
		want := live.ID + "\nyes\nin-memory\non-disk\n200"
		if err != nil || res.Stdout != want {
			t.Fatalf("%v: guest = %q, %v; want %q", sig, res.Stdout, err, want)
		}
		res, err = c.Exec(ctx, live.ID, &sandbox.ExecRequest{Command: "timeout 3 bash -c 'exec 3<>/dev/tcp/169.254.169.254/80'"})
		if err != nil || res.ExitCode == 0 {
			t.Errorf("%v: metadata address reachable after adoption: %+v, %v", sig, res, err)
		}
		more, err := c.Events(ctx, live.ID, cursor, 0)
		if err != nil || len(more.Events) == 0 {
			t.Fatalf("%v: events = %+v, %v", sig, more, err)
		}
		adopted := false
		for _, e := range more.Events {
			adopted = adopted || e.Reason == sandbox.ReasonAdopted
		}
		if !adopted {
			t.Errorf("%v: no %q event after the restart", sig, sandbox.ReasonAdopted)
		}
		cursor = more.Next
	}
	// The paused one still works and nothing was left behind.
	if res, err := c.Exec(ctx, paused.ID, &sandbox.ExecRequest{Argv: []string{"true"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("paused sandbox after restarts = %+v, %v", res, err)
	}
	vms, _ := os.ReadDir(filepath.Join(cgroupRoot, cfg.Firecracker.CgroupParent))
	n := 0
	for _, e := range vms {
		if e.IsDir() {
			n++
		}
	}
	// Two sandboxes plus the warm pool of one.
	if n > 3 {
		t.Errorf("%d vm cgroups after two restarts, want at most 3: leftover vms", n)
	}
}

// TestPausedSandboxIsSavedWhilePaused checks that a sandbox that stays
// paused is saved to disk with its VM kept, and that resuming it discards
// the save and leaves it working.
func TestPausedSandboxIsSavedWhilePaused(t *testing.T) {
	ci := testenv.CI(t)
	rootfs := filepath.Join(t.TempDir(), "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/usr/local/bin/agentd": {Data: agentd(t), Mode: 0o755},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg, token := testConfig(t, config.Image{Name: "ci", Kernel: filepath.Join(ci, "vmlinux"), Rootfs: rootfs}, 0)
	cfg.Shutdown.CheckpointPausedAfter = 100 * time.Millisecond
	c, _, _, _ := runDaemon(t, ctx, cfg, token)

	sb, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.WriteFile(ctx, sb.ID, "/work/notes.txt", 0o644, strings.NewReader("paused work")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.DataDir, "checkpoints", sb.ID)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "meta.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("paused sandbox was not saved")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, f := range []string{"vm.snap", "vm.mem", "overlay.ext4", "rootfs.ext4"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("checkpoint missing %s: %v", f, err)
		}
	}
	// The VM was kept: using the sandbox resumes it in place.
	var buf bytes.Buffer
	if err := c.ReadFile(ctx, sb.ID, "/work/notes.txt", &buf); err != nil || buf.String() != "paused work" {
		t.Fatalf("after save = %q, %v", buf.String(), err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("checkpoint kept after resume: %v", err)
	}
}

// TestKeyRotationAndRevocation reloads keys in a running daemon: a second
// key for the same name keeps the owner's sandboxes, and removing every key
// of a name stops them and makes the keys fail.
func TestKeyRotationAndRevocation(t *testing.T) {
	ci := testenv.CI(t)
	rootfs := filepath.Join(t.TempDir(), "rootfs.ext4")
	testenv.Rootfs(t, ci, rootfs, map[string]testenv.File{
		"/usr/local/bin/agentd": {Data: agentd(t), Mode: 0o755},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg, token := testConfig(t, config.Image{Name: "ci", Kernel: filepath.Join(ci, "vmlinux"), Rootfs: rootfs}, 0)
	agentTok, agentLine, err := auth.Generate("agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.AppendKey(cfg.Auth.APIKeysFile, agentLine, ""); err != nil {
		t.Fatal(err)
	}
	_, addr, _, d := runDaemon(t, ctx, cfg, token)
	agent := client.New("http://"+addr, agentTok, nil)
	sb, err := agent.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if sb.Owner != "agent" {
		t.Fatalf("owner = %q", sb.Owner)
	}

	// Rotate: a new key for the same name, then the old one goes.
	newTok, newLine, err := auth.Generate("agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.AppendKey(cfg.Auth.APIKeysFile, newLine, ""); err != nil {
		t.Fatal(err)
	}
	oldID := agentLine[len("agent:"):][:auth.IDLen]
	if _, err := auth.RemoveKeys(cfg.Auth.APIKeysFile, func(k auth.KeyInfo) bool { return k.ID == oldID }); err != nil {
		t.Fatal(err)
	}
	if err := d.ReloadKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.List(ctx); err == nil {
		t.Fatal("old key still works after rotation")
	}
	agent = client.New("http://"+addr, newTok, nil)
	if res, err := agent.Exec(ctx, sb.ID, &sandbox.ExecRequest{Argv: []string{"true"}}); err != nil || res.ExitCode != 0 {
		t.Fatalf("sandbox after rotation = %+v, %v", res, err)
	}

	// Revoke the name: its sandbox stops.
	if _, err := auth.RemoveKeys(cfg.Auth.APIKeysFile, func(k auth.KeyInfo) bool { return k.Name == "agent" }); err != nil {
		t.Fatal(err)
	}
	if err := d.ReloadKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.List(ctx); err == nil {
		t.Fatal("revoked key still works")
	}
	got, err := d.Manager().Get("agent", sb.ID)
	if err != nil || got.State != sandbox.StateStopped || got.StopReason != sandbox.ReasonKeyRevoked {
		t.Fatalf("after revocation = %+v, %v", got, err)
	}
}

// TestBaseImage boots the image built by `make image` and checks the tools
// agents rely on.
func TestBaseImage(t *testing.T) {
	const images = "/var/lib/agent-comp/images"
	img := config.Image{Name: "base", Kernel: filepath.Join(images, "vmlinux"), Rootfs: filepath.Join(images, "base.ext4")}
	for _, f := range []string{img.Kernel, img.Rootfs} {
		if _, err := os.Stat(f); err != nil {
			t.Skipf("%v (run make image)", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	c, _, _ := startDaemon(t, ctx, img, 1)

	start := time.Now()
	sb, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first create (includes golden build): %v", time.Since(start))

	script := `set -e
python3 --version; node --version; npm --version; git --version | head -1; gcc --version | head -1
make --version | head -1; curl --version | head -1; jq --version
test "$(id -u)" = 0; test "$PWD" = /root
python3 -c 'import json, sqlite3, venv, ssl; print("python stdlib ok")'
cd /work && python3 -m venv .venv && .venv/bin/python -c 'print("venv ok")'
printf 'int main(){return 7;}' > t.c && gcc t.c -o t && { ./t || echo "gcc ok: $?"; }
test -s /etc/resolv.conf && grep -q nameserver /etc/resolv.conf || echo "no resolv.conf (network disabled)"
echo "disk: $(df -h / | tail -1)"
`
	res, err := c.Exec(ctx, sb.ID, &sandbox.ExecRequest{Command: script, TimeoutSeconds: 120})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stdout:\n%s", res.Stdout)
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "venv ok") || !strings.Contains(res.Stdout, "gcc ok: 7") {
		t.Fatalf("exit %d, stderr:\n%s", res.ExitCode, res.Stderr)
	}
	if err := c.Delete(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
}

// TestDesktopImage boots the image built by `make image-desktop` behind the
// full acd stack and drives its screen: Chromium on a page, a click, typed
// Unicode text, keys, a screenshot of the result, pause and resume, and a
// fork from a snapshot. AC_DESKTOP_IMAGE overrides the rootfs path.
func TestDesktopImage(t *testing.T) {
	const images = "/var/lib/agent-comp/images"
	rootfs := os.Getenv("AC_DESKTOP_IMAGE")
	if rootfs == "" {
		rootfs = filepath.Join(images, "desktop.ext4")
	}
	img := config.Image{
		Name: "desktop", Kernel: filepath.Join(images, "vmlinux"), Rootfs: rootfs,
		Display: &config.Display{Width: 1280, Height: 800},
		Sandbox: &config.Shape{MemoryMiB: 1024},
	}
	for _, f := range []string{img.Kernel, img.Rootfs} {
		if _, err := os.Stat(f); err != nil {
			t.Skipf("%v (run make image-desktop)", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	c, addr, token := startDaemon(t, ctx, img, 1)

	start := time.Now()
	sb, err := c.Create(ctx, &api.CreateSandboxRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first create (includes golden build): %v", time.Since(start))
	if sb.Display == nil || sb.Display.Width != 1280 {
		t.Fatalf("sandbox has no display: %+v", sb)
	}

	shot := func(opts sandbox.ScreenshotOptions) *sandbox.Image {
		t.Helper()
		begin := time.Now()
		img, err := c.Screenshot(ctx, sb.ID, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("screenshot %s %dx%d %d bytes in %v", img.MIMEType, img.Width, img.Height, len(img.Data), time.Since(begin))
		return img
	}
	first := shot(sandbox.ScreenshotOptions{})
	cfg, err := png.DecodeConfig(bytes.NewReader(first.Data))
	if err != nil || cfg.Width != 1280 || cfg.Height != 800 {
		t.Fatalf("png: %+v %v", cfg, err)
	}
	for range 3 {
		shot(sandbox.ScreenshotOptions{Format: "jpeg"})
	}

	run := func(cmd string) string {
		t.Helper()
		res, err := c.Exec(ctx, sb.ID, &sandbox.ExecRequest{Command: cmd, TimeoutSeconds: 30})
		if err != nil {
			t.Fatal(err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("%s: exit %d\n%s%s", cmd, res.ExitCode, res.Stdout, res.Stderr)
		}
		return strings.TrimSpace(res.Stdout)
	}
	// Chromium runs as the agent user and opens URLs in the running browser.
	if who := run("ps -o user= -C chromium | sort -u | head -1"); who != "agent" {
		t.Fatalf("chromium runs as %q", who)
	}
	// The page mirrors its input into the window title, which xdotool reads.
	page := `<title>ready</title><input id=q autofocus style="font-size:28px;margin:40px;width:600px" oninput="document.title='T:'+this.value">`
	if _, err := c.WriteFile(ctx, sb.ID, "/tmp/page.html", 0o644, strings.NewReader(page)); err != nil {
		t.Fatal(err)
	}
	run(`runuser -u agent -- env DISPLAY=:0 HOME=/home/agent chromium file:///tmp/page.html >/dev/null 2>&1`)
	title := func() string {
		return run("xdotool getactivewindow getwindowname 2>/dev/null || true")
	}
	waitTitle := func(prefix string) string {
		t.Helper()
		var got string
		for range 100 {
			if got = title(); strings.HasPrefix(got, prefix) {
				return got
			}
			time.Sleep(100 * time.Millisecond)
		}
		if dir := os.Getenv("AC_SCREENSHOT_DIR"); dir != "" {
			if img, err := c.Screenshot(ctx, sb.ID, sandbox.ScreenshotOptions{}); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "desktop-fail.png"), img.Data, 0o644) //nolint:gosec // test artifact
			}
			t.Logf("windows:\n%s", run("xdotool search --onlyvisible --name . getwindowname %@ 2>&1; xdotool getwindowfocus getwindowname 2>&1; tail -5 /var/log/agent-comp/session.log"))
		}
		t.Fatalf("window title %q, want prefix %q", got, prefix)
		return ""
	}
	waitTitle("ready")
	// A tab Chromium has just opened drops keystrokes for a moment after its
	// title appears; an agent would take a screenshot first anyway.
	time.Sleep(time.Second)

	act := func(a sandbox.ComputerAction) *sandbox.ComputerResult {
		t.Helper()
		begin := time.Now()
		res, err := c.Computer(ctx, sb.ID, &a)
		if err != nil {
			t.Fatalf("%s: %v", a.Action, err)
		}
		t.Logf("%s in %v", a.Action, time.Since(begin))
		return res
	}
	// The input box sits at y 135-172 under Chromium's 87 px of toolbars.
	act(sandbox.ComputerAction{Action: "left_click", Coordinate: []int{300, 153}})
	act(sandbox.ComputerAction{Action: "type", Text: "hello wörld €"})
	waitTitle("T:hello wörld €")
	act(sandbox.ComputerAction{Action: "key", Text: "ctrl+a"})
	act(sandbox.ComputerAction{Action: "type", Text: "Zz"})
	if got := waitTitle("T:Zz"); !strings.HasPrefix(got, "T:Zz ") {
		t.Fatalf("title after ctrl+a and typing = %q", got)
	}
	res := act(sandbox.ComputerAction{Action: "mouse_move", Coordinate: []int{640, 400}, Screenshot: true})
	if res.CursorX != 640 || res.CursorY != 400 || res.Image == nil {
		t.Fatalf("mouse_move = %+v", res)
	}
	res = act(sandbox.ComputerAction{Action: "cursor_position"})
	if res.CursorX != 640 || res.CursorY != 400 {
		t.Fatalf("cursor = %+v", res)
	}
	zoom := act(sandbox.ComputerAction{Action: "zoom", Region: []int{0, 0, 640, 400}})
	if zoom.Image == nil || zoom.Image.Width != 640 {
		t.Fatalf("zoom = %+v", zoom)
	}
	act(sandbox.ComputerAction{Action: "scroll", Coordinate: []int{640, 400}, ScrollDirection: "down", ScrollAmount: 3})

	// Live view: a real RFB session through acd to the guest's x11vnc.
	begin := time.Now()
	view := rfbSession(t, ctx, addr, token, sb.ID, "")
	t.Logf("live view handshake (starts x11vnc): %v", time.Since(begin))
	// Keys from a watcher never reach the page: the title stays "T:Zz".
	rfbKey(t, view, 'x')
	time.Sleep(time.Second)
	if got := title(); !strings.HasPrefix(got, "T:Zz ") {
		t.Fatalf("view-only key reached the page: title %q", got)
	}
	_ = view.Close()

	// With control, the person types and the agent waits.
	ctl, err := c.Control(ctx, sb.ID, "take", "")
	if err != nil {
		t.Fatal(err)
	}
	drive := rfbSession(t, ctx, addr, token, sb.ID, ctl.Holder)
	rfbKey(t, drive, 'q')
	waitTitle("T:Zzq")
	if _, err := c.Computer(ctx, sb.ID, &sandbox.ComputerAction{Action: "type", Text: "agent"}); !errors.Is(err, sandbox.ErrConflict) {
		t.Fatalf("agent input while a person controls the screen: %v", err)
	}
	_ = drive.Close()
	if _, err := c.Control(ctx, sb.ID, "release", ctl.Holder); err != nil {
		t.Fatal(err)
	}
	act(sandbox.ComputerAction{Action: "type", Text: "!"})
	waitTitle("T:Zzq!")

	// After a pause the screen and the clock come back.
	if _, err := c.Pause(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	begin = time.Now()
	shot(sandbox.ScreenshotOptions{Format: "jpeg"})
	t.Logf("screenshot after pause (auto-resume): %v", time.Since(begin))
	skew := run("echo $(( $(date +%s) ))")
	if d := time.Since(time.Unix(atoi(t, skew), 0)); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("guest clock off by %v after resume", d)
	}

	// A fork keeps the open browser window.
	snap, err := c.Snapshot(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	begin = time.Now()
	fork, err := c.Create(ctx, &api.CreateSandboxRequest{FromSnapshot: snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fork from snapshot: %v", time.Since(begin))
	if _, err := c.Screenshot(ctx, fork.ID, sandbox.ScreenshotOptions{}); err != nil {
		t.Fatal(err)
	}
	out, err := c.Exec(ctx, fork.ID, &sandbox.ExecRequest{Command: "xdotool search --onlyvisible --class chromium | head -1"})
	if err != nil || strings.TrimSpace(out.Stdout) == "" {
		t.Fatalf("fork lost the browser window: %+v %v", out, err)
	}

	if dir := os.Getenv("AC_SCREENSHOT_DIR"); dir != "" {
		last := shot(sandbox.ScreenshotOptions{})
		_ = os.WriteFile(filepath.Join(dir, "desktop-e2e.png"), last.Data, 0o644) //nolint:gosec // test artifact
	}
	for _, id := range []string{sb.ID, fork.ID} {
		if err := c.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

func atoi(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil {
		t.Fatalf("not a number: %q", s)
	}
	return n
}

// TestDesktopDensity measures warm desktop creates and host memory with
// several desktops open, under a committed-memory budget like the dev host's.
func TestDesktopDensity(t *testing.T) {
	const images = "/var/lib/agent-comp/images"
	rootfs := os.Getenv("AC_DESKTOP_IMAGE")
	if rootfs == "" {
		rootfs = filepath.Join(images, "desktop.ext4")
	}
	if _, err := os.Stat(rootfs); err != nil {
		t.Skipf("%v (run make image-desktop)", err)
	}
	const n = 3
	img := config.Image{
		Name: "desktop", Kernel: filepath.Join(images, "vmlinux"), Rootfs: rootfs,
		Display: &config.Display{Width: 1280, Height: 800},
		Sandbox: &config.Shape{MemoryMiB: 1024},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	c, _, _ := startDaemon(t, ctx, img, n)
	// Let the pool fill (golden build plus n prewarmed VMs).
	time.Sleep(45 * time.Second)

	var ids []string
	for i := range n + 1 {
		begin := time.Now()
		sb, err := c.Create(ctx, &api.CreateSandboxRequest{})
		if err != nil {
			t.Fatal(err)
		}
		created := time.Since(begin)
		ids = append(ids, sb.ID)
		begin = time.Now()
		if _, err := c.Screenshot(ctx, sb.ID, sandbox.ScreenshotOptions{Format: "jpeg"}); err != nil {
			t.Fatal(err)
		}
		t.Logf("desktop %d: create %v (warm=%v), first screenshot %v", i, created, sb.Warm, time.Since(begin))
	}
	time.Sleep(5 * time.Second)
	out, err := exec.CommandContext(ctx, "sh", "-c",
		`for p in $(pgrep -f 'firecracker.*--id'); do awk '/^(Private_Clean|Private_Dirty|Rss):/{a[$1]+=$2} END{printf "%d %d\n", (a["Private_Clean:"]+a["Private_Dirty:"])/1024, a["Rss:"]/1024}' /proc/$p/smaps_rollup; done; free -m | sed -n 2p`).Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("per-VM private/rss MiB (sandboxes and refilled pool), then host memory:\n%s", out)
	for _, id := range ids {
		if err := c.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

// rfbSession opens a live view and completes the RFB 3.8 handshake. It checks
// the server's framebuffer is the sandbox's 1280x800 screen.
func rfbSession(t *testing.T, ctx context.Context, addr, token, id, holder string) net.Conn {
	t.Helper()
	u := "ws://" + addr + "/v1/sandboxes/" + id + "/vnc/ws"
	if holder != "" {
		u += "?control=" + holder
	}
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + token}},
		Subprotocols: []string{"binary"},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("live view: %v", err)
	}
	ws.SetReadLimit(64 << 20)
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	read := func(n int) []byte {
		t.Helper()
		b := make([]byte, n)
		if _, err := io.ReadFull(conn, b); err != nil {
			t.Fatalf("rfb read: %v", err)
		}
		return b
	}
	write := func(b []byte) {
		t.Helper()
		if _, err := conn.Write(b); err != nil {
			t.Fatalf("rfb write: %v", err)
		}
	}
	if v := read(12); !strings.HasPrefix(string(v), "RFB 003.") {
		t.Fatalf("server version %q", v)
	}
	write([]byte("RFB 003.008\n"))
	types := read(int(read(1)[0]))
	if !bytes.Contains(types, []byte{1}) {
		t.Fatalf("security types %v lack None", types)
	}
	write([]byte{1})
	if res := read(4); binary.BigEndian.Uint32(res) != 0 {
		t.Fatalf("security result %v", res)
	}
	write([]byte{1}) // ClientInit: shared
	init := read(24)
	w, h := binary.BigEndian.Uint16(init[0:2]), binary.BigEndian.Uint16(init[2:4])
	read(int(binary.BigEndian.Uint32(init[20:24]))) // desktop name
	if w != 1280 || h != 800 {
		t.Fatalf("framebuffer %dx%d", w, h)
	}
	// Drain whatever the server sends from now on.
	go func() { _, _ = io.Copy(io.Discard, conn) }()
	return conn
}

// rfbKey presses and releases a key by keysym.
func rfbKey(t *testing.T, conn net.Conn, sym uint32) {
	t.Helper()
	for _, down := range []byte{1, 0} {
		msg := []byte{4, down, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(msg[4:], sym)
		if _, err := conn.Write(msg); err != nil {
			t.Fatalf("rfb key: %v", err)
		}
	}
}
