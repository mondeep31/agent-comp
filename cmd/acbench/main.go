// Command acbench measures an agent-comp deployment through its public API,
// the way an agent sees it: create, first command, exec, files, snapshots and
// forks, parallel creates, density, and the desktop's screen and live view.
// It can also time Docker on the same host as a baseline.
//
// Every metric keeps its raw samples. Results go to OUT/results.json and a
// Markdown summary to OUT/summary.md, tagged with the host and commit.
//
//	AC_URL=http://127.0.0.1:18100 AC_API_KEY=... acbench -tag dev-nested -out bench/results/x
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/mondeep31/agent-comp/internal/api"
	"github.com/mondeep31/agent-comp/internal/client"
	"github.com/mondeep31/agent-comp/internal/sandbox"
	"github.com/mondeep31/agent-comp/internal/version"
)

type options struct {
	url, key     string
	tag, out     string
	n            int
	suites       map[string]bool
	cgroup       string
	dockerImage  string
	parallel     []int
	densityMax   int
	pace         time.Duration
	desktopImage string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "acbench:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var o options
	var suites, parallel string
	flag.StringVar(&o.tag, "tag", "unknown-host", "host tag recorded with every result")
	flag.StringVar(&o.out, "out", "bench-results", "output directory")
	flag.IntVar(&o.n, "n", 500, "samples for the main latency metrics (others scale from it)")
	flag.StringVar(&suites, "suites", "create,exec,files,fork,parallel,density,desktop,docker", "comma-separated suites")
	flag.StringVar(&o.cgroup, "cgroup", "", "cgroup v2 path of the VMs (e.g. /sys/fs/cgroup/agent-comp-bench), for memory per sandbox")
	flag.StringVar(&o.dockerImage, "docker-image", "redis:7-alpine", "local image for the Docker baseline (never pulled)")
	flag.StringVar(&parallel, "parallel", "1,2,4,8,12", "concurrency levels for parallel creates")
	flag.IntVar(&o.densityMax, "density-max", 14, "most sandboxes to hold at once in the density test")
	flag.DurationVar(&o.pace, "pace", 400*time.Millisecond, "pause between creates so the warm pool refills")
	flag.StringVar(&o.desktopImage, "desktop-image", "desktop", "image with a display")
	flag.Parse()
	o.url = os.Getenv("AC_URL")
	o.key = os.Getenv("AC_API_KEY")
	if o.url == "" || o.key == "" {
		return errors.New("set AC_URL and AC_API_KEY")
	}
	o.suites = map[string]bool{}
	for _, s := range strings.Split(suites, ",") {
		o.suites[strings.TrimSpace(s)] = true
	}
	for _, p := range strings.Split(parallel, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 1 {
			return fmt.Errorf("-parallel: bad level %q", p)
		}
		o.parallel = append(o.parallel, n)
	}
	if err := os.MkdirAll(o.out, 0o755); err != nil { //nolint:gosec // results are meant to be read
		return err
	}

	b := &bench{o: o, c: client.New(o.url, o.key, &http.Client{Timeout: 5 * time.Minute}), log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	b.report = report{Tag: o.tag, Started: time.Now().UTC(), Tool: version.Version, Host: hostInfo(ctx), Settings: map[string]string{
		"n": strconv.Itoa(o.n), "pace": o.pace.String(), "parallel": parallel, "suites": suites,
	}}
	defer b.cleanup(ctx)

	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"create", b.create},
		{"exec", b.exec},
		{"files", b.files},
		{"fork", b.fork},
		{"parallel", b.parallelCreates},
		{"density", b.density},
		{"desktop", b.desktop},
		{"docker", b.docker},
	}
	for _, s := range steps {
		if !o.suites[s.name] {
			continue
		}
		b.log.Info("suite", "name", s.name)
		start := time.Now()
		if err := s.fn(ctx); err != nil {
			b.report.Errors = append(b.report.Errors, fmt.Sprintf("%s: %v", s.name, err))
			b.log.Error("suite failed", "name", s.name, "err", err)
		}
		b.log.Info("suite done", "name", s.name, "took", time.Since(start).Round(time.Millisecond))
		b.cleanup(ctx)
		if ctx.Err() != nil {
			break
		}
	}
	b.report.Finished = time.Now().UTC()
	return b.write()
}

// ---- results ----------------------------------------------------------------

type metric struct {
	Suite   string    `json:"suite"`
	Name    string    `json:"name"`
	Unit    string    `json:"unit"`
	N       int       `json:"n"`
	Min     float64   `json:"min"`
	P50     float64   `json:"p50"`
	P90     float64   `json:"p90"`
	P95     float64   `json:"p95"`
	P99     float64   `json:"p99"`
	Max     float64   `json:"max"`
	Mean    float64   `json:"mean"`
	Note    string    `json:"note,omitempty"`
	Samples []float64 `json:"samples"`
}

type value struct {
	Suite string  `json:"suite"`
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
	Note  string  `json:"note,omitempty"`
}

type report struct {
	Tag      string            `json:"tag"`
	Tool     string            `json:"tool_version"`
	Started  time.Time         `json:"started"`
	Finished time.Time         `json:"finished"`
	Host     map[string]string `json:"host"`
	Settings map[string]string `json:"settings"`
	Metrics  []metric          `json:"metrics"`
	Values   []value           `json:"values"`
	Errors   []string          `json:"errors,omitempty"`
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	// Nearest rank.
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

func newMetric(suite, name, note string, samples []float64) metric {
	s := slices.Clone(samples)
	slices.Sort(s)
	m := metric{Suite: suite, Name: name, Unit: "ms", N: len(s), Note: note, Samples: samples}
	if len(s) == 0 {
		return m
	}
	var sum float64
	for _, v := range s {
		sum += v
	}
	m.Min, m.Max, m.Mean = s[0], s[len(s)-1], sum/float64(len(s))
	m.P50, m.P90, m.P95, m.P99 = pct(s, 50), pct(s, 90), pct(s, 95), pct(s, 99)
	return m
}

type bench struct {
	o      options
	c      *client.Client
	log    *slog.Logger
	report report

	mu    sync.Mutex
	live  []string // sandboxes to delete
	snaps []string
}

func (b *bench) add(m metric) {
	b.report.Metrics = append(b.report.Metrics, m)
	b.log.Info("metric", "suite", m.Suite, "name", m.Name, "n", m.N, "p50", r2(m.P50), "p99", r2(m.P99))
}

func (b *bench) value(v value) {
	b.report.Values = append(b.report.Values, v)
	b.log.Info("value", "suite", v.Suite, "name", v.Name, "value", r2(v.Value), "unit", v.Unit)
}

func r2(f float64) float64 { return math.Round(f*100) / 100 }

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (b *bench) track(id string) {
	b.mu.Lock()
	b.live = append(b.live, id)
	b.mu.Unlock()
}

// cleanup deletes every sandbox and snapshot this run created.
func (b *bench) cleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	b.mu.Lock()
	live, snaps := b.live, b.snaps
	b.live, b.snaps = nil, nil
	b.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range live {
		wg.Go(func() { _ = b.c.Delete(ctx, id) })
	}
	wg.Wait()
	for _, id := range snaps {
		_ = b.c.DeleteSnapshot(ctx, id)
	}
}

func (b *bench) newSandbox(ctx context.Context, image string) (*sandbox.Info, time.Duration, error) {
	start := time.Now()
	info, err := b.c.Create(ctx, &api.CreateSandboxRequest{Image: image})
	d := time.Since(start)
	if err != nil {
		return nil, d, err
	}
	b.track(info.ID)
	return info, d, nil
}

func (b *bench) drop(ctx context.Context, id string) {
	_ = b.c.Delete(ctx, id)
	b.mu.Lock()
	b.live = slices.DeleteFunc(b.live, func(s string) bool { return s == id })
	b.mu.Unlock()
}

func (b *bench) run(ctx context.Context, id string, argv ...string) (time.Duration, error) {
	start := time.Now()
	res, err := b.c.Exec(ctx, id, &sandbox.ExecRequest{Argv: argv, TimeoutSeconds: 60})
	d := time.Since(start)
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("%v exited %d: %s", argv, res.ExitCode, res.Stderr)
	}
	return d, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ---- suites -----------------------------------------------------------------

// create: a new sandbox until the API answers, and until its first command
// has run. The server's own startup time is split by warm (pool) and cold
// (restored on demand) starts.
func (b *bench) create(ctx context.Context) error {
	return b.createSuite(ctx, "")
}

func (b *bench) createSuite(ctx context.Context, image string) error {
	suite, n := "create", b.o.n
	if image != "" {
		suite, n = "desktop", max(10, b.o.n/25)
	}
	var apiS, first, warm, cold []float64
	for i := range n {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		info, d, err := b.newSandbox(ctx, image)
		if err != nil {
			return fmt.Errorf("create %d: %w", i, err)
		}
		if _, err := b.run(ctx, info.ID, "true"); err != nil {
			return fmt.Errorf("first exec %d: %w", i, err)
		}
		apiS = append(apiS, ms(d))
		first = append(first, ms(time.Since(start)))
		if info.Warm {
			warm = append(warm, float64(info.StartupMs))
		} else {
			cold = append(cold, float64(info.StartupMs))
		}
		b.drop(ctx, info.ID)
		if err := sleepCtx(ctx, b.o.pace); err != nil {
			return err
		}
	}
	b.add(newMetric(suite, "create (client round trip)", "POST /v1/sandboxes until the response, sandbox configured", apiS))
	b.add(newMetric(suite, "create to first command", "create, then exec `true`; what an agent waits for", first))
	b.add(newMetric(suite, "server startup, warm pool", "startup_ms reported by acd for pool hand-outs", warm))
	if len(cold) > 0 {
		b.add(newMetric(suite, "server startup, cold restore", "startup_ms when the pool was empty (restore from the golden snapshot)", cold))
	}
	return nil
}

// exec: commands on a running sandbox, over HTTP and over the WebSocket.
func (b *bench) exec(ctx context.Context) error {
	info, _, err := b.newSandbox(ctx, "")
	if err != nil {
		return err
	}
	var httpS, wsS []float64
	for i := range b.o.n * 2 {
		d, err := b.run(ctx, info.ID, "true")
		if err != nil {
			return fmt.Errorf("exec %d: %w", i, err)
		}
		httpS = append(httpS, ms(d))
	}
	for i := range b.o.n / 2 {
		start := time.Now()
		res, err := b.c.ExecStream(ctx, info.ID, &sandbox.ExecRequest{Argv: []string{"true"}}, nil, nil, nil)
		if err != nil {
			return fmt.Errorf("ws exec %d: %w", i, err)
		}
		if res.ExitCode == nil || *res.ExitCode != 0 {
			return fmt.Errorf("ws exec %d: unexpected result %+v", i, res)
		}
		wsS = append(wsS, ms(time.Since(start)))
	}
	b.add(newMetric("exec", "exec `true` over HTTP", "POST /exec round trip on a running sandbox", httpS))
	b.add(newMetric("exec", "exec `true` over WebSocket", "dial, start, exit; includes the WebSocket handshake", wsS))
	return nil
}

// files: upload and download through the API.
func (b *bench) files(ctx context.Context) error {
	info, _, err := b.newSandbox(ctx, "")
	if err != nil {
		return err
	}
	for _, size := range []int{4 << 10, 1 << 20} {
		n := b.o.n / 2
		if size >= 1<<20 {
			n = max(20, b.o.n/10)
		}
		data := bytes.Repeat([]byte("x"), size)
		var w, r []float64
		for i := range n {
			start := time.Now()
			if _, err := b.c.WriteFile(ctx, info.ID, "/tmp/bench.bin", 0o644, bytes.NewReader(data)); err != nil {
				return fmt.Errorf("write %d: %w", i, err)
			}
			w = append(w, ms(time.Since(start)))
			start = time.Now()
			var buf bytes.Buffer
			if err := b.c.ReadFile(ctx, info.ID, "/tmp/bench.bin", &buf); err != nil || buf.Len() != size {
				return fmt.Errorf("read %d: %w (%d bytes)", i, err, buf.Len())
			}
			r = append(r, ms(time.Since(start)))
		}
		label := fmt.Sprintf("%d KiB", size>>10)
		b.add(newMetric("files", "upload "+label, "PUT /files", w))
		b.add(newMetric("files", "download "+label, "GET /files", r))
	}
	return nil
}

// fork: snapshot a running sandbox (memory and disk) and start new sandboxes
// from it, checking the first fork sees the source's file.
func (b *bench) fork(ctx context.Context) error {
	src, _, err := b.newSandbox(ctx, "")
	if err != nil {
		return err
	}
	if _, err := b.c.WriteFile(ctx, src.ID, "/work/marker", 0o644, strings.NewReader("forked")); err != nil {
		return err
	}
	var snapS []float64
	var snapID string
	for i := range 5 {
		start := time.Now()
		s, err := b.c.Snapshot(ctx, src.ID)
		if err != nil {
			return fmt.Errorf("snapshot %d: %w", i, err)
		}
		snapS = append(snapS, ms(time.Since(start)))
		b.mu.Lock()
		b.snaps = append(b.snaps, s.ID)
		b.mu.Unlock()
		if snapID == "" {
			snapID = s.ID
		} else {
			_ = b.c.DeleteSnapshot(ctx, s.ID)
		}
	}
	var forkS, firstS []float64
	for i := range max(20, b.o.n/5) {
		start := time.Now()
		info, err := b.c.Create(ctx, &api.CreateSandboxRequest{FromSnapshot: snapID})
		if err != nil {
			return fmt.Errorf("fork %d: %w", i, err)
		}
		b.track(info.ID)
		forkS = append(forkS, ms(time.Since(start)))
		if i == 0 {
			var buf bytes.Buffer
			if err := b.c.ReadFile(ctx, info.ID, "/work/marker", &buf); err != nil || buf.String() != "forked" {
				return fmt.Errorf("fork lost the source's state: %q: %w", buf.String(), err)
			}
		}
		if _, err := b.run(ctx, info.ID, "true"); err != nil {
			return err
		}
		firstS = append(firstS, ms(time.Since(start)))
		b.drop(ctx, info.ID)
	}
	b.add(newMetric("fork", "snapshot a running sandbox", "memory and disk, 256 MiB guest; the guest pauses meanwhile", snapS))
	b.add(newMetric("fork", "fork from a snapshot", "create with from_snapshot until the response", forkS))
	b.add(newMetric("fork", "fork to first command", "fork, then exec `true`", firstS))
	return nil
}

// parallelCreates: k creates at once; reports each create and the batch.
func (b *bench) parallelCreates(ctx context.Context) error {
	rounds := 10
	for _, k := range b.o.parallel {
		var each, wall []float64
		for r := range rounds {
			var mu sync.Mutex
			var errs []error
			var wg sync.WaitGroup
			start := time.Now()
			for range k {
				wg.Go(func() {
					info, d, err := b.newSandbox(ctx, "")
					if err == nil {
						_, err = b.run(ctx, info.ID, "true")
					}
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						errs = append(errs, err)
						return
					}
					each = append(each, ms(d))
				})
			}
			wg.Wait()
			wall = append(wall, ms(time.Since(start)))
			if len(errs) > 0 {
				return fmt.Errorf("concurrency %d round %d: %w", k, r, errors.Join(errs...))
			}
			b.cleanup(ctx)
			if err := sleepCtx(ctx, 2*time.Second); err != nil { // let the pool refill
				return err
			}
		}
		b.add(newMetric("parallel", fmt.Sprintf("%d at once: each create", k), fmt.Sprintf("%d rounds", rounds), each))
		b.add(newMetric("parallel", fmt.Sprintf("%d at once: whole batch to first command", k), fmt.Sprintf("%d rounds, wall time", rounds), wall))
	}
	return nil
}

// density: hold many idle sandboxes and measure host memory per sandbox.
func (b *bench) density(ctx context.Context) error {
	before, err := cgroupMiB(b.o.cgroup)
	if b.o.cgroup != "" && err != nil {
		return err
	}
	held := 0
	for held < b.o.densityMax {
		info, _, err := b.newSandbox(ctx, "")
		if err != nil {
			b.log.Info("density: create refused", "held", held, "err", err)
			break
		}
		if _, err := b.run(ctx, info.ID, "true"); err != nil {
			return err
		}
		held++
	}
	b.value(value{Suite: "density", Name: "sandboxes held at once", Value: float64(held), Unit: "sandboxes", Note: "256 MiB guests, each ran a command"})
	if b.o.cgroup == "" {
		return nil
	}
	if err := sleepCtx(ctx, 3*time.Second); err != nil {
		return err
	}
	after, err := cgroupMiB(b.o.cgroup)
	if err != nil {
		return err
	}
	b.value(value{Suite: "density", Name: "host memory, all VMs (cgroup)", Value: after, Unit: "MiB", Note: fmt.Sprintf("memory.current of %s with %d sandboxes and the warm pool", b.o.cgroup, held)})
	if held > 0 {
		b.value(value{Suite: "density", Name: "host memory per added sandbox", Value: (after - before) / float64(held), Unit: "MiB", Note: "growth of the VMs' cgroup per sandbox (guest RAM is 256 MiB); snapshot pages are shared"})
	}
	return nil
}

func cgroupMiB(path string) (float64, error) {
	if path == "" {
		return 0, nil
	}
	data, err := os.ReadFile(filepath.Join(path, "memory.current")) //nolint:gosec // operator-supplied path
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	return v / (1 << 20), err
}

// desktop: create, screenshots, an action with its screenshot, and the live
// view's handshake.
func (b *bench) desktop(ctx context.Context) error {
	if err := b.createSuite(ctx, b.o.desktopImage); err != nil {
		return err
	}
	info, _, err := b.newSandbox(ctx, b.o.desktopImage)
	if err != nil {
		return err
	}
	shots := func(format string, n int) ([]float64, error) {
		var s []float64
		for i := range n {
			start := time.Now()
			if _, err := b.c.Screenshot(ctx, info.ID, sandbox.ScreenshotOptions{Format: format}); err != nil {
				return nil, fmt.Errorf("screenshot %d: %w", i, err)
			}
			s = append(s, ms(time.Since(start)))
		}
		return s, nil
	}
	jpeg, err := shots("jpeg", b.o.n/2)
	if err != nil {
		return err
	}
	png, err := shots("png", max(20, b.o.n/10))
	if err != nil {
		return err
	}
	b.add(newMetric("desktop", "screenshot 1280x800 JPEG", "GET /screenshot", jpeg))
	b.add(newMetric("desktop", "screenshot 1280x800 PNG", "GET /screenshot", png))

	var click, typing []float64
	for i := range max(20, b.o.n/5) {
		start := time.Now()
		if _, err := b.c.Computer(ctx, info.ID, &sandbox.ComputerAction{Action: "left_click", Coordinate: []int{640, 400}, Screenshot: true, Format: "jpeg"}); err != nil {
			return fmt.Errorf("click %d: %w", i, err)
		}
		click = append(click, ms(time.Since(start)))
		start = time.Now()
		if _, err := b.c.Computer(ctx, info.ID, &sandbox.ComputerAction{Action: "type", Text: "hello agents"}); err != nil {
			return fmt.Errorf("type %d: %w", i, err)
		}
		typing = append(typing, ms(time.Since(start)))
	}
	b.add(newMetric("desktop", "click with screenshot", "left_click and a JPEG after the 300 ms settle (included)", click))
	b.add(newMetric("desktop", "type 12 characters", "type action, no screenshot", typing))

	var live []float64
	for i := range max(10, b.o.n/25) {
		d, err := b.liveView(ctx, info.ID)
		if err != nil {
			return fmt.Errorf("live view %d: %w", i, err)
		}
		live = append(live, ms(d))
	}
	b.add(newMetric("desktop", "live view: connect to first frame info", "WebSocket to RFB ServerInit (x11vnc already running after the first)", live))
	return nil
}

// liveView opens /vnc/ws and completes the RFB 3.8 handshake.
func (b *bench) liveView(ctx context.Context, id string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	u := strings.Replace(b.o.url, "http", "ws", 1) + "/v1/sandboxes/" + id + "/vnc/ws"
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + b.o.key}}, Subprotocols: []string{"binary"},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = ws.CloseNow() }()
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	read := func(n int) ([]byte, error) {
		buf := make([]byte, n)
		_, err := io.ReadFull(conn, buf)
		return buf, err
	}
	if _, err := read(12); err != nil {
		return 0, err
	}
	if _, err := conn.Write([]byte("RFB 003.008\n")); err != nil {
		return 0, err
	}
	n, err := read(1)
	if err != nil {
		return 0, err
	}
	if _, err := read(int(n[0])); err != nil {
		return 0, err
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		return 0, err
	}
	if _, err := read(4); err != nil {
		return 0, err
	}
	if _, err := conn.Write([]byte{1}); err != nil {
		return 0, err
	}
	init, err := read(24)
	if err != nil {
		return 0, err
	}
	if _, err := read(int(binary.BigEndian.Uint32(init[20:24]))); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// docker: the same questions asked of a container on the same host.
func (b *bench) docker(ctx context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("docker not found")
	}
	img := b.o.dockerImage
	if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", img).CombinedOutput(); err != nil { //nolint:gosec // operator-supplied image
		return fmt.Errorf("image %s is not present locally (never pulled): %s", img, out)
	}
	docker := func(args ...string) (string, time.Duration, error) {
		start := time.Now()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput() //nolint:gosec // fixed arguments
		return strings.TrimSpace(string(out)), time.Since(start), err
	}
	var first, execS []float64
	for i := range max(20, b.o.n/5) {
		start := time.Now()
		id, _, err := docker("run", "-d", "--rm", "--memory", "256m", "--entrypoint", "sleep", img, "300")
		if err != nil {
			return fmt.Errorf("docker run %d: %w: %s", i, err, id)
		}
		if out, _, err := docker("exec", id, "true"); err != nil {
			return fmt.Errorf("docker exec %d: %w: %s", i, err, out)
		}
		first = append(first, ms(time.Since(start)))
		if i == 0 {
			for range b.o.n / 2 {
				_, d, err := docker("exec", id, "true")
				if err != nil {
					return err
				}
				execS = append(execS, ms(d))
			}
		}
		_, _, _ = docker("rm", "-f", id)
	}
	b.add(newMetric("docker", "container to first command", "docker run -d (256 MiB) + docker exec true, via the CLI", first))
	b.add(newMetric("docker", "docker exec `true`", "on a running container, via the CLI", execS))
	return nil
}

// ---- output -----------------------------------------------------------------

func hostInfo(ctx context.Context) map[string]string {
	h := map[string]string{"go_os": runtime.GOOS, "go_arch": runtime.GOARCH, "cpus": strconv.Itoa(runtime.NumCPU())}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				h["cpu"] = strings.TrimSpace(v)
				break
			}
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				h["mem_total"] = strings.TrimSpace(strings.TrimPrefix(line, "MemTotal:"))
			}
		}
	}
	if out, err := exec.CommandContext(ctx, "uname", "-r").Output(); err == nil {
		h["kernel"] = strings.TrimSpace(string(out))
	}
	if out, err := exec.CommandContext(ctx, "systemd-detect-virt").Output(); err == nil {
		h["virtualization"] = strings.TrimSpace(string(out))
	}
	if out, err := exec.CommandContext(ctx, "firecracker", "--version").Output(); err == nil {
		h["firecracker"] = strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	}
	if c := os.Getenv("BENCH_COMMIT"); c != "" {
		h["commit"] = c
	} else if out, err := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD").Output(); err == nil {
		h["commit"] = strings.TrimSpace(string(out))
	}
	return h
}

func (b *bench) write() error {
	data, err := json.MarshalIndent(b.report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(b.o.out, "results.json"), data, 0o644); err != nil { //nolint:gosec // results are meant to be read
		return err
	}
	var s strings.Builder
	r := b.report
	fmt.Fprintf(&s, "# acbench: %s\n\n", r.Tag)
	fmt.Fprintf(&s, "Run %s to %s (UTC).\n\n", r.Started.Format(time.DateTime), r.Finished.Format(time.TimeOnly))
	keys := slices.Sorted(func(yield func(string) bool) {
		for k := range r.Host {
			if !yield(k) {
				return
			}
		}
	})
	s.WriteString("| Host | |\n| --- | --- |\n")
	for _, k := range keys {
		fmt.Fprintf(&s, "| %s | %s |\n", k, r.Host[k])
	}
	s.WriteString("\n| Suite | Metric | n | p50 | p95 | p99 | max | Notes |\n| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, m := range r.Metrics {
		fmt.Fprintf(&s, "| %s | %s | %d | %s | %s | %s | %s | %s |\n", m.Suite, m.Name, m.N, f(m.P50), f(m.P95), f(m.P99), f(m.Max), m.Note)
	}
	if len(r.Values) > 0 {
		s.WriteString("\n| Suite | Measure | Value | Notes |\n| --- | --- | ---: | --- |\n")
		for _, v := range r.Values {
			fmt.Fprintf(&s, "| %s | %s | %s %s | %s |\n", v.Suite, v.Name, f(v.Value), v.Unit, v.Note)
		}
	}
	s.WriteString("\nLatencies in milliseconds, nearest-rank percentiles. Raw samples: `results.json`.\n")
	if len(r.Errors) > 0 {
		s.WriteString("\nErrors:\n\n")
		for _, e := range r.Errors {
			fmt.Fprintf(&s, "- %s\n", e)
		}
	}
	return os.WriteFile(filepath.Join(b.o.out, "summary.md"), []byte(s.String()), 0o644) //nolint:gosec // results are meant to be read
}

func f(v float64) string {
	switch {
	case v >= 100:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case v >= 10:
		return strconv.FormatFloat(v, 'f', 1, 64)
	default:
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
}
